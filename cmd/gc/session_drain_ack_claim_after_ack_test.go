package main

import (
	"context"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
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
	work, err := e.store.Create(beads.Bead{Title: "claimed step", Type: "task", Assignee: sessionID})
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
	} {
		t.Run(name, func(t *testing.T) {
			env, session := ackedSeat(t, true)
			arrange(t, env, session.ID)
			env.tickAcked(session)
			assertAckedSeat(t, env, session.ID, false)
		})
	}
}
