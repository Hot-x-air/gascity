package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/convoy"
)

// unheldInputVerdict is the input check of a claim test whose workflow input is
// open and on no hold.
func unheldInputVerdict(context.Context, string, []string, beads.Bead, []string, workflowInputAbsenceProver) (workflowInputVerdict, error) {
	return workflowInputVerdict{}, nil
}

func heldInputWork(t *testing.T, store beads.Store, root beads.Bead) string {
	t.Helper()
	members, err := convoy.MembersIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, root.Metadata[beadmeta.InputConvoyIDMetadataKey], true)
	if err != nil || len(members) != 1 {
		t.Fatalf("convoy members = %d, %v; want 1", len(members), err)
	}
	return members[0].ID
}

func updateHeldInputBead(t *testing.T, store beads.Store, id string, opts beads.UpdateOpts) {
	t.Helper()
	if err := store.Update(id, opts); err != nil {
		t.Fatalf("update %s: %v", id, err)
	}
}

func heldInputServedIDs(candidates []beads.Bead, ops hookClaimOps) []string {
	opts := hookClaimOptions{Assignee: "worker-1", IdentityCandidates: []string{"worker-1"}, RouteTargets: []string{"rig/worker"}}
	var ids []string
	for _, b := range retireDoneWorkflowCandidates(candidates, opts, ops, "/work", io.Discard) {
		ids = append(ids, b.ID)
	}
	return ids
}

// gc-snsf.365: a hold put on the tracked work after the sling keeps its step
// queued, and lifting the hold serves the same step with no new sling.
func TestHookClaimHeldInputLeavesStepQueued(t *testing.T) {
	store, root, step := seedDoneWorkflow(t, "open")
	work := heldInputWork(t, store, root)
	plain := beads.Bead{ID: "plain", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker"}}
	ops := hookClaimOps{
		InputVerdict: func(ctx context.Context, _ string, _ []string, candidate beads.Bead, ids []string, prove workflowInputAbsenceProver) (workflowInputVerdict, error) {
			return workflowInputDone(ctx, beadstest.Work(store), candidate, ids, prove)
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			t.Errorf("retired %s; a held workflow must stay", verdict.RootID)
			return nil
		},
	}
	candidates := []beads.Bead{step, plain}
	want := []string{step.ID, plain.ID}
	if got := heldInputServedIDs(candidates, ops); !slices.Equal(got, want) {
		t.Fatalf("unheld: served %v, want %v", got, want)
	}
	for _, label := range []string{beadmeta.HoldMayorLabel, "hold:claude-weekly-reset"} {
		updateHeldInputBead(t, store, work, beads.UpdateOpts{Labels: []string{label}})
		if got := heldInputServedIDs(candidates, ops); !slices.Equal(got, []string{plain.ID}) {
			t.Fatalf("%s: served %v, want only %s", label, got, plain.ID)
		}
		updateHeldInputBead(t, store, work, beads.UpdateOpts{RemoveLabels: []string{label}})
		if got := heldInputServedIDs(candidates, ops); !slices.Equal(got, want) {
			t.Fatalf("%s lifted: served %v, want %v", label, got, want)
		}
	}
	// A step this seat already started is not a new pickup.
	updateHeldInputBead(t, store, work, beads.UpdateOpts{Labels: []string{beadmeta.HoldMayorLabel}})
	started := step
	started.Status, started.Assignee = "in_progress", "worker-1"
	if got := heldInputServedIDs([]beads.Bead{started}, ops); !slices.Equal(got, []string{step.ID}) {
		t.Fatalf("own started step: served %v, want %s", got, step.ID)
	}
}

func TestHookClaimHeldInputFailedLookupIsNotNoHold(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"store error", errors.New("store timed out"), 0},
		{"root in no store here", fmt.Errorf("loading workflow root: %w", beads.ErrNotFound), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := hookClaimOps{
				InputVerdict: func(context.Context, string, []string, beads.Bead, []string, workflowInputAbsenceProver) (workflowInputVerdict, error) {
					return workflowInputVerdict{RootID: "root-1"}, tc.err
				},
				RetireWorkflow: func(context.Context, string, []string, workflowInputVerdict) error { return nil },
			}
			step := beads.Bead{ID: "step-1", Status: "open", Metadata: map[string]string{
				beadmeta.RootBeadIDMetadataKey: "root-1", beadmeta.RoutedToMetadataKey: "rig/worker",
			}}
			if got := heldInputServedIDs([]beads.Bead{step}, ops); len(got) != tc.want {
				t.Fatalf("served %v, want %d candidate(s)", got, tc.want)
			}
		})
	}
}

// The sweep carries the hold onto open steps, which takes them out of the ready
// claim window and controller demand, and removes only what it added.
func TestWorkflowInputSweepMirrorsHeldInput(t *testing.T) {
	store, root, step := seedDoneWorkflow(t, "open")
	work := heldInputWork(t, store, root)
	manual, err := store.Create(beads.Bead{Title: "held by hand", Labels: []string{beadmeta.HoldExternalLabel}, Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey: root.ID,
	}})
	if err != nil {
		t.Fatalf("create step: %v", err)
	}
	cr := &CityRuntime{stderr: io.Discard}
	scope := workflowInputSweepScope{name: "city", graph: beads.GraphStore{Store: store}, work: beads.WorkStore{Store: store}}
	sweep := func() (beads.Bead, beads.Bead) {
		t.Helper()
		var report workflowInputSweepReport
		cr.retireSettledInputWorkflowsInScope(context.Background(), scope, &report)
		if report.Retired != 0 || report.Failed != 0 {
			t.Fatalf("report = %+v, want nothing retired or failed", report)
		}
		a, err := store.Get(step.ID)
		if err != nil {
			t.Fatal(err)
		}
		b, err := store.Get(manual.ID)
		if err != nil {
			t.Fatal(err)
		}
		return a, b
	}

	updateHeldInputBead(t, store, work, beads.UpdateOpts{Labels: []string{beadmeta.HoldMayorLabel}})
	mirrored, byHand := sweep()
	if !beadmeta.HasDispatchHold(mirrored.Labels) || mirrored.Metadata[beadmeta.InputHoldMetadataKey] != "true" {
		t.Fatalf("held: step labels=%v metadata=%v, want a mirrored hold", mirrored.Labels, mirrored.Metadata)
	}
	if byHand.Metadata[beadmeta.InputHoldMetadataKey] != "" {
		t.Fatalf("held: the sweep claimed a hand-held step: %v", byHand.Metadata)
	}

	updateHeldInputBead(t, store, work, beads.UpdateOpts{RemoveLabels: []string{beadmeta.HoldMayorLabel}})
	mirrored, byHand = sweep()
	if beadmeta.HasHoldLabel(mirrored.Labels) || mirrored.Metadata[beadmeta.InputHoldMetadataKey] != "" {
		t.Fatalf("lifted: step labels=%v metadata=%v, want the mirrored hold gone", mirrored.Labels, mirrored.Metadata)
	}
	if !beadmeta.HasDispatchHold(byHand.Labels) {
		t.Fatalf("lifted: the hand-held step lost its hold: %v", byHand.Labels)
	}
}
