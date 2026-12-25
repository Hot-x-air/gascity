package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// scanAndRetire runs the done-workflow scan and then its retirements, as one
// claim does, and returns the candidates left to claim.
func scanAndRetire(candidates []beads.Bead, opts hookClaimOptions, ops hookClaimOps, stderr io.Writer) []beads.Bead {
	kept, retire := retireDoneWorkflowCandidates(candidates, opts, ops, "/work", stderr)
	retire()
	return kept
}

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

// TestDoHookClaimBoundsInputConvoyScanAcrossCandidates is the gc-snsf.95
// specimen: a dozen stale workflow roots on the ready list and a store whose
// input-convoy reads hang until their deadline. Each candidate used to get its
// own fresh mutation budget, so the scan alone ran candidates × 10 s, past the
// agent's 110 s shell timeout, and the seat drained without claiming. The scan
// now shares one budget, keeps the candidates it could not check, and the
// claim of the first candidate still lands.
func TestDoHookClaimBoundsInputConvoyScanAcrossCandidates(t *testing.T) {
	const budget = 100 * time.Millisecond
	prev := hookRetireScanBudget
	hookRetireScanBudget = budget
	t.Cleanup(func() { hookRetireScanBudget = prev })

	candidates := make([]beads.Bead, 0, 12)
	for i := range 12 {
		candidates = append(candidates, retireScanStep(fmt.Sprintf("step-%d", i), fmt.Sprintf("root-%d", i)))
	}
	output, err := json.Marshal(candidates)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var verdicts atomic.Int32
	claimedID := ""
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) { return string(output), nil },
		Claim: func(_ context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
			if claimedID == "" {
				claimedID = beadID
			}
			return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
		},
		// A loaded store: the read only ends when its context does.
		InputVerdict: func(ctx context.Context, _ string, _ []string, candidate beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			verdicts.Add(1)
			<-ctx.Done()
			return workflowInputVerdict{RootID: candidate.Metadata[beadmeta.RootBeadIDMetadataKey]}, ctx.Err()
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			t.Fatalf("unexpected retirement of %s", verdict.RootID)
			return nil
		},
		ListContinuation: func(_ context.Context, _ string, _ []string, _, _ string) ([]beads.Bead, error) {
			return nil, nil
		},
		AssignContinuation: func(_ context.Context, _ string, _ []string, _, _ string) error { return nil },
		ResolveWorkBranch:  func(hookClaimWorkTree) string { return "" },
		StampWorkMeta: func(_ context.Context, _ string, _ []string, _, _ string, _ map[string]string) error {
			return nil
		},
		PublishRunMap: func(_, _ string, _ ...string) error { return nil },
	}

	var stdout, stderr bytes.Buffer
	start := time.Now()
	code := doHookClaim("query", "/rig", hookClaimOptions{
		Assignee:     "worker-1",
		RouteTargets: []string{"worker"},
		JSON:         true,
	}, ops, &stdout, &stderr)
	elapsed := time.Since(start)

	if code != 0 {
		t.Fatalf("doHookClaim = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if claimedID != "step-0" {
		t.Fatalf("claimed = %q, want step-0 (stderr=%q)", claimedID, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"action":"work"`) {
		t.Fatalf("stdout = %q, want a work result", stdout.String())
	}
	// One hanging read spends the shared budget; the scan does not start a
	// second read on a spent budget.
	if got := verdicts.Load(); got != 1 {
		t.Fatalf("input verdict reads = %d, want 1 (the shared budget is spent by the first hanging read)", got)
	}
	if elapsed > 20*budget {
		t.Fatalf("doHookClaim took %s, want it bounded by the %s scan budget, not candidates × budget", elapsed, budget)
	}
	if !strings.Contains(stderr.String(), "11 left unchecked") {
		t.Fatalf("stderr = %q, want the unchecked count reported once", stderr.String())
	}
}

// TestRetireDoneWorkflowCandidatesChecksEachRootOnce pins the per-root cache:
// steps that share a workflow root share its verdict, so a settled root is
// retired once and every step under it is dropped, and a pending root is read
// once and every step under it kept.
func TestRetireDoneWorkflowCandidatesChecksEachRootOnce(t *testing.T) {
	candidates := []beads.Bead{
		retireScanStep("done-a", "root-done"),
		retireScanStep("live-a", "root-live"),
		retireScanStep("done-b", "root-done"),
		retireScanStep("live-b", "root-live"),
	}
	reads := map[string]int{}
	retired := map[string]int{}
	ops := hookClaimOps{
		InputVerdict: func(_ context.Context, _ string, _ []string, candidate beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			root := candidate.Metadata[beadmeta.RootBeadIDMetadataKey]
			reads[root]++
			if root == "root-done" {
				return workflowInputVerdict{RootID: root, State: workflowInputComplete}, nil
			}
			return workflowInputVerdict{RootID: root, State: workflowInputPending}, nil
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			retired[verdict.RootID]++
			return nil
		},
	}
	opts := hookClaimOptions{Assignee: "worker-1", RouteTargets: []string{"worker"}}

	var stderr bytes.Buffer
	kept := scanAndRetire(candidates, opts, ops, &stderr)

	ids := make([]string, 0, len(kept))
	for _, b := range kept {
		ids = append(ids, b.ID)
	}
	if got := strings.Join(ids, ","); got != "live-a,live-b" {
		t.Fatalf("kept = %s, want live-a,live-b (stderr=%q)", got, stderr.String())
	}
	if reads["root-done"] != 1 || reads["root-live"] != 1 {
		t.Fatalf("verdict reads = %v, want one per root", reads)
	}
	if retired["root-done"] != 1 || len(retired) != 1 {
		t.Fatalf("retirements = %v, want root-done once", retired)
	}
}

// TestRetireDoneWorkflowCandidatesRetiresAVerdictThatLandsAsTheScanEnds: a
// check that uses up the whole scan budget still gets its workflow retired,
// because the retirements run on a budget of their own. Without it a slow store
// cuts the same first retirement off on every claim.
func TestRetireDoneWorkflowCandidatesRetiresAVerdictThatLandsAsTheScanEnds(t *testing.T) {
	for _, invoked := range []bool{false, true} {
		t.Run(fmt.Sprintf("invocation window=%t", invoked), func(t *testing.T) {
			scaleHookClaimBudgets(t)
			retired := 0
			ops := hookClaimOps{
				InputVerdict: func(ctx context.Context, _ string, _ []string, _ beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
					<-ctx.Done() // the verdict arrives just as the scan's reads end
					return workflowInputVerdict{RootID: "root-done", State: workflowInputComplete}, nil
				},
				RetireWorkflow: func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > hookClaimWriteCap {
						t.Errorf("retirement deadline = %v, want inside the %s write cap", deadline, hookClaimWriteCap)
					}
					select {
					case <-time.After(hookClaimWriteCap / 5): // a retirement is a few reads
						retired++
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			}
			if invoked {
				ops.InvokedAt = time.Now()
			}
			opts := hookClaimOptions{Assignee: "worker-1", RouteTargets: []string{"worker"}}

			var stderr bytes.Buffer
			kept := scanAndRetire([]beads.Bead{retireScanStep("done-a", "root-done")}, opts, ops, &stderr)
			if retired != 1 || len(kept) != 0 {
				t.Fatalf("retired = %d, kept = %v, want root-done retired and its step dropped (stderr=%q)", retired, kept, stderr.String())
			}
		})
	}
}

// TestDoHookClaimNeverServesASettledWorkflow: a workflow the scan found
// finished is neither claimed nor adopted, however its retirement went.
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

				var stdout, stderr bytes.Buffer
				doHookClaim("query", "/rig", slowStoreClaimOptions, ops, &stdout, &stderr)
				result := hookClaimResultOf(t, &stdout, &stderr)
				if result.BeadID != want || (result.Action == "work") != live {
					t.Fatalf("result = %+v, want bead %q and no settled step (stderr=%q)", result, want, stderr.String())
				}
			})
		}
	}
}

// TestRetireSettledHookWorkflowsReportsTheBudgetTheyGot: the retirements are
// capped at the write cap, and the message names that budget, not the
// configured one.
func TestRetireSettledHookWorkflowsReportsTheBudgetTheyGot(t *testing.T) {
	scaleHookClaimBudgets(t)
	hookRetireScanBudget = 10 * hookClaimWriteCap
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
