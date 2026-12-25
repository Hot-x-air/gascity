package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// retireScanStep is a routed, claimable mol-do-work step under rootID.
func retireScanStep(id, rootID string) beads.Bead {
	return beads.Bead{
		ID:     id,
		Status: "open",
		Metadata: map[string]string{
			beadmeta.RootBeadIDMetadataKey: rootID,
			beadmeta.RoutedToMetadataKey:   "worker",
		},
	}
}

// runInputCheckClaim runs one claim and returns its JSON result and stderr.
func runInputCheckClaim(t *testing.T, ops hookClaimOps) (hookClaimJSONResult, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/rig", slowStoreClaimOptions, ops, &stdout, &stderr)
	return hookClaimResultOf(t, &stdout, &stderr), stderr.String()
}

// TestDoHookClaimChecksTheInputOfOneCandidate is the gc-snsf.212 cost pin: the
// input reads of a claim do not grow with the number of candidates served.
func TestDoHookClaimChecksTheInputOfOneCandidate(t *testing.T) {
	reads := func(candidates int) int32 {
		store := newInputBatchCountingStore()
		var steps []beads.Bead
		for range candidates {
			_, step := seedInputBatchWorkflow(t, store, "self")
			steps = append(steps, step)
		}
		var retired []string
		ops := slowStoreClaimOps(t, store, steps, nil, &retired)
		ops.InvokedAt = time.Now()
		store.resetCounts()
		result, stderr := runInputCheckClaim(t, ops)
		if result.Action != "work" || result.BeadID != steps[0].ID || len(retired) != 0 {
			t.Fatalf("result = %+v, retired %v, want the first candidate claimed (stderr=%q)", result, retired, stderr)
		}
		return store.reads()
	}
	one, eighteen := reads(1), reads(18)
	if one == 0 || eighteen != one {
		t.Fatalf("input reads = %d for 1 candidate and %d for 18, want the same non-zero count", one, eighteen)
	}
}

// TestDoHookClaimRetiresASettledFirstCandidateAndClaimsTheNext: a settled
// workflow is retired, all its steps are passed over on one check, and the
// next live candidate is claimed.
func TestDoHookClaimRetiresASettledFirstCandidateAndClaimsTheNext(t *testing.T) {
	store := newInputBatchCountingStore()
	root, settled := seedInputBatchWorkflow(t, store, "closed")
	sibling := settled
	sibling.ID = settled.ID + "-sibling"
	_, live := seedInputBatchWorkflow(t, store, "self")
	var retired []string
	ops := slowStoreClaimOps(t, store, []beads.Bead{settled, sibling, live}, nil, &retired)
	ops.InvokedAt = time.Now()

	result, stderr := runInputCheckClaim(t, ops)
	if strings.Join(retired, ",") != root.ID {
		t.Fatalf("retired = %v, want %s once (stderr=%q)", retired, root.ID, stderr)
	}
	if result.Action != "work" || result.BeadID != live.ID {
		t.Fatalf("result = %+v, want %s claimed", result, live.ID)
	}
}

// TestDoHookClaimDoesNotHandOutASettledExistingAssignment is the loop the input
// check exists for: a seat's own in-progress step whose workflow input is
// settled is retired, not handed out again.
func TestDoHookClaimDoesNotHandOutASettledExistingAssignment(t *testing.T) {
	store := newInputBatchCountingStore()
	root, held := seedInputBatchWorkflow(t, store, "closed")
	held.Status, held.Assignee = "in_progress", slowStoreClaimOptions.Assignee
	_, live := seedInputBatchWorkflow(t, store, "self")
	var retired []string
	ops := slowStoreClaimOps(t, store, []beads.Bead{held, live}, nil, &retired)
	ops.InvokedAt = time.Now()

	result, stderr := runInputCheckClaim(t, ops)
	if strings.Join(retired, ",") != root.ID {
		t.Fatalf("retired = %v, want %s (stderr=%q)", retired, root.ID, stderr)
	}
	if result.Reason != "claimed" || result.BeadID != live.ID {
		t.Fatalf("result = %+v, want fresh work %s", result, live.ID)
	}
}

// TestHookRetireDoneWorkflowRetiresAVerdictThatLandsAsItsReadsEnd: the
// retirement runs in a write context of its own, inside the write cap, rather
// than half-closing the workflow on the check's expired one.
func TestHookRetireDoneWorkflowRetiresAVerdictThatLandsAsItsReadsEnd(t *testing.T) {
	scaleHookClaimBudgets(t)
	ops := hookClaimOps{
		InputVerdict: func(ctx context.Context, _ string, _ []string, _ beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			<-ctx.Done()
			return workflowInputVerdict{RootID: "root-done", State: workflowInputComplete}, nil
		},
		RetireWorkflow: func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > hookClaimWriteCap {
				t.Errorf("retirement deadline = %v, want inside the %s write cap", deadline, hookClaimWriteCap)
			}
			return ctx.Err()
		},
		InvokedAt: time.Now(),
	}
	var stderr bytes.Buffer
	if !hookRetireDoneWorkflow(retireScanStep("done-a", "root-done"), slowStoreClaimOptions, ops, "/work", &stderr) {
		t.Fatalf("the settled workflow was kept (stderr=%q)", stderr.String())
	}
}

// hangingWorkflowStore is a workflow store whose reads end only with ctx.
type hangingWorkflowStore struct {
	beads.Store
	ctx context.Context
}

func (s hangingWorkflowStore) Get(string) (beads.Bead, error) {
	<-s.ctx.Done()
	return beads.Bead{}, s.ctx.Err()
}

// TestDoHookClaimWriteDoesNotPayForTheWorkflowStopRead is the 2026-12-24
// outage (gc-snsf.212): the workflow-stop read of the candidate used up the
// time of the claim write, bd failed the claim with "timed out after 0s
// (caller deadline)", and the seat drained with its work waiting. The write
// gets its whole cap however long the read took.
func TestDoHookClaimWriteDoesNotPayForTheWorkflowStopRead(t *testing.T) {
	for _, tier := range []string{"routed", "assigned"} {
		t.Run(tier, func(t *testing.T) {
			scaleHookClaimBudgets(t)
			store := newInputBatchCountingStore()
			_, step := seedInputBatchWorkflow(t, store, "self")
			if tier == "assigned" {
				step.Assignee = slowStoreClaimOptions.Assignee
			}
			var retired []string
			ops := slowStoreClaimOps(t, store, []beads.Bead{step}, nil, &retired)
			ops.InvokedAt = time.Now()
			ops.WorkflowStore = func(ctx context.Context, _ string, _ []string, _, _ string) beads.Store {
				return hangingWorkflowStore{Store: store, ctx: ctx}
			}
			var budget time.Duration
			ops.Claim = func(ctx context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
				if ctx.Err() != nil {
					return beads.Bead{}, false, errors.New("timed out after 0s (caller deadline)")
				}
				deadline, _ := ctx.Deadline()
				budget = time.Until(deadline)
				return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
			}

			result, stderr := runInputCheckClaim(t, ops)
			if result.Action != "work" || result.BeadID != step.ID {
				t.Fatalf("result = %+v, want %s claimed (stderr=%q)", result, step.ID, stderr)
			}
			if budget < hookClaimWriteCap-100*time.Millisecond {
				t.Fatalf("claim write budget = %s, want the whole %s cap", budget, hookClaimWriteCap)
			}
		})
	}
}

// TestDoHookClaimReportsWhereItsTimeWent pins timings_ms on a claim and on a
// drain: present, each stage where it was spent, and the parts within total.
func TestDoHookClaimReportsWhereItsTimeWent(t *testing.T) {
	const pause = 30 * time.Millisecond
	for _, action := range []string{"work", "drain"} {
		t.Run(action, func(t *testing.T) {
			store := newInputBatchCountingStore()
			var steps []beads.Bead
			if action == "work" {
				_, step := seedInputBatchWorkflow(t, store, "self")
				steps = append(steps, step)
			}
			var retired []string
			ops := slowStoreClaimOps(t, store, steps, nil, &retired)
			ops.InvokedAt = time.Now()
			runner, claim := ops.Runner, ops.Claim
			ops.Runner = func(query, dir string) (string, error) {
				time.Sleep(pause)
				return runner(query, dir)
			}
			ops.Claim = func(ctx context.Context, dir string, env []string, beadID, assignee string) (beads.Bead, bool, error) {
				time.Sleep(pause)
				return claim(ctx, dir, env, beadID, assignee)
			}

			result, stderr := runInputCheckClaim(t, ops)
			got := result.TimingsMS
			if result.Action != action || got == nil {
				t.Fatalf("result = %+v, want %s with timings_ms (stderr=%q)", result, action, stderr)
			}
			if got.WorkQuery < pause.Milliseconds() || (action == "work" && got.ClaimWrite < pause.Milliseconds()) {
				t.Fatalf("timings = %+v, want the slow stages counted", *got)
			}
			if sum := got.DrainProbe + got.WorkQuery + got.InputCheck + got.ClaimWrite; sum > got.Total {
				t.Fatalf("timings = %+v: the parts add up to %d, over total", *got, sum)
			}
		})
	}
}

// TestDoHookClaimLostRaceIsNotNoWork: a seat whose first candidate went to
// another seat, after a write as slow as its whole cap, claims the next one. It
// used to stop there with no error recorded, answer no_work and acknowledge the
// drain with claimable work waiting (gc-wisp-l1kb3q, 2026-12-24 21:49Z).
func TestDoHookClaimLostRaceIsNotNoWork(t *testing.T) {
	scaleHookClaimBudgets(t)
	store := newInputBatchCountingStore()
	_, lost := seedInputBatchWorkflow(t, store, "self")
	_, next := seedInputBatchWorkflow(t, store, "self")
	var retired []string
	ops := slowStoreClaimOps(t, store, []beads.Bead{lost, next}, nil, &retired)
	ops.InvokedAt = time.Now()
	ops.EmitClaimRejected = func(string, string, string) {}
	ops.Claim = func(ctx context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
		if beadID == lost.ID {
			<-ctx.Done()
			return beads.Bead{ID: beadID, Assignee: "another-seat", Status: "in_progress"}, false, nil
		}
		return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
	}

	result, stderr := runInputCheckClaim(t, ops)
	if result.Action != "work" || result.BeadID != next.ID {
		t.Fatalf("result = %+v, want %s claimed (stderr=%q)", result, next.ID, stderr)
	}
}
