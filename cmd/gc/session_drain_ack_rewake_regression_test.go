package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

// Regression guards for "drained seats never re-wake" (maintainer city,
// 2026-09-22/23; seat-claim defect 4).
//
// On the mc deploy line an agent drain-ack whose keyed re-authorization failed
// (refusal=lease_invalid/work_not_closed, lease_invalid/not_pool_managed, or an
// incomplete liveness observation) left the session row parked in
// state=draining/state_reason=drain-ack-stop-pending. The keyed lane parked it
// forever, its deadline "release" only requested a legacy pass, and the legacy
// finalizer was excluded from the row (the keyed exclusion fails open only for
// POOL-managed rows after 30m). Nobody finalized the row, so it held the
// pool's only slot / the named seat's identity while demand waited, until an
// operator ran `gc session close`.
//
// Main has no keyed reconciler: the stop-pending finalizer
// (finalizeDrainAckStopPendingSessions) owns every stop-pending row and the
// drain-ack decision needs no authorization lease. These tests drive the same
// tick ordering CityRuntime.tick uses (stop-pending finalize -> desired state
// -> session sync -> reconcile) and pin the outcome the city needs to run
// hands-off: a drained seat with pending demand restarts (named seat) or is
// replaced (pool seat) with no operator action, whatever became of the
// acknowledgement's trigger work.

// drainAckRewakeTick runs one controller tick in CityRuntime.tick order.
func drainAckRewakeTick(
	t *testing.T,
	cityPath string,
	cfg *config.City,
	sp runtime.Provider,
	store beads.Store,
	dops drainOps,
	dt *drainTracker,
	tracker *asyncStartTracker,
	clk clock.Clock,
	out io.Writer,
) {
	t.Helper()
	before, err := loadSessionBeads(store)
	if err != nil {
		t.Fatalf("loadSessionBeads(before finalize): %v", err)
	}
	finalizeDrainAckStopPendingSessions(
		cityPath, cfg, sp, beads.SessionStore{Store: store}, testSeatWork(cityPath, cfg, beads.SessionStore{Store: store}, nil), sessionInfosFromBeads(before),
		dops, dt, tracker, clk, events.Discard, out,
	)
	ds := buildDesiredState(cfg.EffectiveCityName(), cityPath, clk.Now().UTC(), cfg, sp, store, out)
	cfgNames := configuredSessionNames(cfg, cfg.EffectiveCityName(), store)
	syncSessionBeads(cityPath, store, ds.State, sp, cfgNames, cfg, clk, out, true)
	sessions, err := loadSessionBeads(store)
	if err != nil {
		t.Fatalf("loadSessionBeads: %v", err)
	}
	poolDesired := PoolDesiredCounts(ComputePoolDesiredStates(cfg, ds.AssignedWorkBeads, sessionInfosFromBeads(sessions), ds.ScaleCheckCounts))
	if poolDesired == nil {
		poolDesired = make(map[string]int)
	}
	mergeNamedSessionDemand(poolDesired, ds.NamedSessionDemand, cfg)
	snap := newSessionBeadSnapshot(sessions)
	reconcileSessionBeadsAtPathWithNamedDemand(
		context.Background(), cityPath, snap.OpenForReconcile(), snap, ds.State, cfgNames, cfg, sp,
		store, testSeatWork(cityPath, cfg, store, nil), dops, ds.AssignedWorkBeads, nil, nil, dt, nil, poolDesired,
		ds.NamedSessionDemand, ds.NamedSessionRoutedDemand, ds.StoreQueryPartial, ds.WorkSet, cfg.EffectiveCityName(),
		nil, clk, events.Discard, 0, 0, out, out,
		withAsyncDrainAckStopTracker(tracker),
	)
}

// settleAsyncDrainAckStops waits for the detached drain-ack stop goroutines
// to finish (the tracker's lifecycle signal) before the next tick observes
// liveness. wait latches the tracker as stopping, so a fresh, equivalent
// tracker replaces it for the following ticks.
func settleAsyncDrainAckStops(t *testing.T, tracker **asyncStartTracker) {
	t.Helper()
	if !(*tracker).wait(10 * time.Second) {
		t.Fatalf("async drain-ack stops did not finish")
	}
	*tracker = &asyncStartTracker{}
}

func dumpDrainAckRewakeState(t *testing.T, store beads.Store, sp *runtime.Fake, tick int) {
	t.Helper()
	all, err := store.List(beads.ListQuery{Type: sessionBeadType, IncludeClosed: true})
	if err != nil {
		t.Logf("tick %d: listing sessions: %v", tick, err)
		return
	}
	for _, b := range all {
		t.Logf("tick %d: %s status=%s state=%s reason=%s name=%s running=%v",
			tick, b.ID, b.Status, b.Metadata["state"], b.Metadata["state_reason"],
			b.Metadata["session_name"], sp.IsRunning(b.Metadata["session_name"]))
	}
}

// TestDrainAckStopPendingPoolSeatWithOpenTriggerIsReplaced pins the pool half:
// a max=1 (canonical, single-slot) pool seat whose agent drain-acked while its
// trigger work is still OPEN — the shape the deploy line refused as
// lease_invalid/work_not_closed — must release the only slot and a replacement
// must start for the still-ready routed work.
func TestDrainAckStopPendingPoolSeatWithOpenTriggerIsReplaced(t *testing.T) {
	cases := []struct {
		name string
		// parked: the row is already parked in drain-ack-stop-pending with a
		// dead runtime and an agent-stamped acknowledgement (the state the
		// deploy-line incident rows sat in). Otherwise the seat is live and
		// acks this tick.
		parked bool
	}{
		{name: "live_seat_acks_with_open_trigger"},
		{name: "parked_stop_pending_dead_runtime", parked: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			cityPath := t.TempDir()
			writeCityTOML(t, cityPath, "trace-town", "worker")
			cfg := &config.City{
				Workspace: config.Workspace{Name: "trace-town"},
				Session:   config.SessionConfig{Provider: "fake"},
				Agents: []config.Agent{{
					Name:              "worker",
					Dir:               "repo",
					StartCommand:      "true",
					MinActiveSessions: intPtr(0),
					MaxActiveSessions: intPtr(1),
				}},
			}
			store := beads.NewMemStore()
			sp := runtime.NewFake()
			trigger := createRoutedReadyBeadForReplacement(t, store, "repo/worker", "trigger work still open")

			seat := createCanonicalPoolSession(t, store, &cfg.Agents[0], now, 1)
			setPoolSessionActive(t, store, seat.ID)
			if err := store.SetMetadata(seat.ID, "gc.trigger_bead_id", trigger.ID); err != nil {
				t.Fatalf("stamp trigger: %v", err)
			}
			seat, err := store.Get(seat.ID)
			if err != nil {
				t.Fatalf("reload seat: %v", err)
			}
			name := seat.Metadata["session_name"]
			token := seat.Metadata["instance_token"]
			dops := newDrainOps(sp)
			if tc.parked {
				if err := store.SetMetadataBatch(seat.ID, map[string]string{
					"state":                               "draining",
					"state_reason":                        "drain-ack-stop-pending",
					"drain_at":                            now.Add(-2 * time.Hour).Format(time.RFC3339),
					"test_drain_ack_source":               "agent",
					"test_drain_ack_requester_session_id": seat.ID,
					"test_drain_ack_requester_instance_token": token,
				}); err != nil {
					t.Fatalf("park seat: %v", err)
				}
			} else {
				if err := sp.Start(context.Background(), name, runtime.Config{}); err != nil {
					t.Fatalf("start seat runtime: %v", err)
				}
				if err := dops.setDrainAck(name); err != nil {
					t.Fatalf("setDrainAck: %v", err)
				}
			}

			dt := newDrainTracker()
			tracker := &asyncStartTracker{}
			clk := &clock.Fake{Time: now}
			var out strings.Builder
			replacementRan := false
			originalClosed := false
			for tick := 0; tick < 6 && (!replacementRan || !originalClosed); tick++ {
				drainAckRewakeTick(t, cityPath, cfg, sp, store, dops, dt, tracker, clk, &out)
				if tick == 0 && !tc.parked {
					settleAsyncDrainAckStops(t, &tracker)
				}
				dumpDrainAckRewakeState(t, store, sp, tick)
				if got, err := store.Get(seat.ID); err == nil && got.Status == "closed" {
					originalClosed = true
				}
				open, err := loadSessionBeads(store)
				if err != nil {
					t.Fatalf("loadSessionBeads: %v", err)
				}
				for _, b := range open {
					if b.ID != seat.ID && b.Metadata["template"] == "repo/worker" && sp.IsRunning(b.Metadata["session_name"]) {
						replacementRan = true
					}
				}
				clk.Advance(30 * time.Second)
			}
			if !originalClosed {
				t.Errorf("drain-acked pool seat %s never released its slot (bead still open)\n%s", seat.ID, out.String())
			}
			if !replacementRan {
				t.Fatalf("no replacement pool seat started for the still-open routed trigger %s: the drained seat blocked the pool's only slot\n%s", trigger.ID, out.String())
			}
		})
	}
}

// TestDrainAckStopPendingNamedSeatRewakesOnDemand pins the named half — the
// olivia incident: an on_demand named seat (NOT pool-managed, so the deploy
// line refused it as lease_invalid/not_pool_managed and never handed it back)
// parked in drain-ack-stop-pending with a stale agent acknowledgement whose
// trigger is gone, while assignee-direct work waits for it. The finalizer must
// settle the stop and the SAME seat must wake for its work.
func TestDrainAckStopPendingNamedSeatRewakesOnDemand(t *testing.T) {
	for _, live := range []bool{false, true} {
		name := "runtime_dead"
		if live {
			name = "runtime_live"
		}
		t.Run(name, func(t *testing.T) {
			cfg := &config.City{
				Workspace: config.Workspace{Name: "test-city"},
				Agents: []config.Agent{{
					Name:              "mayor",
					StartCommand:      "true",
					MaxActiveSessions: intPtr(1),
					WorkQuery:         "printf ''",
				}},
				NamedSessions: []config.NamedSession{{Template: "mayor", Mode: "on_demand"}},
			}
			sessionName := config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, "mayor")
			cityPath := t.TempDir()
			store := beads.NewMemStore()
			now := time.Now().UTC()
			clk := &clock.Fake{Time: now}
			sp := runtime.NewFake()
			if _, err := store.Create(beads.Bead{Title: "work for the named seat", Type: "task", Status: "open", Assignee: "mayor"}); err != nil {
				t.Fatalf("create demand: %v", err)
			}
			seat, err := store.Create(beads.Bead{
				Title:  sessionName,
				Type:   sessionBeadType,
				Labels: []string{sessionBeadLabel},
				Metadata: map[string]string{
					"session_name":          sessionName,
					"alias":                 "mayor",
					"template":              "mayor",
					"state":                 "draining",
					"state_reason":          "drain-ack-stop-pending",
					"drain_at":              now.Add(-2 * time.Hour).Format(time.RFC3339),
					"generation":            "2",
					"instance_token":        "tok-1",
					"continuation_epoch":    "1",
					"test_drain_ack_source": "agent",
					"test_drain_ack_requester_instance_token": "tok-1",
					"gc.trigger_bead_id":                      "trigger-deleted-after-scope-finalized",
					namedSessionMetadataKey:                   "true",
					namedSessionIdentityMetadata:              "mayor",
					namedSessionModeMetadata:                  "on_demand",
				},
			})
			if err != nil {
				t.Fatalf("create parked seat: %v", err)
			}
			if err := store.SetMetadata(seat.ID, "test_drain_ack_requester_session_id", seat.ID); err != nil {
				t.Fatalf("stamp requester: %v", err)
			}
			dops := newDrainOps(sp)
			if live {
				// The acknowledging pane is still up: the agent acked and kept
				// sitting at its prompt.
				if err := sp.Start(context.Background(), sessionName, runtime.Config{}); err != nil {
					t.Fatalf("start seat runtime: %v", err)
				}
				_ = sp.SetMeta(sessionName, "GC_SESSION_ID", seat.ID)
				_ = sp.SetMeta(sessionName, "GC_INSTANCE_TOKEN", "tok-1")
				if err := dops.setDrainAck(sessionName); err != nil {
					t.Fatalf("setDrainAck: %v", err)
				}
			}

			dt := newDrainTracker()
			tracker := &asyncStartTracker{}
			var out strings.Builder
			startsBefore := 0
			for _, call := range sp.SnapshotCalls() {
				if call.Method == "Start" && call.Name == sessionName {
					startsBefore++
				}
			}
			rewoke := false
			for tick := 0; tick < 6 && !rewoke; tick++ {
				drainAckRewakeTick(t, cityPath, cfg, sp, store, dops, dt, tracker, clk, &out)
				if tick == 0 && live {
					settleAsyncDrainAckStops(t, &tracker)
				}
				dumpDrainAckRewakeState(t, store, sp, tick)
				starts := 0
				for _, call := range sp.SnapshotCalls() {
					if call.Method == "Start" && call.Name == sessionName {
						starts++
					}
				}
				got, err := store.Get(seat.ID)
				if err != nil {
					t.Fatalf("reload seat: %v", err)
				}
				rewoke = starts > startsBefore && sp.IsRunning(sessionName) && got.Status != "closed" &&
					got.Metadata["state_reason"] != "drain-ack-stop-pending"
				clk.Advance(30 * time.Second)
			}
			if !rewoke {
				t.Fatalf("named seat %s parked in drain-ack-stop-pending never re-woke for its assigned work\n%s", seat.ID, out.String())
			}
			open, err := loadSessionBeads(store)
			if err != nil {
				t.Fatalf("loadSessionBeads: %v", err)
			}
			if len(open) != 1 || open[0].ID != seat.ID {
				ids := make([]string, 0, len(open))
				for _, b := range open {
					ids = append(ids, b.ID)
				}
				t.Fatalf("open session beads = %v, want exactly the original named seat %s", ids, seat.ID)
			}
		})
	}
}

// namedOrphanFake is the ownerless runtime fake plus Start, so a recreated
// named session shows up as running to the tick that starts it.
type namedOrphanFake struct {
	*ownerlessFake
}

func (f *namedOrphanFake) Start(ctx context.Context, name string, cfg runtime.Config) error {
	of := f.ownerlessFake
	if err := of.Start(ctx, name, cfg); err != nil {
		return err
	}
	of.visible[name] = true
	of.live[name] = true
	delete(of.dead, name)
	return nil
}

// namedOrphanCase is the gc-snsf.264 wedge: the named session's old row was
// deleted while its tmux runtime stayed alive with GC_DRAIN_ACK=1, and the
// replacement row seat holds the same session name in drain-ack-stop-pending.
type namedOrphanCase struct {
	*ownerlessCase
	cfg   *config.City
	seat  beads.Bead
	name  string
	now   time.Time
	owner *ownerlessReap
	// reap runs one closed-bead reap tick at at.
	reap func(at time.Time) int
}

func newNamedOrphanCase(t *testing.T) *namedOrphanCase {
	t.Helper()
	now := time.Now().UTC()
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Session:   config.SessionConfig{Provider: "fake"},
		Agents: []config.Agent{{
			Name:              "deacon",
			StartCommand:      "true",
			MaxActiveSessions: intPtr(1),
			WorkQuery:         "printf ''",
		}},
		NamedSessions: []config.NamedSession{{Template: "deacon", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(cfg.EffectiveCityName(), cfg.Workspace, "deacon")
	store := beads.NewMemStore()
	seat, err := store.Create(beads.Bead{
		Title:  sessionName,
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name":          sessionName,
			"alias":                 "deacon",
			"template":              "deacon",
			"state":                 "draining",
			"state_reason":          "drain-ack-stop-pending",
			"drain_at":              now.Add(-2 * time.Hour).Format(time.RFC3339),
			"generation":            "2",
			"instance_token":        "tok-new",
			"continuation_epoch":    "1",
			"test_drain_ack_source": "agent",
			"test_drain_ack_requester_instance_token": "tok-new",
			namedSessionMetadataKey:                   "true",
			namedSessionIdentityMetadata:              "deacon",
			namedSessionModeMetadata:                  "always",
		},
	})
	if err != nil {
		t.Fatalf("create replacement named row: %v", err)
	}

	rec := events.NewFake()
	ownerless := &ownerlessReap{
		sightings: &ownerlessSightings{},
		owners:    ownerLookup{stores: []beads.Store{store}},
		rec:       rec,
		gap:       ownerlessReapConfirmAfter,
		grace:     time.Minute,
		now:       now,
		clock:     func() time.Time { return now },
	}
	oc := &ownerlessCase{
		city:      cityPath,
		sp:        &ownerlessFake{deadRuntimeArtifactProvider: newDeadRuntimeArtifactProvider(), alive: map[string]bool{}, attached: map[string]bool{}, attachErr: map[string]error{}, created: map[string]time.Time{sessionName: now.Add(-time.Hour)}, freshErrs: map[string]error{}},
		store:     store,
		sightings: ownerless.sightings,
		gap:       ownerless.gap,
		rec:       rec,
	}
	oc.sp.visible[sessionName] = true
	oc.sp.live[sessionName] = true
	oc.sp.alive[sessionName] = true
	for k, v := range map[string]string{
		"GC_SESSION_ID":     "gc-deleted-owner",
		"GC_INSTANCE_TOKEN": "tok-old",
		"GC_CITY_PATH":      cityPath,
		"GC_DRAIN_ACK":      "1",
	} {
		if err := oc.sp.SetMeta(sessionName, k, v); err != nil {
			t.Fatalf("set orphan runtime %s: %v", k, err)
		}
	}
	tickReap := func(at time.Time) int {
		before, err := loadSessionBeads(store)
		if err != nil {
			t.Fatalf("loadSessionBeads before reap: %v", err)
		}
		ownerless.now = at
		ownerless.clock = func() time.Time { return at }
		return reapRuntimesBoundToClosedBeadsWith(store, newSessionBeadSnapshot(before), nil, oc.sp, nil, cityPath, ownerless, &oc.stderr)
	}

	return &namedOrphanCase{ownerlessCase: oc, cfg: cfg, seat: seat, name: sessionName, now: now, owner: ownerless, reap: tickReap}
}

// TestOwnerlessAckedRuntimeStopsForNamedStopPendingReplacement reproduces the
// gc-snsf.264 wedge: the named session's old row was deleted while its tmux
// runtime stayed alive with GC_DRAIN_ACK=1; the replacement row has the same
// session name, a new instance token, and sits in drain-ack-stop-pending. The
// token fence skips every ordinary stop because the runtime belongs to the
// missing row. The ownerless reap must stop that acknowledged orphan on a
// confirmed sighting, and the named session must be recreated under the
// replacement row.
func TestOwnerlessAckedRuntimeStopsForNamedStopPendingReplacement(t *testing.T) {
	c := newNamedOrphanCase(t)
	oc, cfg, cityPath, store, seat, sessionName, now, tickReap := c.ownerlessCase, c.cfg, c.city, c.store, c.seat, c.name, c.now, c.reap
	rec := c.rec
	sp := &namedOrphanFake{ownerlessFake: c.sp}
	if n := tickReap(now); n != 0 || oc.sp.stopCalls[sessionName] != 0 {
		t.Fatalf("first sighting: reaped %d, stops %d; want the acked orphan left running until confirmed; stderr=%q", n, oc.sp.stopCalls[sessionName], oc.stderr.String())
	}
	if n := tickReap(now.Add(ownerlessReapConfirmAfter)); n != 1 || oc.sp.stopCalls[sessionName] != 1 {
		t.Fatalf("confirmed sighting: reaped %d, stops %d; want the acked ownerless runtime stopped; stderr=%q", n, oc.sp.stopCalls[sessionName], oc.stderr.String())
	}
	if sp.IsRunning(sessionName) {
		t.Fatal("ownerless runtime is still running after its confirmed reap")
	}
	if len(rec.Events) != 1 || !strings.Contains(rec.Events[0].Message, "stopped live runtime") || !strings.Contains(rec.Events[0].Message, seat.ID) {
		t.Fatalf("events %+v, want one saying a live runtime was stopped for replacement row %s", rec.Events, seat.ID)
	}
	if got := oc.stderr.String(); !strings.Contains(got, "stopped live runtime") || !strings.Contains(got, seat.ID) {
		t.Fatalf("stderr %q, want it to say a live runtime was stopped for replacement row %s", got, seat.ID)
	}

	dops := newDrainOps(sp)
	dt := newDrainTracker()
	tracker := &asyncStartTracker{}
	clk := &clock.Fake{Time: now.Add(2 * ownerlessReapConfirmAfter)}
	var out strings.Builder
	recreated := false
	for tick := 0; tick < 6 && !recreated; tick++ {
		drainAckRewakeTick(t, cityPath, cfg, sp, store, dops, dt, tracker, clk, &out)
		got, err := store.Get(seat.ID)
		if err != nil {
			t.Fatalf("reload replacement row: %v", err)
		}
		recreated = sp.IsRunning(sessionName) && got.Status != "closed" &&
			got.Metadata["state_reason"] != "drain-ack-stop-pending"
		clk.Advance(30 * time.Second)
	}
	if !recreated {
		t.Fatalf("named session %s was not recreated after its ownerless runtime was reaped\n%s", sessionName, out.String())
	}
}

func (c *namedOrphanCase) setRow(t *testing.T, key, value string) {
	t.Helper()
	if err := c.store.SetMetadata(c.seat.ID, key, value); err != nil {
		t.Fatalf("set row %s: %v", key, err)
	}
}

func (c *namedOrphanCase) setAck(t *testing.T, value string) {
	t.Helper()
	if err := c.sp.SetMeta(c.name, "GC_DRAIN_ACK", value); err != nil {
		t.Fatalf("set GC_DRAIN_ACK: %v", err)
	}
}

// TestOwnerlessLiveRuntimeRefusals: each gate of the live exception, on its
// own, leaves the wedge's runtime running.
func TestOwnerlessLiveRuntimeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(t *testing.T, c *namedOrphanCase)
	}{
		{"no drain ack", func(t *testing.T, c *namedOrphanCase) { c.setAck(t, "") }},
		{"row not parked", func(t *testing.T, c *namedOrphanCase) {
			c.setRow(t, "state", "active")
			c.setRow(t, "state_reason", "")
		}},
		{"row not a named session", func(t *testing.T, c *namedOrphanCase) { c.setRow(t, namedSessionMetadataKey, "") }},
		{"attached", func(_ *testing.T, c *namedOrphanCase) { c.sp.attached[c.name] = true }},
		{"young", func(_ *testing.T, c *namedOrphanCase) { c.sp.created[c.name] = c.now }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newNamedOrphanCase(t)
			c.owner.grace = time.Hour
			c.sp.created[c.name] = c.now.Add(-2 * time.Hour)
			tc.set(t, c)
			for i := range 3 {
				if n := c.reap(c.now.Add(time.Duration(i) * ownerlessReapConfirmAfter)); n != 0 || c.sp.stopCalls[c.name] != 0 {
					t.Fatalf("tick %d: reaped %d, stops %d; want the runtime left running; stderr=%q", i, n, c.sp.stopCalls[c.name], c.stderr.String())
				}
			}
		})
	}
}

// TestOwnerlessLiveRuntimeRechecksUnderTheLease: what changes after the
// confirming check and before the lease refuses the stop, and the runtime then
// needs two new sightings once it qualifies again.
func TestOwnerlessLiveRuntimeRechecksUnderTheLease(t *testing.T) {
	for _, tc := range []struct {
		name          string
		change, again func(t *testing.T, c *namedOrphanCase)
	}{
		{
			"ack removed",
			func(t *testing.T, c *namedOrphanCase) { c.setAck(t, "") },
			func(t *testing.T, c *namedOrphanCase) { c.setAck(t, "1") },
		},
		{
			"row unparked",
			func(t *testing.T, c *namedOrphanCase) { c.setRow(t, "state", "active") },
			func(t *testing.T, c *namedOrphanCase) { c.setRow(t, "state", "draining") },
		},
		{
			"row renamed",
			func(t *testing.T, c *namedOrphanCase) { c.setRow(t, "session_name", "renamed") },
			func(t *testing.T, c *namedOrphanCase) { c.setRow(t, "session_name", c.name) },
		},
		{
			"row closed",
			func(t *testing.T, c *namedOrphanCase) {
				if err := c.store.Close(c.seat.ID); err != nil {
					t.Fatalf("close row: %v", err)
				}
			},
			nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newNamedOrphanCase(t)
			changed := false
			c.sp.onAttachRead = func(n int) {
				if n == 2 { // the second sighting's check, the last read before the lease
					changed = true
					tc.change(t, c)
				}
			}
			at := func(i int) int { return c.reap(c.now.Add(time.Duration(i) * ownerlessReapConfirmAfter)) }
			at(0)
			if n := at(1); !changed || n != 0 || c.sp.stopCalls[c.name] != 0 {
				t.Fatalf("changed %v: reaped %d, stops %d; want the recheck under the lease to refuse; stderr=%q", changed, n, c.sp.stopCalls[c.name], c.stderr.String())
			}
			if tc.again == nil {
				return
			}
			tc.again(t, c)
			if n := at(2); n != 0 {
				t.Fatalf("first sighting after qualifying again: reaped %d; want none", n)
			}
			if n := at(3); n != 1 {
				t.Fatalf("second sighting after qualifying again: reaped %d; want 1; stderr=%q", n, c.stderr.String())
			}
		})
	}
}

// TestOwnerlessLiveRuntimeNeedsTwoNewSightings: a live runtime that stops
// qualifying between ticks loses its first sighting.
func TestOwnerlessLiveRuntimeNeedsTwoNewSightings(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stop, again func(t *testing.T, c *namedOrphanCase)
	}{
		{
			"ack, no ack, ack",
			func(t *testing.T, c *namedOrphanCase) { c.setAck(t, "") },
			func(t *testing.T, c *namedOrphanCase) { c.setAck(t, "1") },
		},
		{
			"attach and detach",
			func(_ *testing.T, c *namedOrphanCase) { c.sp.attached[c.name] = true },
			func(_ *testing.T, c *namedOrphanCase) { c.sp.attached[c.name] = false },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newNamedOrphanCase(t)
			at := func(i int) int { return c.reap(c.now.Add(time.Duration(i) * ownerlessReapConfirmAfter)) }
			at(0)
			tc.stop(t, c)
			at(1)
			tc.again(t, c)
			if n := at(2); n != 0 {
				t.Fatalf("first sighting after qualifying again: reaped %d; want none", n)
			}
			if n := at(3); n != 1 {
				t.Fatalf("second sighting after qualifying again: reaped %d; want 1; stderr=%q", n, c.stderr.String())
			}
		})
	}
}

// TestOwnerlessDoctorNamesTheLiveStop: the doctor reports a live runtime the
// controller will stop by the reap's own rule.
func TestOwnerlessDoctorNamesTheLiveStop(t *testing.T) {
	c := newNamedOrphanCase(t)
	findings := func() string {
		sessions, err := loadSessionBeadSnapshot(c.store)
		if err != nil {
			t.Fatalf("loadSessionBeadSnapshot: %v", err)
		}
		got, err := ownerlessRuntimeFindings(c.owners(), sessions, c.sp, c.city, c.now, time.Minute)
		if err != nil {
			t.Fatalf("findings: %v", err)
		}
		return strings.Join(got, "\n")
	}
	if got := findings(); !strings.Contains(got, "the controller will stop it") || !strings.Contains(got, c.seat.ID) {
		t.Fatalf("findings %q, want the live stop named with row %s", got, c.seat.ID)
	}
	c.setAck(t, "")
	if got := findings(); !strings.Contains(got, "(alive)") {
		t.Fatalf("findings %q, want the unacknowledged runtime left alive", got)
	}
}
