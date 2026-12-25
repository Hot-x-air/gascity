package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

const (
	// starvedNudgeQueueAlertAfter is how long a delivery must have been held
	// before the hold is reported. A turn may well outlast
	// queuedNudgeStarvedAfter; one that outlasts this is worth a look.
	starvedNudgeQueueAlertAfter = 10 * time.Minute

	// starvedNudgeQueueAlertEvery is the least time between two reports for
	// one session.
	starvedNudgeQueueAlertEvery = time.Hour
)

// nudgeQueueHolds is what this process has seen held of each session's queue.
// One process delivers a session's queue at a time (its poller, under a lease,
// or the controller's dispatcher), so memory is enough: a restart of that
// process starts the holds over, and costs at most one report late or one
// early.
var nudgeQueueHolds = nudgeHoldLedger{sessions: make(map[string]*nudgeQueueHold)}

// nudgeHoldLedger times each session's held deliveries, and lets one report
// through per session every starvedNudgeQueueAlertEvery.
type nudgeHoldLedger struct {
	mu       sync.Mutex
	sessions map[string]*nudgeQueueHold
}

// nudgeQueueHold is one session's held delivery.
type nudgeQueueHold struct {
	// launch is the launch the holds were seen under (runtime.ReadLaunchID),
	// empty when it could not be read.
	launch string
	// since is when each item held under launch, and not yet seen to have left
	// the queue, was first held.
	since map[string]time.Time
	// seen is the last held pass, reported the last report that was written.
	seen, reported time.Time
}

// note records at now that items were held for the session key, and reports
// whether that is due a report: one of them has been held longer than
// starvedNudgeQueueAlertAfter under the launch that runs now, and no report was
// written within starvedNudgeQueueAlertEvery. A hold is an item's: it lasts
// while the item is queued, also through passes that hold another batch, and
// one that was delivered, withdrawn or expired ends its own, whoever took it.
// queued reads the IDs still in the queue; it is asked only when a held item is
// not in this pass, and its failure ends no hold. launch reads the running
// launch; it is asked only when no earlier hold is left and as a hold comes
// due. A launch that replaced the one held starts the holds over: an item's
// wait while its session was down is no hold. A caller whose report was
// written says so (reported).
func (l *nudgeHoldLedger) note(key string, items []queuedNudge, queued func() (map[string]bool, bool), launch func() string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, h := range l.sessions {
		if k != key && now.Sub(h.seen) >= starvedNudgeQueueAlertEvery {
			delete(l.sessions, k)
		}
	}
	h := l.sessions[key]
	if h == nil {
		h = &nudgeQueueHold{since: make(map[string]time.Time)}
		l.sessions[key] = h
	}
	h.seen = now
	h.forgetDequeued(items, queued)
	if len(h.since) == 0 {
		h.launch = launch()
	}
	first := now
	for _, item := range items {
		at, held := h.since[item.ID]
		if !held {
			at = now
			h.since[item.ID] = at
		}
		if at.Before(first) {
			first = at
		}
	}
	if now.Sub(first) <= starvedNudgeQueueAlertAfter || (!h.reported.IsZero() && now.Sub(h.reported) < starvedNudgeQueueAlertEvery) {
		return false
	}
	if running := launch(); running != h.launch {
		h.launch = running
		for id := range h.since {
			h.since[id] = now
		}
		return false
	}
	return true
}

// forgetDequeued ends the holds of the items that have left the queue. An item
// of this pass is queued; queued is asked about the others, if any.
func (h *nudgeQueueHold) forgetDequeued(items []queuedNudge, queued func() (map[string]bool, bool)) {
	inPass := make(map[string]bool, len(items))
	for _, item := range items {
		inPass[item.ID] = true
	}
	var others []string
	for id := range h.since {
		if !inPass[id] {
			others = append(others, id)
		}
	}
	if len(others) == 0 {
		return
	}
	ids, ok := queued()
	if !ok {
		return
	}
	for _, id := range others {
		if !ids[id] {
			delete(h.since, id)
		}
	}
}

// reported marks key's report written at now.
func (l *nudgeHoldLedger) reported(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h := l.sessions[key]; h != nil {
		h.reported = now
	}
}

// noteHeldNudges notes that a pass for target, whose session runs, held items,
// and records session.nudge_queue_starved once they have been held for longer
// than starvedNudgeQueueAlertAfter: at most once per
// starvedNudgeQueueAlertEvery for one session (nudgeHoldLedger). The event
// counts every nudge due for the session, not only items, and gives the age of
// the oldest. A report that could not be written is tried again by the next
// held pass. The poller's stderr goes to a pipe nobody reads, so without this
// a queue can sit undelivered for hours unseen (gc-snsf.123).
//
// The passes that hold are the quiescence gate's (queuedNudgeGateFor), the look
// right before the send (queuedNudgeGate.admit) and a send the runtime refuses
// and that is handed back uncharged. reason is why (events.NudgeQueueHeld*) and
// cause the error behind it, nil for a running turn.
func noteHeldNudges(target nudgeTarget, sp runtime.Provider, items []queuedNudge, reason string, cause error, now time.Time) {
	key := target.cityPath + "\x00" + target.sessionName
	launch := func() string {
		id, _ := runtime.ReadLaunchID(sp, target.sessionName)
		return id
	}
	queued := func() (map[string]bool, bool) { return queuedNudgeIDsAt(target.cityPath, now) }
	if !nudgeQueueHolds.note(key, items, queued, launch, now) {
		return
	}
	due := dueNudgesForTarget(target, items, now)
	var oldest time.Duration
	for _, item := range due {
		oldest = max(oldest, now.Sub(item.CreatedAt))
	}
	p := events.SessionNudgeQueueStarvedPayload{
		SessionName:      target.sessionName,
		QueueLength:      len(due),
		OldestAgeSeconds: int64(oldest / time.Second),
		Reason:           reason,
	}
	if cause != nil {
		p.Detail = cause.Error()
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return
	}
	log, err := openCityEventsLog(target.cityPath, io.Discard)
	if err != nil {
		return
	}
	defer log.Close() //nolint:errcheck // the append is acknowledged below
	if err := log.RecordAck(events.Event{
		Type:      events.SessionNudgeQueueStarved,
		Actor:     "gc",
		Subject:   target.sessionName,
		SessionID: target.sessionID,
		Message:   fmt.Sprintf("%d queued nudges for %s undelivered, the oldest for %s: %s", p.QueueLength, target.sessionName, oldest.Round(time.Second), p.Reason),
		Payload:   payload,
	}); err != nil {
		return
	}
	nudgeQueueHolds.reported(key, now)
}

// nudgeQueueHeldReason is why a turn look held a queue
// (starvedQueuedNudgeBypass): lookErr is its error, nil for a running turn.
func nudgeQueueHeldReason(lookErr error) string {
	switch {
	case lookErr == nil:
		return events.NudgeQueueHeldTurnRunning
	case errors.Is(lookErr, runtime.ErrPendingInteraction):
		return events.NudgeQueueHeldSendRefused
	default:
		return events.NudgeQueueHeldTurnUnreadable
	}
}

// queuedNudgeIDsAt returns the IDs of the nudges that are queued for delivery
// at now: pending or in flight, and not expired. It reports false when the
// queue cannot be read.
func queuedNudgeIDsAt(cityPath string, now time.Time) (map[string]bool, bool) {
	state, err := openNudgeQueue(cityPath, beads.NudgesStore{}).Queue.Snapshot()
	if err != nil {
		return nil, false
	}
	ids := make(map[string]bool, len(state.Pending)+len(state.InFlight))
	for _, items := range [][]queuedNudge{state.Pending, state.InFlight} {
		for _, item := range items {
			if item.ExpiresAt.IsZero() || item.ExpiresAt.After(now) {
				ids[item.ID] = true
			}
		}
	}
	return ids, true
}

// dueNudgesForTarget returns the queued nudges due for target's session at now,
// held among them wherever they lie (a pass's own claim, or backed off after a
// refusal): every pending item, and every in-flight one whose lease ran out,
// that the session may claim (queuedNudgeClaimableForTarget). A claim's batch
// is less: a batch handed back keeps its pin and is claimed alone. A queue that
// cannot be read yields held.
func dueNudgesForTarget(target nudgeTarget, held []queuedNudge, now time.Time) []queuedNudge {
	state, err := openNudgeQueue(target.cityPath, beads.NudgesStore{}).Queue.Snapshot()
	if err != nil {
		return held
	}
	if target.starvationCensus != nil {
		target.fenceCensus = target.starvationCensus
	}
	census := target.claimTarget(target.cityPath, nil).LiveFenceSessions
	live := func() map[string]struct{} {
		ids, ok := census()
		if !ok {
			return nil
		}
		return ids
	}
	due := append([]queuedNudge(nil), held...)
	isHeld := make(map[string]bool, len(held))
	for _, item := range held {
		isHeld[item.ID] = true
	}
	add := func(item queuedNudge) {
		if isHeld[item.ID] || item.DeliverAfter.After(now) || (!item.ExpiresAt.IsZero() && !item.ExpiresAt.After(now)) {
			return
		}
		if queuedNudgeClaimableForTarget(target, item, live) {
			due = append(due, item)
		}
	}
	for _, item := range state.Pending {
		add(item)
	}
	for _, item := range state.InFlight {
		if !item.LeaseUntil.After(now) {
			add(item)
		}
	}
	return due
}
