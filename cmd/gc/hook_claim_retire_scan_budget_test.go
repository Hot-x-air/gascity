package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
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
	kept := retireDoneWorkflowCandidates(candidates, opts, ops, "/work", &stderr)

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

// TestRetireDoneWorkflowCandidatesStopsWhenScanBudgetSpent: a verdict that
// lands as the scan budget runs out is left for a later claim rather than
// starting a retirement on a spent budget. Retirements share the total scan
// budget with the reads that settled them (gc-snsf.268).
func TestRetireDoneWorkflowCandidatesStopsWhenScanBudgetSpent(t *testing.T) {
	const budget = 50 * time.Millisecond
	prev := hookRetireScanBudget
	hookRetireScanBudget = budget
	t.Cleanup(func() { hookRetireScanBudget = prev })

	retirements := 0
	ops := hookClaimOps{
		InputVerdict: func(ctx context.Context, _ string, _ []string, _ beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			<-ctx.Done() // the verdict arrives just as the scan budget ends
			return workflowInputVerdict{RootID: "root-done", State: workflowInputComplete}, nil
		},
		RetireWorkflow: func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
			retirements++
			return ctx.Err()
		},
	}
	opts := hookClaimOptions{Assignee: "worker-1", RouteTargets: []string{"worker"}}

	var stderr bytes.Buffer
	kept := retireDoneWorkflowCandidates([]beads.Bead{retireScanStep("done-a", "root-done")}, opts, ops, "/work", &stderr)
	if retirements != 0 {
		t.Fatalf("retirements = %d, want none started once the scan budget is spent", retirements)
	}
	if len(kept) != 1 || kept[0].ID != "done-a" {
		t.Fatalf("kept = %v, want done-a left for a later claim (stderr=%q)", kept, stderr.String())
	}
}

// TestRetireDoneWorkflowCandidatesLeavesAVerdictThatLandsAsTheScanEnds is the
// production shape of the test above: the invocation has an InvokedAt, so the
// scan's reads end before the read deadline, and a retirement that lands as
// they end does not start a fresh write budget past the spent scan budget.
func TestRetireDoneWorkflowCandidatesLeavesAVerdictThatLandsAsTheScanEnds(t *testing.T) {
	scaleHookClaimBudgets(t)
	retirements := 0
	ops := hookClaimOps{
		InputVerdict: func(ctx context.Context, _ string, _ []string, _ beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			<-ctx.Done() // the verdict arrives just as the scan's reads end
			return workflowInputVerdict{RootID: "root-done", State: workflowInputComplete}, nil
		},
		RetireWorkflow: func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
			retirements++
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > hookClaimWriteCap {
				t.Errorf("retirement deadline = %v, want inside the %s write cap", deadline, hookClaimWriteCap)
			}
			return ctx.Err()
		},
		InvokedAt: time.Now(),
	}
	opts := hookClaimOptions{Assignee: "worker-1", RouteTargets: []string{"worker"}}

	var stderr bytes.Buffer
	kept := retireDoneWorkflowCandidates([]beads.Bead{retireScanStep("done-a", "root-done")}, opts, ops, "/work", &stderr)
	if retirements != 0 {
		t.Fatalf("retirements = %d, want none started once the scan budget is spent", retirements)
	}
	if len(kept) != 1 || kept[0].ID != "done-a" {
		t.Fatalf("kept = %v, want done-a left for a later claim (stderr=%q)", kept, stderr.String())
	}
}
