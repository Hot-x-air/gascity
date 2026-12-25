package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// ackedSeat is a live pool seat that acknowledged its own drain with nobody
// asking it to stop, as `gc runtime drain-ack` leaves it: an agent-sourced ack
// stamped with the seat's own incarnation. desired reports whether the city
// still wants the seat; each answer has its own drain-ack arm.
func ackedSeat(t *testing.T, desired bool) (*reconcilerTestEnv, beads.Bead) {
	t.Helper()
	env := newReconcilerTestEnv(t)
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker", StartCommand: "cmd", MaxActiveSessions: intPtr(1)}}}
	rt := runtime.Config{Command: "cmd"}
	if desired {
		env.desiredState["worker"] = TemplateParams{TemplateName: "worker", InstanceName: "worker", Alias: "worker", Command: "cmd"}
	}
	if err := env.sp.Start(context.Background(), "worker", rt); err != nil {
		t.Fatalf("Start: %v", err)
	}
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": runtime.CoreFingerprint(rt),
		"started_live_hash":   runtime.LiveFingerprint(rt),
	})
	for k, v := range map[string]string{
		drainAckRequesterInstanceTokenKey: drainAckInstanceTokenDigest("test-token"),
		reconcilerDrainAckSourceKey:       drainAckSourceAgentValue,
		"GC_DRAIN_ACK":                    "1",
	} {
		if err := env.sp.SetMeta("worker", k, v); err != nil {
			t.Fatalf("SetMeta(%s): %v", k, err)
		}
	}
	return env, session
}

func (e *reconcilerTestEnv) assignWork(t *testing.T, sessionID, status string) {
	t.Helper()
	e.assignBead(t, beads.Bead{Title: "claimed step", Type: "task", Assignee: sessionID}, status)
}

func (e *reconcilerTestEnv) assignBead(t *testing.T, bead beads.Bead, status string) {
	t.Helper()
	work, err := e.store.Create(bead)
	if err != nil {
		t.Fatalf("Create(work): %v", err)
	}
	// Create always opens a bead; the claim's status is a second write.
	if err := e.store.Update(work.ID, beads.UpdateOpts{Status: &status}); err != nil {
		t.Fatalf("Update(work): %v", err)
	}
}

func (e *reconcilerTestEnv) tickAcked(session beads.Bead) {
	desired := map[string]int{}
	if len(e.desiredState) > 0 {
		desired["worker"] = 1
	}
	e.reconcileWithPoolDesiredAndDrainOps([]beads.Bead{session}, desired, newDrainOps(e.sp))
	e.stops.wait(-1)
}

func assertAckedSeat(t *testing.T, env *reconcilerTestEnv, id string, wantKept bool) {
	t.Helper()
	got, err := env.store.Get(id)
	if err != nil {
		t.Fatalf("Get(%s): %v", id, err)
	}
	ack, _ := env.sp.GetMeta("worker", "GC_DRAIN_ACK")
	kept := env.sp.IsRunning("worker") && got.Metadata["state"] != "draining" && ack == ""
	if kept != wantKept {
		t.Fatalf("seat kept = %v, want %v (running=%v state=%q reason=%q ack=%q)\nstdout=%s\nstderr=%s", kept, wantKept,
			env.sp.IsRunning("worker"), got.Metadata["state"], got.Metadata["state_reason"], ack, env.stdout.String(), env.stderr.String())
	}
}

// TestAgentDrainAck_ClaimAfterAckKeepsTheSeat: a reminder made an acked seat
// claim again before the reconciler's tick. The claim supersedes the ack in
// both drain-ack arms, so the seat keeps running its new work.
func TestAgentDrainAck_ClaimAfterAckKeepsTheSeat(t *testing.T) {
	for name, desired := range map[string]bool{"desired": true, "not desired": false} {
		t.Run(name, func(t *testing.T) {
			env, session := ackedSeat(t, desired)
			env.assignWork(t, session.ID, "in_progress")
			env.tickAcked(session)
			assertAckedSeat(t, env, session.ID, true)
		})
	}
}

// TestAgentDrainAck_ClaimDuringStopPendingMarkKeepsTheSeat: the claim's fence
// read the row before the mark and its write landed after the pre-mark check.
func TestAgentDrainAck_ClaimDuringStopPendingMarkKeepsTheSeat(t *testing.T) {
	env, session := ackedSeat(t, true)
	inner := env.store
	wrapped := &claimAtDrainMarkStore{Store: inner, sessionID: session.ID}
	wrapped.claim = func() { env.assignWork(t, session.ID, "in_progress") }
	env.store = wrapped
	env.tickAcked(session)
	if !wrapped.fired {
		t.Fatal("the stop-pending mark was never written, so the claim did not land in the window")
	}
	assertAckedSeat(t, env, session.ID, true)
}

// TestAgentDrainAck_StillStopsTheSeat pins what does not supersede an ack.
func TestAgentDrainAck_StillStopsTheSeat(t *testing.T) {
	set := func(key, value string) func(*testing.T, *reconcilerTestEnv, string) {
		return func(t *testing.T, env *reconcilerTestEnv, id string) {
			env.assignWork(t, id, "in_progress")
			if err := env.sp.SetMeta("worker", key, value); err != nil {
				t.Fatalf("SetMeta(%s): %v", key, err)
			}
		}
	}
	for name, arrange := range map[string]func(*testing.T, *reconcilerTestEnv, string){
		"idle seat": func(*testing.T, *reconcilerTestEnv, string) {},
		"only pre-assigned open work": func(t *testing.T, env *reconcilerTestEnv, id string) {
			env.assignWork(t, id, "open")
		},
		"acked for it by an operator": set(drainAckRequesterInstanceTokenKey, ""),
		"a drain was requested":       set("GC_DRAIN", "1"),
		// The ack keeps these two on the seat, so they may be older than it.
		"a kept named-identity claim": func(t *testing.T, env *reconcilerTestEnv, id string) {
			if err := env.store.SetMetadata(id, sessionpkg.NamedSessionIdentityMetadata, "rig/worker"); err != nil {
				t.Fatalf("SetMetadata: %v", err)
			}
			env.assignWork(t, "rig/worker", "in_progress")
		},
		"a kept claim no lane serves": func(t *testing.T, env *reconcilerTestEnv, id string) {
			env.assignBead(t, beads.Bead{
				Title: "unserved", Type: "task", Assignee: id,
				Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "gone"},
			}, "in_progress")
		},
	} {
		t.Run(name, func(t *testing.T) {
			env, session := ackedSeat(t, true)
			arrange(t, env, session.ID)
			row, err := env.store.Get(session.ID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			env.tickAcked(row)
			assertAckedSeat(t, env, session.ID, false)
		})
	}
}

// supersededInputs is what agentDrainAckSupersededByClaim reads for a seat that
// claimed after its ack.
func supersededInputs(t *testing.T) (*reconcilerTestEnv, sessionpkg.Info, *SeatWork) {
	t.Helper()
	env, session := ackedSeat(t, true)
	env.assignWork(t, session.ID, "in_progress")
	row, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	info := sessionInfoFromBead(row)
	legs := testWorkLegs("", env.cfg, env.store, nil)
	return env, info, seatWorkFor(legs, releaseScope(info, env.cfg))
}

// drainDuringReadStore requests a drain while the seat's work is being read.
type drainDuringReadStore struct {
	beads.Store
	request func()
}

func (s *drainDuringReadStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.request()
	return s.Store.List(q)
}

// TestAgentDrainAck_DrainRequestedDuringWorkReadStands: a request that arrives
// while the work is read still stops the seat, and one that arrives later is
// never erased by the clear.
func TestAgentDrainAck_DrainRequestedDuringWorkReadStands(t *testing.T) {
	env, session := ackedSeat(t, true)
	env.assignWork(t, session.ID, "in_progress")
	request := func() {
		if err := env.sp.SetMeta("worker", "GC_DRAIN", "1"); err != nil {
			t.Errorf("SetMeta: %v", err)
		}
	}
	env.store = &drainDuringReadStore{Store: env.store, request: request}
	env.tickAcked(session)
	assertAckedSeat(t, env, session.ID, false)

	env, _ = ackedSeat(t, true)
	request()
	if !clearSupersededAgentDrainAck(env.sp, "worker", &env.stderr) {
		t.Fatal("clearSupersededAgentDrainAck = false")
	}
	if v, _ := env.sp.GetMeta("worker", "GC_DRAIN"); v == "" {
		t.Fatal("clearing the ack erased an operator's drain request")
	}
}

// failingRemoveProvider refuses to remove the metadata keys in refuse.
type failingRemoveProvider struct {
	runtime.Provider
	refuse map[string]bool
}

func (p failingRemoveProvider) RemoveMeta(name, key string) error {
	if p.refuse[key] {
		return errors.New("remove refused")
	}
	return p.Provider.RemoveMeta(name, key)
}

// TestAgentDrainAck_FailedClear: an ack that cannot be removed is honored in
// both halves, with no revert; residue beside a removed ack is not.
func TestAgentDrainAck_FailedClear(t *testing.T) {
	for name, tc := range map[string]struct {
		refuse map[string]bool
		want   bool
	}{
		"the ack stays":      {map[string]bool{"GC_DRAIN_ACK": true}, false},
		"only residue stays": {map[string]bool{reconcilerDrainAckSourceKey: true, drainAckRequesterInstanceTokenKey: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			env, info, sw := supersededInputs(t)
			sp := failingRemoveProvider{Provider: env.sp, refuse: tc.refuse}
			marked, stop, ok := markDrainAckStopPending(legacyAct{cityPath: t.TempDir(), store: env.store, sp: sp, cfg: env.cfg, stderr: &env.stderr}, info, newDrainOps(sp), nil, env.clk)
			if !ok {
				t.Fatalf("mark did not land: %s", env.stderr.String())
			}
			if _, got := abandonAgentStopPendingOnClaim(sessionFrontDoor(env.store), sp, newDrainOps(sp), nil, sw, info, marked, stop, "worker", &env.stderr); got != tc.want {
				t.Fatalf("stop abandoned = %v, want %v; stderr=%s", got, tc.want, env.stderr.String())
			}
			row, err := env.store.Get(info.ID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if reverted := row.Metadata["state"] != "draining"; reverted != tc.want {
				t.Fatalf("mark reverted = %v, want %v", reverted, tc.want)
			}
		})
	}
}

// TestAgentDrainAck_StableAliasClaimSaysNothing: the ack neither refuses over
// nor releases a claim held under the seat's stable alias, so such a claim can
// be older than the ack and must not cancel it.
func TestAgentDrainAck_StableAliasClaimSaysNothing(t *testing.T) {
	const alias = "furiosa"
	env, session := ackedSeat(t, true)
	if err := env.store.SetMetadata(session.ID, "alias", alias); err != nil {
		t.Fatal(err)
	}
	env.assignBead(t, beads.Bead{
		Title: "older than the ack", Type: "task", Assignee: alias,
		Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"},
	}, "in_progress")
	row, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if held := releaseDrainAckClaims(testWorkLegs("", env.cfg, env.store, nil), row, true, time.Minute, &env.stderr); len(held) != 0 {
		t.Fatalf("the ack was refused over %v", held)
	}
	left, err := env.store.List(beads.ListQuery{Assignee: alias, Status: "in_progress"})
	if err != nil || len(left) != 1 {
		t.Fatalf("claims the ack left under the alias = %d (%v), want 1", len(left), err)
	}
	env.tickAcked(row)
	assertAckedSeat(t, env, session.ID, false)
}
