package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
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

// scanAndRetire checks each candidate as the claim tiers do and then retires the
// settled workflows, as one claim does. It returns the candidates left to claim.
func scanAndRetire(candidates []beads.Bead, opts hookClaimOptions, ops hookClaimOps, stderr io.Writer) []beads.Bead {
	var settled []hookSettledWorkflow
	ops.inputStates, ops.settledWorkflows = map[string]workflowInputState{}, &settled
	var kept []beads.Bead
	for _, candidate := range candidates {
		if !hookInputSettled(candidate, opts, ops, "/work", stderr) {
			kept = append(kept, candidate)
		}
	}
	retireSettledHookWorkflows(settled, opts, ops, "/work", stderr)
	return kept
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

// TestHookInputSettledRetiresAVerdictThatLandsAsItsReadsEnd: the retirement
// runs in a write context of its own, inside the write cap, rather than
// half-closing the workflow on the check's expired one.
func TestHookInputSettledRetiresAVerdictThatLandsAsItsReadsEnd(t *testing.T) {
	scaleHookClaimBudgets(t)
	retired := 0
	ops := hookClaimOps{
		InputVerdict: func(ctx context.Context, _ string, _ []string, _ beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			<-ctx.Done()
			return workflowInputVerdict{RootID: "root-done", State: workflowInputComplete}, nil
		},
		RetireWorkflow: func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > hookClaimWriteCap {
				t.Errorf("retirement deadline = %v, want inside the %s write cap", deadline, hookClaimWriteCap)
			}
			retired++
			return ctx.Err()
		},
		InvokedAt: time.Now(),
	}
	var stderr bytes.Buffer
	kept := scanAndRetire([]beads.Bead{retireScanStep("done-a", "root-done")}, slowStoreClaimOptions, ops, &stderr)
	if retired != 1 || len(kept) != 0 || strings.Contains(stderr.String(), "retiring workflow") {
		t.Fatalf("retired = %d, kept = %v, want root-done retired and its step dropped (stderr=%q)", retired, kept, stderr.String())
	}
}

// TestDoHookClaimNeverServesASettledWorkflow: a step whose workflow the input
// check found finished is neither claimed nor adopted, however the retirement
// went (gc-snsf.268).
func TestDoHookClaimNeverServesASettledWorkflow(t *testing.T) {
	retirements := map[string]func(context.Context) error{
		"retirement cut off": func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		"retirement failed":  func(context.Context) error { return errors.New("store is busy") },
	}
	for name, retire := range retirements {
		for _, live := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, live step behind=%t", name, live), func(t *testing.T) {
				scaleHookClaimBudgets(t)
				store := newInputBatchCountingStore()
				_, routed := seedInputBatchWorkflow(t, store, "closed")
				_, held := seedInputBatchWorkflow(t, store, "closed")
				held.Status, held.Assignee = "in_progress", "worker-1"
				steps := []beads.Bead{held, routed}
				want := ""
				if live {
					_, step := seedInputBatchWorkflow(t, store, "open")
					steps = append(steps, step)
					want = step.ID
				}
				var retired []string
				ops := slowStoreClaimOps(t, store, steps, nil, &retired)
				ops.RetireWorkflow = func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
					return retire(ctx)
				}
				ops.InvokedAt = time.Now()

				result, stderr := runInputCheckClaim(t, ops)
				if result.BeadID != want || (result.Action == "work") != live {
					t.Fatalf("result = %+v, want bead %q and no settled step (stderr=%q)", result, want, stderr)
				}
			})
		}
	}
}

// TestRetireSettledHookWorkflowsShareOneBudget: all the retirements of a claim
// share one write cap; one that finds it spent is left for a later claim.
func TestRetireSettledHookWorkflowsShareOneBudget(t *testing.T) {
	scaleHookClaimBudgets(t)
	ops := hookClaimOps{
		RetireWorkflow: func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	due := []hookSettledWorkflow{
		{candidateID: "a", verdict: workflowInputVerdict{RootID: "root-a", State: workflowInputComplete}},
		{candidateID: "b", verdict: workflowInputVerdict{RootID: "root-b", State: workflowInputComplete}},
	}

	var stderr bytes.Buffer
	retireSettledHookWorkflows(due, hookClaimOptions{}, ops, "/work", &stderr)
	want := fmt.Sprintf("workflow root-b is ready to retire; left for a later claim, the %s retirement budget is spent", hookClaimWriteCap)
	if !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr = %q, want %q", stderr.String(), want)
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
				<-time.After(pause) // injected store latency, not a wait for a condition
				return runner(query, dir)
			}
			ops.Claim = func(ctx context.Context, dir string, env []string, beadID, assignee string) (beads.Bead, bool, error) {
				<-time.After(pause) // injected store latency, not a wait for a condition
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

// TestDoHookClaimClaimsWhenItsChecksRunOutOfReadTime is review finding F1 of PR
// 74: with most of the read budget spent and both checks of the candidate
// hanging, the checks end early enough for the claim to start. They used to run
// up to the read deadline, past which the claim they were made for was refused.
func TestDoHookClaimClaimsWhenItsChecksRunOutOfReadTime(t *testing.T) {
	for _, tier := range []string{"routed", "assigned"} {
		t.Run(tier, func(t *testing.T) {
			scaleHookClaimBudgets(t)
			store := newInputBatchCountingStore()
			_, step := seedInputBatchWorkflow(t, store, "self")
			if tier == "assigned" {
				step.Assignee = slowStoreClaimOptions.Assignee
			}
			var retired []string
			ops := slowStoreClaimOps(t, store, []beads.Bead{step}, map[string]bool{"*": true}, &retired)
			ops.WorkflowStore = func(ctx context.Context, _ string, _ []string, _, _ string) beads.Store {
				return hangingWorkflowStore{Store: store, ctx: ctx}
			}
			var budget time.Duration
			ops.Claim = func(ctx context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
				deadline, _ := ctx.Deadline()
				budget = time.Until(deadline)
				return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
			}
			ops.InvokedAt = time.Now().Add(-hookClaimReadBudget * 6 / 10)

			result, stderr := runInputCheckClaim(t, ops)
			if result.Action != "work" || result.BeadID != step.ID {
				t.Fatalf("result = %+v, want %s claimed unchecked (stderr=%q)", result, step.ID, stderr)
			}
			if !strings.Contains(stderr, "checking input convoy for") || !strings.Contains(stderr, "workflow stop check unavailable") {
				t.Fatalf("stderr = %q, want both checks reported as cut off", stderr)
			}
			if budget < hookClaimWriteCap-100*time.Millisecond {
				t.Fatalf("claim write budget = %s, want the whole %s cap", budget, hookClaimWriteCap)
			}
			if answered := time.Since(ops.InvokedAt); answered >= hookClaimAnswerBudget() {
				t.Fatalf("answered after %s, want under %s", answered, hookClaimAnswerBudget())
			}
		})
	}
}

// TestDoHookClaimHeldStepAtTheReadDeadline is review finding F2 of PR 74. A
// held step whose check ends past the read deadline is not served on what little
// time is left: the answer is deadline. One whose check hangs until it is cut
// off is served only after an ownership readback that had time to run, so a
// stale row of a step another seat now owns is refused.
func TestDoHookClaimHeldStepAtTheReadDeadline(t *testing.T) {
	setup := func(t *testing.T) (hookClaimOps, *time.Duration) {
		scaleHookClaimBudgets(t)
		store := newInputBatchCountingStore()
		_, held := seedInputBatchWorkflow(t, store, "self")
		held.Status, held.Assignee = "in_progress", slowStoreClaimOptions.Assignee
		var retired []string
		ops := slowStoreClaimOps(t, store, []beads.Bead{held}, map[string]bool{"*": true}, &retired)
		var readTime time.Duration
		ops.ReadWorkMeta = func(ctx context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, error) {
			deadline, _ := ctx.Deadline()
			readTime = time.Until(deadline)
			return beads.Bead{ID: beadID, Status: "in_progress", Assignee: "another-seat"}, ctx.Err()
		}
		ops.InvokedAt = time.Now().Add(-hookClaimReadBudget * 6 / 10)
		return ops, &readTime
	}

	t.Run("check crosses it", func(t *testing.T) {
		ops, readTime := setup(t)
		readDeadline := ops.InvokedAt.Add(hookClaimReadBudget)
		ops.InputVerdict = func(context.Context, string, []string, beads.Bead, []string, workflowInputAbsenceProver) (workflowInputVerdict, error) {
			<-time.After(time.Until(readDeadline)) // a killed read that is slow to return
			return workflowInputVerdict{}, errors.New("store is busy")
		}
		result, stderr := runInputCheckClaim(t, ops)
		if result.Action != "drain" || result.Reason != hookClaimReasonDeadline || *readTime != 0 {
			t.Fatalf("result = %+v, readback time %s, want deadline and no readback (stderr=%q)", result, *readTime, stderr)
		}
	})
	t.Run("check hangs", func(t *testing.T) {
		ops, readTime := setup(t)
		result, stderr := runInputCheckClaim(t, ops)
		if result.Action == "work" || !strings.Contains(stderr, "refusing to re-serve") {
			t.Fatalf("result = %+v, want the step of another seat refused (stderr=%q)", result, stderr)
		}
		if *readTime < hookClaimWriteCap-100*time.Millisecond {
			t.Fatalf("ownership readback time = %s, want the whole %s cap", *readTime, hookClaimWriteCap)
		}
	})
}

// lateWorkflowStore answers its reads only as ctx ends, and closes as bd does:
// the metadata first, then the status, with ctx able to end between the two.
type lateWorkflowStore struct {
	*beads.MemStore
	ctx context.Context
}

func (s lateWorkflowStore) Get(id string) (beads.Bead, error) {
	<-s.ctx.Done()
	return s.MemStore.Get(id)
}

func (s lateWorkflowStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	for _, id := range ids {
		if err := s.Update(id, beads.UpdateOpts{Metadata: metadata}); err != nil {
			return 0, err
		}
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.MemStore.CloseAll(ids, metadata)
}

// TestDoHookClaimClosesAStoppedStepWhole is review finding F3 of PR 74: the
// stopped root is read just as the check's read time ends, and the step is
// still closed whole, not left open with an outcome on it.
func TestDoHookClaimClosesAStoppedStepWhole(t *testing.T) {
	scaleHookClaimBudgets(t)
	store := newInputBatchCountingStore()
	root, step := seedInputBatchWorkflow(t, store, "self")
	if err := store.Close(root.ID); err != nil {
		t.Fatalf("close root: %v", err)
	}
	var retired []string
	ops := slowStoreClaimOps(t, store, []beads.Bead{step}, nil, &retired)
	ops.InputVerdict = func(context.Context, string, []string, beads.Bead, []string, workflowInputAbsenceProver) (workflowInputVerdict, error) {
		return workflowInputVerdict{}, nil
	}
	ops.WorkflowStore = func(ctx context.Context, _ string, _ []string, _, _ string) beads.Store {
		return lateWorkflowStore{MemStore: store.MemStore, ctx: ctx}
	}
	ops.InvokedAt = time.Now().Add(-hookClaimReadBudget * 6 / 10)

	result, stderr := runInputCheckClaim(t, ops)
	if result.Action != "drain" || result.Reason != hookClaimReasonNoWork {
		t.Fatalf("result = %+v, want no work once the step is closed (stderr=%q)", result, stderr)
	}
	got, err := store.MemStore.Get(step.ID)
	if err != nil {
		t.Fatalf("get step: %v", err)
	}
	if got.Status != "closed" || got.Metadata[beadmeta.OutcomeMetadataKey] != beadmeta.OutcomeSkipped {
		t.Fatalf("step = %s with outcome %q, want closed as skipped (stderr=%q)", got.Status, got.Metadata[beadmeta.OutcomeMetadataKey], stderr)
	}
}

// TestDoHookClaimTimesEveryAnswerAfterTheDrainProbe is review finding F4 of PR
// 74: the answers that do not come from a claim or an idle store carry
// timings_ms too.
func TestDoHookClaimTimesEveryAnswerAfterTheDrainProbe(t *testing.T) {
	recordAs := func(res hookStartedResult) hookRecordWorkStartedFunc {
		return func(string, hookStartedFence, hookStartedKey, string) (hookStartedResult, error) { return res, nil }
	}
	pending := func(ops *hookClaimOps) {
		ops.DrainPending = func(string) (bool, error) { return true, nil }
	}
	for _, tc := range []struct {
		name, output string
		record       hookStartedResult
		change       func(*hookClaimOps)
		reason       string
	}{
		{"drain pending", startedRoutedWork, hookStartedRecorded, pending, hookClaimReasonDrainPending},
		{"closed session", startedRoutedWork, hookStartedClosed, nil, hookClaimReasonStaleSession},
		{"stale session", startedRoutedWork, hookStartedStale, nil, hookClaimReasonStaleSession},
		{"claim being released", startedRoutedWork, hookStartedReleasing, nil, hookClaimReasonNoWork},
		{"ack not provable", "[]", hookStartedRecorded, func(ops *hookClaimOps) {
			ops.ReadWorkStarted = func(string) (string, error) { return "", errors.New("store busy") }
		}, hookClaimReasonNoWork},
		{"started claim held", "[]", hookStartedRecorded, func(ops *hookClaimOps) {
			ops.ReadWorkStarted = func(string) (string, error) {
				return session.EncodeWorkStarted(session.WorkStarted{}.With(session.WorkStartedEntry{Bead: "g-1"})), nil
			}
		}, hookClaimWorkReasonStartedClaimHeld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := (&startedLog{}).ops(tc.output, nil, recordAs(tc.record))
			if tc.change != nil {
				tc.change(&ops)
			}
			var stdout, stderr bytes.Buffer
			doHookClaim("query", "/rig", startedOpts(startedEnv(startedToken, "7")), ops, &stdout, &stderr)
			result := hookClaimResultOf(t, &stdout, &stderr)
			if result.Reason != tc.reason || result.TimingsMS == nil {
				t.Fatalf("result = %+v, want %s with timings_ms (stderr=%q)", result, tc.reason, stderr.String())
			}
		})
	}
}
