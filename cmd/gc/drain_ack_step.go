package main

import (
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// A finished pool seat used to keep its slot for one and a half passes
// (gc-snsf.438.5): bead_reconcile_tick marks an acked seat and queues its stop,
// the next pass's finalize_drain_ack_stop_pending closes the row, and only that
// pass's demand build can create the replacement. This step does the three in
// one place. It runs before the demand build, so a seat acked since the last
// pass is free when seats are counted, and again after bead_reconcile_tick,
// which is what closes the seats that tick has just marked.

// drainAckStepWait bounds how long one run of the step waits for the stops it
// is about to finalize. A stop that takes longer is left to a later run.
var drainAckStepWait = 10 * time.Second

// drainAckStepTally counts why seats the step looked at keep their slot, for
// the phase record: a line per seat would repeat on every pass.
type drainAckStepTally struct {
	unread       int // failed reads: an ack, a row, its work or its runtime
	stopsRunning int // stops still running when the wait ended
}

// failed counts err and reports whether there was one.
func (t *drainAckStepTally) failed(err error) bool {
	if err != nil {
		t.unread++
	}
	return err != nil
}

// tickHonorDrainAcks marks and stops the seats whose own drain ack leaves
// nothing to decide (honorAgentDrainAcks), then closes every stop-pending seat
// whose stop has ended and whose runtime is seen dead. It reads no store unless
// a seat is acked or a stop was queued since it last looked.
func (cr *CityRuntime) tickHonorDrainAcks(p *tickPass) bool {
	phaseStart := time.Now()
	var tally drainAckStepTally
	marked := cr.honorAgentDrainAcks(p, &tally)
	finalized := 0
	if cr.asyncStops.drainAckStopQueued.Swap(false) {
		if snapshot := cr.loadSessionBeadSnapshot(); snapshot != nil {
			finalized = cr.finalizeStoppedDrainAcks(p, snapshot.OpenInfos(), &tally)
		} else {
			tally.unread++
			cr.asyncStops.drainAckStopQueued.Store(true) // look again next run
		}
		if finalized > 0 {
			p.sessionBeads = cr.loadSessionBeadSnapshot()
		}
	}
	p.recordPhase(TraceSiteControllerTickPhase, "honor_drain_acks", phaseStart, map[string]any{
		"marked":        marked,
		"finalized":     finalized,
		"unread":        tally.unread,
		"stops_running": tally.stopsRunning,
	})
	return p.ctx.Err() != nil
}

// honorAgentDrainAcks marks stop-pending, and queues the stop of, each pool
// seat that acked its own drain in its current incarnation and holds no work.
// Everything with something left to decide stays with bead_reconcile_tick: a
// controller's drain or ack, a restart request, a named seat, a seat at its
// template's min_active_sessions floor, assigned or unreadable work, and an ack
// that cannot be read or bound to this incarnation.
func (cr *CityRuntime) honorAgentDrainAcks(p *tickPass, tally *drainAckStepTally) int {
	if cr.dops == nil || cr.sp == nil || p.sessionBeads == nil {
		return 0
	}
	flags := &drainFlags{sp: cr.sp}
	acked := func(info sessionpkg.Info) bool {
		name := strings.TrimSpace(info.SessionNameMetadata)
		if name == "" || !isPoolManagedSessionInfo(info) || isNamedSessionInfo(info) || isDrainAckStopPendingInfo(info) {
			return false
		}
		yes, err := flags.isDrainAcked(cr.dops, name)
		if err != nil && !runtime.IsSessionGone(err) {
			tally.unread++
		}
		return err == nil && yes
	}
	// The pass's snapshot names the candidates; the rows are decided on a
	// fresh one, which a pass with no ack never loads.
	candidates := map[string]bool{}
	for _, info := range p.sessionBeads.OpenInfos() {
		if acked(info) {
			candidates[info.ID] = true
		}
	}
	if len(candidates) == 0 {
		return 0
	}
	snapshot := cr.loadSessionBeadSnapshot()
	if snapshot == nil {
		tally.unread++
		return 0
	}
	infoByID := map[string]sessionpkg.Info{}
	for _, info := range snapshot.OpenInfos() {
		infoByID[info.ID] = info
	}
	store := cr.sessionsBeadStore()
	front := sessionpkg.NewStore(store)
	marked := 0
	for id := range candidates {
		if p.ctx.Err() != nil {
			break
		}
		info, open := infoByID[id]
		if !open || !acked(info) || !isKnownStateInfo(info) || info.RestartRequested == "true" {
			continue
		}
		name := strings.TrimSpace(info.SessionNameMetadata)
		if source, err := cr.sp.GetMeta(name, reconcilerDrainAckSourceKey); tally.failed(err) || strings.TrimSpace(source) != drainAckSourceAgentValue {
			continue
		}
		if binding, err := classifyAgentDrainAckBinding(cr.sp, name, info.InstanceToken); tally.failed(err) || binding != agentAckBindingCurrent {
			continue
		}
		if draining, err := cr.dops.isDraining(name); tally.failed(err) || draining {
			continue
		}
		if restart, err := cr.dops.isRestartRequested(name); tally.failed(err) || restart {
			continue
		}
		if cr.sessionDrains != nil && cr.sessionDrains.get(id) != nil {
			continue
		}
		template := normalizedSessionTemplateInfo(info, cr.cfg)
		if template == "" {
			template = info.Template
		}
		if isMinFloorProtectedDrainAckSession(infoByID, cr.cfg, template, id) {
			continue
		}
		if held, err := sessionHasOpenAssignedWorkInStores(p.seatWork, refuseScope(info, cr.cfg)); tally.failed(err) || held {
			continue
		}
		act := legacyAct{cityPath: cr.cityPath, store: store, sp: cr.sp, cfg: cr.cfg, stderr: cr.stderr}
		updated, stop, ok := markDrainAckStopPending(act, info, cr.dops, cr.sessionDrains, clock.Real{})
		if !ok {
			continue
		}
		if _, abandoned := abandonAgentStopPendingOnClaim(front, cr.sp, cr.dops, cr.sessionDrains, p.seatWork, info, updated, stop, name, cr.stderr); abandoned {
			continue
		}
		clearDrainTrackerForStopPending(id, cr.sessionDrains)
		queueDrainAckAsyncStop(cr.cityPath, store, cr.sp, cr.cfg, stop, name, drainAckStopPendingProcessNames(cr.cfg, updated), &cr.asyncStops, cr.sessionDrains, cr.stderr)
		if p.trace != nil {
			p.trace.RecordDecision(TraceSiteReconcilerDrainAck, TraceReasonAcknowledged, TraceOutcomeStopPending, template, name, nil)
		}
		marked++
	}
	return marked
}

// finalizeStoppedDrainAcks waits for the running stops of the stop-pending
// rows among infos and finalizes the rows whose runtime is then seen dead. A
// runtime that is alive or cannot be read is left alone: the reminder, the
// escalation and the next stop belong to finalize_drain_ack_stop_pending, once
// a pass. So is a row that has moved on since infos was read.
func (cr *CityRuntime) finalizeStoppedDrainAcks(p *tickPass, infos []sessionpkg.Info, tally *drainAckStepTally) int {
	store := cr.sessionsBeadStore()
	front := sessionpkg.NewStore(store)
	deadline := time.Now().Add(drainAckStepWait)
	var ended []sessionpkg.Info
	for _, info := range infos {
		if !isDrainAckStopPendingInfo(info) {
			continue
		}
		key := drainAckAsyncStopKey(info.ID, info.SessionNameMetadata)
		for cr.asyncStops.drainAckStopRunning(key) && time.Now().Before(deadline) && p.ctx.Err() == nil {
			time.Sleep(drainAckStopConfirmDeadPoll / 5)
		}
		if cr.asyncStops.drainAckStopRunning(key) {
			tally.stopsRunning++
			cr.asyncStops.drainAckStopQueued.Store(true) // look again next run
			continue
		}
		ended = append(ended, info)
	}
	finalized := 0
	for _, info := range ended {
		if p.ctx.Err() != nil {
			break
		}
		obs, err := workerObserveSessionTargetWithRuntimeHintsWithConfig(cr.cityPath, store, cr.sp, cr.cfg, info.ID, drainAckStopPendingProcessNames(cr.cfg, info))
		if tally.failed(err) || obs.Running || obs.Alive {
			continue
		}
		// The waits above give time to wake the seat, and the writes that
		// follow a refused close would then mark the woken seat drained: the
		// row is read again, live, last.
		if holds, err := front.Holds(sessionpkg.Decide(info, sessionpkg.FactsAfterStop)); tally.failed(err) || !holds {
			continue
		}
		finalized += finalizeDrainAckStopPendingSessions(cr.cityPath, cr.cfg, cr.sp, store, p.seatWork, []sessionpkg.Info{info}, cr.dops, cr.sessionDrains, &cr.asyncStops, clock.Real{}, cr.rec, cr.stderr)
	}
	return finalized
}
