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
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/convoy"
)

// inputBatchCountingStore is a MemStore that counts its reads and answers
// them the way BdStore does. The one-id DepList is bd's join over the
// depended-on beads' rows, so an edge to a bead this store does not hold
// (dangling, or in another store) is dropped. The three batch reads the
// claim-time input check uses are one round trip each, whatever the number of
// ids: an exact batch Get, a batched DOWN dep list that returns bd's raw
// records (dangling edges kept, an anchor with no edges absent from the map,
// a missing anchor skipped), and a batched children list.
type inputBatchCountingStore struct {
	*beads.MemStore
	gets, lists, seatLists, depLists       atomic.Int32
	exactBatches, depBatches, childBatches atomic.Int32
}

func newInputBatchCountingStore() *inputBatchCountingStore {
	return &inputBatchCountingStore{MemStore: beads.NewMemStore()}
}

func (s *inputBatchCountingStore) Get(id string) (beads.Bead, error) {
	s.gets.Add(1)
	return s.MemStore.Get(id)
}

func (s *inputBatchCountingStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.Metadata[beadmeta.RootBeadIDMetadataKey] != "" {
		s.seatLists.Add(1)
	} else {
		s.lists.Add(1)
	}
	return s.MemStore.List(query)
}

func (s *inputBatchCountingStore) DepList(id, direction string) ([]beads.Dep, error) {
	s.depLists.Add(1)
	deps, err := s.MemStore.DepList(id, direction)
	if err != nil {
		return nil, err
	}
	joined := deps[:0:0]
	for _, dep := range deps {
		other := dep.DependsOnID
		if direction == "up" {
			other = dep.IssueID
		}
		if _, err := s.MemStore.Get(other); err == nil {
			joined = append(joined, dep)
		}
	}
	return joined, nil
}

func (s *inputBatchCountingStore) GetExactBatch(ids []string) (map[string]beads.Bead, []string, error) {
	s.exactBatches.Add(1)
	found := map[string]beads.Bead{}
	var unresolved []string
	for _, id := range ids {
		if b, err := s.MemStore.Get(id); err == nil {
			found[id] = b
		} else {
			unresolved = append(unresolved, id)
		}
	}
	return found, unresolved, nil
}

func (s *inputBatchCountingStore) DepListBatch(ids []string) (map[string][]beads.Dep, error) {
	s.depBatches.Add(1)
	out := map[string][]beads.Dep{}
	for _, id := range ids {
		if _, err := s.MemStore.Get(id); err != nil {
			continue
		}
		deps, err := s.MemStore.DepList(id, "down")
		if err != nil {
			return nil, err
		}
		if len(deps) > 0 {
			out[id] = deps
		}
	}
	return out, nil
}

func (s *inputBatchCountingStore) ChildrenOfAny(parentIDs []string, _ ...beads.QueryOpt) ([]beads.Bead, error) {
	s.childBatches.Add(1)
	var out []beads.Bead
	for _, id := range parentIDs {
		kids, err := s.Children(id, beads.IncludeClosed)
		if err != nil {
			return nil, err
		}
		out = append(out, kids...)
	}
	return out, nil
}

func (s *inputBatchCountingStore) resetCounts() {
	for _, c := range []*atomic.Int32{&s.gets, &s.lists, &s.seatLists, &s.depLists, &s.exactBatches, &s.depBatches, &s.childBatches} {
		c.Store(0)
	}
}

// perCandidateReads is the count of one-id reads (Get, legacy-children List,
// DepList), the reads the batch exists to replace.
func (s *inputBatchCountingStore) perCandidateReads() int32 {
	return s.gets.Load() + s.lists.Load() + s.depLists.Load()
}

// inputBatchMeta builds a metadata map from key, value pairs.
func inputBatchMeta(kv ...string) map[string]string {
	m := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// seedInputBatchWorkflow adds to store a live graph.v2 workflow root whose
// input convoy tracks work set up by shape, and returns the root and a routed
// step under it. shape is "closed" (input terminal), "self" (input assigned to
// worker-1), "handed_off" (input assigned to another lane), "legacy" (input a
// legacy parent-child convoy member, terminal), "dangling" (one terminal
// member and an edge to a deleted bead), "foreign" (one terminal member and an
// edge to a bead in another store), "all_dangling" (every tracked member
// deleted), "no_edges" (a convoy tracking nothing) or "no_root" (the step
// names a root that does not exist, and no root is returned).
func seedInputBatchWorkflow(t *testing.T, store beads.Store, shape string) (beads.Bead, beads.Bead) {
	t.Helper()
	mustCreate := func(b beads.Bead) beads.Bead {
		created, err := store.Create(b)
		if err != nil {
			t.Fatalf("create %q: %v", b.Title, err)
		}
		return created
	}
	if shape == "no_root" {
		step := mustCreate(beads.Bead{Title: "orphan step", Metadata: inputBatchMeta(
			beadmeta.RootBeadIDMetadataKey, "missing-root",
			beadmeta.RoutedToMetadataKey, "rig/worker")})
		return beads.Bead{}, step
	}
	conv := mustCreate(beads.Bead{Title: "input convoy", Type: "convoy"})
	track := func(id string) {
		if err := convoy.TrackItemIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, conv.ID, id); err != nil {
			t.Fatalf("track %s: %v", id, err)
		}
	}
	switch shape {
	case "no_edges":
	case "all_dangling":
		gone := mustCreate(beads.Bead{Title: "purged work"})
		track(gone.ID)
		if err := store.Delete(gone.ID); err != nil {
			t.Fatalf("delete: %v", err)
		}
	default:
		work := beads.Bead{Title: "the work"}
		if shape == "legacy" {
			work.ParentID = conv.ID
		}
		work = mustCreate(work)
		switch shape {
		case "closed", "legacy", "dangling", "foreign":
			if err := store.Close(work.ID); err != nil {
				t.Fatalf("close work: %v", err)
			}
		case "self":
			if err := store.Update(work.ID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")}); err != nil {
				t.Fatalf("assign work: %v", err)
			}
		case "handed_off":
			if err := store.Update(work.ID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("gastown.refinery")}); err != nil {
				t.Fatalf("hand off work: %v", err)
			}
		}
		if shape != "legacy" {
			track(work.ID)
		}
		switch shape {
		case "dangling":
			gone := mustCreate(beads.Bead{Title: "deleted work"})
			track(gone.ID)
			if err := store.Delete(gone.ID); err != nil {
				t.Fatalf("delete: %v", err)
			}
		case "foreign":
			if err := store.DepAdd(conv.ID, "rig2-elsewhere", convoy.TrackingDepType); err != nil {
				t.Fatalf("foreign edge: %v", err)
			}
		}
	}
	root := mustCreate(beads.Bead{Title: "mol", Metadata: inputBatchMeta(
		beadmeta.KindMetadataKey, beadmeta.KindWorkflow,
		beadmeta.FormulaContractMetadataKey, beadmeta.FormulaContractGraphV2,
		beadmeta.InputConvoyIDMetadataKey, conv.ID,
		beadmeta.RoutedToMetadataKey, "rig/worker")})
	step := mustCreate(beads.Bead{Title: "do work", Metadata: inputBatchMeta(
		beadmeta.RootBeadIDMetadataKey, root.ID,
		beadmeta.RoutedToMetadataKey, "rig/worker")})
	return root, step
}

// TestWorkflowInputVerdictsBatchChecksTwentyCandidatesInOneBatchPerStage is
// the gc-snsf.238 cost pin, over every input shape the scan meets. Twenty
// candidates, each under its own workflow root and input convoy, cost three
// exact batch Gets (roots, convoys, the beads their edges name), one batched
// dep list, one batched children list, and one step-seat list per workflow
// whose input is handed off, read in parallel. A legacy or edge-less convoy
// costs no read of its own; a missing root costs the one Get that tells it is
// absent.
func TestWorkflowInputVerdictsBatchChecksTwentyCandidatesInOneBatchPerStage(t *testing.T) {
	shapes := []string{"closed", "self", "handed_off", "legacy", "no_edges"}
	store := newInputBatchCountingStore()
	var steps []beads.Bead
	wantState := map[string]workflowInputState{}
	for i := range 20 {
		shape := shapes[i%len(shapes)]
		_, step := seedInputBatchWorkflow(t, store, shape)
		steps = append(steps, step)
		switch shape {
		case "closed", "handed_off", "legacy":
			wantState[step.ID] = workflowInputComplete
		default:
			wantState[step.ID] = workflowInputPending
		}
	}
	_, orphan := seedInputBatchWorkflow(t, store, "no_root")
	steps = append(steps, orphan)
	store.resetCounts()

	var warn bytes.Buffer
	checks := workflowInputVerdictsBatch(context.Background(), store, steps, []string{"worker-1"}, nil, nil, &warn)

	if got := store.gets.Load(); got != 1 {
		t.Errorf("per-candidate Gets = %d, want 1 (the absent root alone)", got)
	}
	if got := store.lists.Load() + store.depLists.Load(); got != 0 {
		t.Errorf("per-candidate List/DepList = %d/%d, want 0: legacy and edge-less convoys are answered by the batch", store.lists.Load(), store.depLists.Load())
	}
	if got := store.seatLists.Load(); got != 4 {
		t.Errorf("step-seat lists = %d, want 4 (one per handed-off workflow)", got)
	}
	if got := store.exactBatches.Load(); got != 3 {
		t.Errorf("exact batch Gets = %d, want 3 (roots, convoys, edge targets)", got)
	}
	if got := store.depBatches.Load(); got != 1 {
		t.Errorf("batched dep lists = %d, want 1", got)
	}
	if got := store.childBatches.Load(); got != 1 {
		t.Errorf("batched children lists = %d, want 1", got)
	}
	if warn.Len() != 0 {
		t.Errorf("warnings = %q, want none", warn.String())
	}
	for i, check := range checks {
		if steps[i].ID == orphan.ID {
			if !check.Checked || check.Err == nil {
				t.Fatalf("orphan check = %+v, want the absent root reported", check)
			}
			continue
		}
		if !check.Checked || check.Err != nil {
			t.Fatalf("check %d = %+v, want checked without error", i, check)
		}
		if check.Verdict.State != wantState[steps[i].ID] {
			t.Errorf("check %d state = %v, want %v", i, check.Verdict.State, wantState[steps[i].ID])
		}
	}
}

// TestWorkflowInputVerdictsBatchAgreesWithPerCandidateCheck pins that the
// batch changes what a check costs, never what it answers: for every input
// shape, the batch's verdict is the one workflowInputDone gives for the
// candidate alone over the same bd-shaped store. That covers the shapes whose
// edges the batch and the one-id read see differently (dangling, foreign and
// all-dangling tracks edges), with an absence prover that would purge a
// workflow, so the batch cannot reach a purge the one-id read does not.
func TestWorkflowInputVerdictsBatchAgreesWithPerCandidateCheck(t *testing.T) {
	store := newInputBatchCountingStore()
	var candidates []beads.Bead
	for _, shape := range []string{"closed", "self", "handed_off", "legacy", "dangling", "foreign", "all_dangling", "no_edges", "no_root"} {
		root, step := seedInputBatchWorkflow(t, store, shape)
		candidates = append(candidates, step)
		if root.ID != "" {
			candidates = append(candidates, root)
		}
	}
	identity := []string{"worker-1"}
	prove := func(context.Context, []string) (bool, error) { return true, nil }

	checks := workflowInputVerdictsBatch(context.Background(), store, candidates, identity, prove, nil, nil)

	states := map[workflowInputState]int{}
	for i, candidate := range candidates {
		want, wantErr := workflowInputDone(context.Background(), beadstest.Work(store), candidate, identity, prove)
		got := checks[i]
		if !got.Checked {
			t.Fatalf("%s: unchecked", candidate.ID)
		}
		if (got.Err == nil) != (wantErr == nil) || fmt.Sprint(got.Verdict) != fmt.Sprint(want) {
			t.Errorf("%s: batch = %+v / %v, per-candidate = %+v / %v", candidate.ID, got.Verdict, got.Err, want, wantErr)
		}
		if got.Verdict.State == workflowInputPurged {
			t.Errorf("%s: batch verdict purged; no shape here is purged by the one-id read", candidate.ID)
		}
		states[got.Verdict.State]++
	}
	// The fixture must exercise both answers, or agreement proves little.
	if states[workflowInputComplete] == 0 || states[workflowInputPending] == 0 {
		t.Fatalf("verdict states = %v, want both complete and pending among the shapes", states)
	}
}

// TestWorkflowInputVerdictsBatchKeepsEdgeBatchPastAMissingConvoy pins that one
// input convoy the store no longer holds does not send every other convoy to
// its own reads: only held convoys are named to the edge batch.
func TestWorkflowInputVerdictsBatchKeepsEdgeBatchPastAMissingConvoy(t *testing.T) {
	store := newInputBatchCountingStore()
	var steps []beads.Bead
	for range 5 {
		_, step := seedInputBatchWorkflow(t, store, "closed")
		steps = append(steps, step)
	}
	root, step := seedInputBatchWorkflow(t, store, "closed")
	if err := store.Delete(root.Metadata[beadmeta.InputConvoyIDMetadataKey]); err != nil {
		t.Fatalf("delete convoy: %v", err)
	}
	steps = append(steps, step)
	var named [][]string
	reads := &depBatchRecorder{inputBatchCountingStore: store, named: &named}
	store.resetCounts()

	checks := workflowInputVerdictsBatch(context.Background(), reads, steps, nil, nil, nil, nil)

	if len(named) != 1 || len(named[0]) != 5 {
		t.Fatalf("edge batch named %v, want one batch of the 5 held convoys", named)
	}
	if got := store.depLists.Load(); got != 1 {
		t.Errorf("per-candidate DepLists = %d, want 1 (the missing convoy's own read)", got)
	}
	for i, check := range checks[:5] {
		if check.Verdict.State != workflowInputComplete {
			t.Errorf("check %d = %+v, want complete", i, check)
		}
	}
}

// depBatchRecorder records the anchors each DepListBatch names.
type depBatchRecorder struct {
	*inputBatchCountingStore
	named *[][]string
}

func (r *depBatchRecorder) DepListBatch(ids []string) (map[string][]beads.Dep, error) {
	*r.named = append(*r.named, append([]string(nil), ids...))
	return r.inputBatchCountingStore.DepListBatch(ids)
}

// failingDepBatchStore fails every DepListBatch, as a backend without the read
// does.
type failingDepBatchStore struct{ *inputBatchCountingStore }

func (failingDepBatchStore) DepListBatch([]string) (map[string][]beads.Dep, error) {
	return nil, beads.ErrDepListBatchUnsupported
}

// TestWorkflowInputVerdictsBatchReportsAFailedStageOnce pins that a batch read
// the store cannot answer is said once on stderr, and the checks still answer
// through the per-candidate reads.
func TestWorkflowInputVerdictsBatchReportsAFailedStageOnce(t *testing.T) {
	store := newInputBatchCountingStore()
	var steps []beads.Bead
	for range 3 {
		_, step := seedInputBatchWorkflow(t, store, "closed")
		steps = append(steps, step)
	}
	var warn bytes.Buffer

	checks := workflowInputVerdictsBatch(context.Background(), failingDepBatchStore{store}, steps, nil, nil, nil, &warn)

	if got := strings.Count(warn.String(), "input convoy edges"); got != 1 {
		t.Fatalf("warnings = %q, want the failed edge batch reported once", warn.String())
	}
	for i, check := range checks {
		if check.Verdict.State != workflowInputComplete {
			t.Errorf("check %d = %+v, want complete through the per-candidate reads", i, check)
		}
	}
}

// TestWorkflowInputVerdictsBatchLeavesCandidatesUncheckedOnceCtxEnds pins the
// deferral: a scan whose context has ended checks nothing and reads nothing.
func TestWorkflowInputVerdictsBatchLeavesCandidatesUncheckedOnceCtxEnds(t *testing.T) {
	store := newInputBatchCountingStore()
	_, step := seedInputBatchWorkflow(t, store, "closed")
	store.resetCounts()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	checks := workflowInputVerdictsBatch(ctx, store, []beads.Bead{step}, nil, nil, nil, nil)

	if checks[0].Checked {
		t.Fatalf("check = %+v, want unchecked", checks[0])
	}
	if got := store.perCandidateReads() + store.seatLists.Load() + store.exactBatches.Load() + store.depBatches.Load() + store.childBatches.Load(); got != 0 {
		t.Fatalf("reads after the scan ended = %d, want 0", got)
	}
}

// scaleHookClaimBudgets shrinks the claim's read budget, write cap, scan
// budget and scan reserve for one test, keeping the production proportions
// (10 s, 5 s, 5 s, 3 s), so a test can run a claim to its deadlines in real
// time. The scan budget is derived from the write cap, as in production.
func scaleHookClaimBudgets(t *testing.T) {
	t.Helper()
	prevRead, prevWrite, prevScan, prevReserve := hookClaimReadBudget, hookClaimWriteCap, hookRetireScanBudget, hookRetireScanReserve
	hookClaimReadBudget, hookClaimWriteCap, hookRetireScanReserve = time.Second, 500*time.Millisecond, 300*time.Millisecond
	hookRetireScanBudget = hookClaimWriteCap
	t.Cleanup(func() {
		hookClaimReadBudget, hookClaimWriteCap, hookRetireScanBudget, hookRetireScanReserve = prevRead, prevWrite, prevScan, prevReserve
	})
}

// slowInputStore is a bd-shaped store bound to ctx, as the claim's BdStore is.
// A one-id Get of an id in slow blocks until ctx ends and then fails; with
// slow["*"] set, every read does. Other reads answer at once.
type slowInputStore struct {
	*inputBatchCountingStore
	ctx  context.Context
	slow map[string]bool
}

// wait blocks until ctx ends when every read is slow.
func (s *slowInputStore) wait(ids ...string) error {
	if !s.slow["*"] {
		return nil
	}
	<-s.ctx.Done()
	return fmt.Errorf("reading %v: %w", ids, s.ctx.Err())
}

func (s *slowInputStore) Get(id string) (beads.Bead, error) {
	if s.slow[id] {
		<-s.ctx.Done()
		return beads.Bead{}, fmt.Errorf("reading %s: %w", id, s.ctx.Err())
	}
	if err := s.wait(id); err != nil {
		return beads.Bead{}, err
	}
	return s.inputBatchCountingStore.Get(id)
}

func (s *slowInputStore) GetExactBatch(ids []string) (map[string]beads.Bead, []string, error) {
	if err := s.wait(ids...); err != nil {
		return nil, nil, err
	}
	return s.inputBatchCountingStore.GetExactBatch(ids)
}

func (s *slowInputStore) DepListBatch(ids []string) (map[string][]beads.Dep, error) {
	if err := s.wait(ids...); err != nil {
		return nil, err
	}
	return s.inputBatchCountingStore.DepListBatch(ids)
}

func (s *slowInputStore) ChildrenOfAny(ids []string, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if err := s.wait(ids...); err != nil {
		return nil, err
	}
	return s.inputBatchCountingStore.ChildrenOfAny(ids, opts...)
}

// slowStoreClaimOps is a doHookClaim seam set whose work query serves steps,
// whose input check is the real batch over a slowInputStore holding store and
// slowing the ids in slow, and whose claim succeeds at once. retired records
// each workflow retirement.
func slowStoreClaimOps(t *testing.T, store *inputBatchCountingStore, steps []beads.Bead, slow map[string]bool, retired *[]string) hookClaimOps {
	t.Helper()
	output, err := json.Marshal(steps)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return hookClaimOps{
		Runner: func(string, string) (string, error) { return string(output), nil },
		Claim: func(_ context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
			return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
		},
		InputVerdicts: func(ctx context.Context, _ string, _ []string, cs []beads.Bead, identity []string, prove workflowInputAbsenceProver, settle hookInputSettleFunc, warn io.Writer) []hookInputCheck {
			return workflowInputVerdictsBatch(ctx, &slowInputStore{inputBatchCountingStore: store, ctx: ctx, slow: slow}, cs, identity, prove, settle, warn)
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			*retired = append(*retired, verdict.RootID)
			return nil
		},
		ListContinuation: func(context.Context, string, []string, string, string) ([]beads.Bead, error) {
			return nil, nil
		},
		AssignContinuation: func(context.Context, string, []string, string, string) error { return nil },
		ResolveWorkBranch:  func(hookClaimWorkTree) string { return "" },
		StampWorkMeta: func(context.Context, string, []string, string, string, map[string]string) error {
			return nil
		},
		PublishRunMap: func(string, string, ...string) error { return nil },
	}
}

// slowStoreClaimOptions is the routed worker the slow-store tests claim as.
var slowStoreClaimOptions = hookClaimOptions{Assignee: "worker-1", RouteTargets: []string{"worker", "rig/worker"}, JSON: true}

// hookClaimResultOf decodes doHookClaim's JSON result.
func hookClaimResultOf(t *testing.T, stdout, stderr *bytes.Buffer) hookClaimJSONResult {
	t.Helper()
	var result hookClaimJSONResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &result); err != nil {
		t.Fatalf("stdout %q is not one JSON result: %v (stderr=%q)", stdout.String(), err, stderr.String())
	}
	return result
}

// TestDoHookClaimAnswersInsideTheCallerTimeoutWithASlowInputStore is the
// gc-snsf.238 specimen, driven through the real batch: the claim reaches its
// done-workflow scan and every input read then hangs, the shape in which a
// 20 s caller killed `gc hook --claim` before it printed anything. The scan's reads end
// before the read deadline, its candidates are deferred, and the claim's JSON
// arrives inside the answer budget, measured from the invocation's start. A
// claim that reaches the scan past the read deadline reads nothing, starts no
// write, and answers reason deadline.
func TestDoHookClaimAnswersInsideTheCallerTimeoutWithASlowInputStore(t *testing.T) {
	scaleHookClaimBudgets(t)
	for _, tc := range []struct {
		spent      time.Duration
		wantAction string
	}{
		{0, "work"},
		{hookClaimReadBudget + 100*time.Millisecond, "drain"},
	} {
		t.Run(tc.spent.String(), func(t *testing.T) {
			store := newInputBatchCountingStore()
			var steps []beads.Bead
			for range 20 {
				_, step := seedInputBatchWorkflow(t, store, "closed")
				steps = append(steps, step)
			}
			var retired []string
			ops := slowStoreClaimOps(t, store, steps, map[string]bool{"*": true}, &retired)
			claimed := false
			claim := ops.Claim
			ops.Claim = func(ctx context.Context, dir string, env []string, beadID, assignee string) (beads.Bead, bool, error) {
				claimed = true
				return claim(ctx, dir, env, beadID, assignee)
			}
			ops.InvokedAt = time.Now().Add(-tc.spent)
			store.resetCounts()

			var stdout, stderr bytes.Buffer
			doHookClaim("query", "/rig", slowStoreClaimOptions, ops, &stdout, &stderr)
			answeredAfter := time.Since(ops.InvokedAt)

			result := hookClaimResultOf(t, &stdout, &stderr)
			if result.Action != tc.wantAction {
				t.Fatalf("action = %q, want %q (stderr=%q)", result.Action, tc.wantAction, stderr.String())
			}
			if answeredAfter >= hookClaimAnswerBudget() {
				t.Fatalf("JSON arrived %s after the invocation began, want under %s", answeredAfter, hookClaimAnswerBudget())
			}
			if len(retired) != 0 {
				t.Fatalf("retired %v with every input read hanging", retired)
			}
			if tc.wantAction == "work" {
				if !claimed || !strings.Contains(stderr.String(), "20 left unchecked") {
					t.Fatalf("claimed=%t stderr=%q, want a claim and the 20 deferred candidates reported", claimed, stderr.String())
				}
				return
			}
			if claimed || result.Reason != hookClaimReasonDeadline || result.DrainAcknowledged {
				t.Fatalf("claimed=%t result=%+v, want no claim, reason deadline, drain not acknowledged", claimed, result)
			}
			if got := store.exactBatches.Load() + store.depBatches.Load(); got != 0 {
				t.Fatalf("batch reads past the read deadline = %d, want 0", got)
			}
		})
	}
}

// TestDoHookClaimRetiresWhatItCheckedBeforeTheScanRanOut is review finding F1:
// a scan that runs out of time must still retire the workflows it settled.
// The claim is set up as production sets it (InvokedAt at the invocation's
// start). Five workflows' input is terminal and their reads answer; the sixth
// candidate's root read hangs until the scan's time ends. The five are retired
// as their checks land, and the claim still answers in time.
func TestDoHookClaimRetiresWhatItCheckedBeforeTheScanRanOut(t *testing.T) {
	scaleHookClaimBudgets(t)
	store := newInputBatchCountingStore()
	var steps []beads.Bead
	var settledRoots []string
	for range 5 {
		root, step := seedInputBatchWorkflow(t, store, "closed")
		steps = append(steps, step)
		settledRoots = append(settledRoots, root.ID)
	}
	_, hanging := seedInputBatchWorkflow(t, store, "no_root")
	steps = append(steps, hanging)
	var retired []string
	ops := slowStoreClaimOps(t, store, steps, map[string]bool{"missing-root": true}, &retired)
	ops.InvokedAt = time.Now()

	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/rig", slowStoreClaimOptions, ops, &stdout, &stderr)
	answeredAfter := time.Since(ops.InvokedAt)

	if got := strings.Join(retired, ","); got != strings.Join(settledRoots, ",") {
		t.Fatalf("retired %q, want the five settled roots %q (stderr=%q)", got, strings.Join(settledRoots, ","), stderr.String())
	}
	result := hookClaimResultOf(t, &stdout, &stderr)
	if result.Action != "work" || result.BeadID != hanging.ID {
		t.Fatalf("result = %+v, want the unchecked candidate %s claimed (stderr=%q)", result, hanging.ID, stderr.String())
	}
	if answeredAfter >= hookClaimAnswerBudget() {
		t.Fatalf("JSON arrived %s after the invocation began, want under %s", answeredAfter, hookClaimAnswerBudget())
	}
}

// TestDoHookClaimRetirementSharesTheAnswerBudget is review finding F2: a
// retirement that starts before the read deadline does not get a fresh
// mutation timeout. Every retirement here hangs until its context ends. Each
// gets at most the write cap and only inside the total scan budget, none starts
// past the read deadline, the live step behind the settled ones is claimed, and
// the command ends inside the answer budget.
func TestDoHookClaimRetirementSharesTheAnswerBudget(t *testing.T) {
	scaleHookClaimBudgets(t)
	store := newInputBatchCountingStore()
	var steps []beads.Bead
	for range 6 {
		_, step := seedInputBatchWorkflow(t, store, "closed")
		steps = append(steps, step)
	}
	_, live := seedInputBatchWorkflow(t, store, "open")
	steps = append(steps, live)
	var retired []string
	ops := slowStoreClaimOps(t, store, steps, nil, &retired)
	ops.InvokedAt = time.Now()
	readDeadline := ops.InvokedAt.Add(hookClaimReadBudget)
	answerDeadline := ops.InvokedAt.Add(hookClaimAnswerBudget())
	var starts atomic.Int32
	ops.RetireWorkflow = func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
		starts.Add(1)
		if time.Now().After(readDeadline) {
			t.Error("a retirement started past the read deadline")
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > hookClaimWriteCap || deadline.After(answerDeadline) {
			t.Errorf("retirement deadline = %v (set %t), want within the %s write cap and by the answer deadline", deadline, ok, hookClaimWriteCap)
		}
		<-ctx.Done()
		return ctx.Err()
	}

	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/rig", slowStoreClaimOptions, ops, &stdout, &stderr)
	answeredAfter := time.Since(ops.InvokedAt)

	if starts.Load() == 0 {
		t.Fatal("no retirement started")
	}
	result := hookClaimResultOf(t, &stdout, &stderr)
	if result.Action != "work" || result.BeadID != live.ID {
		t.Fatalf("result = %+v, want the live step %s claimed (stderr=%q)", result, live.ID, stderr.String())
	}
	if answeredAfter >= hookClaimAnswerBudget() {
		t.Fatalf("JSON arrived %s after the invocation began, want under %s", answeredAfter, hookClaimAnswerBudget())
	}
}

// TestDoHookClaimAnswersDeadlineWhenTheWorkQueryRunsPastTheReadBudget is the
// work-query half of review finding F5: a work query still running at the read
// deadline is abandoned, and the claim prints a deadline answer with no claim
// and the drain not acknowledged, so its caller runs it again.
func TestDoHookClaimAnswersDeadlineWhenTheWorkQueryRunsPastTheReadBudget(t *testing.T) {
	scaleHookClaimBudgets(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	acked := false
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) {
			<-release
			return "[]", nil
		},
		Claim: func(context.Context, string, []string, string, string) (beads.Bead, bool, error) {
			t.Error("claim after the read deadline")
			return beads.Bead{}, false, errors.New("unexpected")
		},
		DrainAck: func(io.Writer) error {
			acked = true
			return nil
		},
		InvokedAt: time.Now(),
	}
	opts := slowStoreClaimOptions
	opts.DrainAck = true

	var stdout, stderr bytes.Buffer
	code := doHookClaim("query", "/rig", opts, ops, &stdout, &stderr)
	answeredAfter := time.Since(ops.InvokedAt)

	result := hookClaimResultOf(t, &stdout, &stderr)
	if code != 1 || result.Action != "drain" || result.Reason != hookClaimReasonDeadline || result.DrainAcknowledged || acked {
		t.Fatalf("code=%d result=%+v acked=%t, want exit 1, reason deadline, drain not acknowledged (stderr=%q)", code, result, acked, stderr.String())
	}
	if answeredAfter < hookClaimReadBudget || answeredAfter >= hookClaimAnswerBudget() {
		t.Fatalf("JSON arrived %s after the invocation began, want at the %s read deadline", answeredAfter, hookClaimReadBudget)
	}
}

// TestClaimHookWorkWithRunnerAnswersDeadlineWhenTheFederatedQueryHangs is the
// production door of the same F5 case: claimHookWorkWithRunner's store
// selection hangs past the read deadline.
func TestClaimHookWorkWithRunnerAnswersDeadlineWhenTheFederatedQueryHangs(t *testing.T) {
	scaleHookClaimBudgets(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stores := []hookStore{{dir: "city"}}
	run := func(string, string, []string) (string, error) {
		<-release
		return "[]", nil
	}
	ops := hookClaimOps{InvokedAt: time.Now()}

	var stdout, stderr bytes.Buffer
	code := claimHookWorkWithRunner("bd ready --json", "city", nil, stores, slowStoreClaimOptions, ops, run, func(string, error) {}, &stdout, &stderr)
	answeredAfter := time.Since(ops.InvokedAt)

	result := hookClaimResultOf(t, &stdout, &stderr)
	if code != 1 || result.Reason != hookClaimReasonDeadline {
		t.Fatalf("code=%d result=%+v, want exit 1 and reason deadline (stderr=%q)", code, result, stderr.String())
	}
	if answeredAfter >= hookClaimAnswerBudget() {
		t.Fatalf("JSON arrived %s after the invocation began, want under %s", answeredAfter, hookClaimAnswerBudget())
	}
}

// TestDoHookClaimCapsTheClaimWriteAndAnswersInTime is the write half of F5: a
// claim write that starts before the read deadline gets the whole write cap
// and no more, and the JSON still arrives inside the answer budget when the
// write hangs.
func TestDoHookClaimCapsTheClaimWriteAndAnswersInTime(t *testing.T) {
	scaleHookClaimBudgets(t)
	output, err := json.Marshal([]beads.Bead{retireScanStep("step-1", "")})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var budget time.Duration
	// The query ends 300 ms before the read deadline. Its run time is on the
	// claim's clock, not slept: the invocation began that long ago and the
	// query answers at once, so the claim write starts inside the read budget.
	invokedAt := time.Now().Add(-(hookClaimReadBudget - 300*time.Millisecond))
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) {
			return string(output), nil
		},
		Claim: func(ctx context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, bool, error) {
			deadline, _ := ctx.Deadline()
			budget = time.Until(deadline)
			<-ctx.Done()
			return beads.Bead{ID: beadID}, false, ctx.Err()
		},
		EmitClaimFailed: func(string, hookClaimOptions, error) {},
		InvokedAt:       invokedAt,
	}

	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/rig", slowStoreClaimOptions, ops, &stdout, &stderr)
	answeredAfter := time.Since(ops.InvokedAt)

	if budget <= hookClaimWriteCap-100*time.Millisecond || budget > hookClaimWriteCap {
		t.Fatalf("claim write budget = %s, want the whole %s write cap", budget, hookClaimWriteCap)
	}
	result := hookClaimResultOf(t, &stdout, &stderr)
	if result.Action != "drain" {
		t.Fatalf("result = %+v, want a drain after the hung claim (stderr=%q)", result, stderr.String())
	}
	if answeredAfter >= hookClaimAnswerBudget() {
		t.Fatalf("JSON arrived %s after the invocation began, want under %s", answeredAfter, hookClaimAnswerBudget())
	}
}

// TestHookClaimBudgetsFitTheShortestCaller pins the answer budget, the read
// budget then one write's cap, to the 15 s a provider hook callback gets, and
// the scan's reserve inside the read budget.
func TestHookClaimBudgetsFitTheShortestCaller(t *testing.T) {
	if hookClaimReadBudget != 10*time.Second || hookClaimWriteCap != 5*time.Second {
		t.Fatalf("read budget %s, write cap %s; want 10 s and 5 s (gc-snsf.245)", hookClaimReadBudget, hookClaimWriteCap)
	}
	if hookClaimAnswerBudget() > defaultHookRunTimeout {
		t.Fatalf("hookClaimAnswerBudget = %s, want <= the %s hook callback timeout", hookClaimAnswerBudget(), defaultHookRunTimeout)
	}
	if hookRetireScanReserve <= 0 || hookRetireScanReserve >= hookClaimReadBudget {
		t.Fatalf("hookRetireScanReserve = %s, want inside (0, %s)", hookRetireScanReserve, hookClaimReadBudget)
	}
}

// TestHookClaimOpsBatchInputCheckOnlyBesideTheDefaultCheck pins that the batch
// default rides only with the default per-candidate check: ops that override
// InputVerdict (a class route, a test) keep the check they named.
func TestHookClaimOpsBatchInputCheckOnlyBesideTheDefaultCheck(t *testing.T) {
	var defaults hookClaimOps
	defaults.applyDefaults()
	if defaults.InputVerdicts == nil {
		t.Fatal("default ops have no batched input check")
	}
	custom := hookClaimOps{InputVerdict: func(context.Context, string, []string, beads.Bead, []string, workflowInputAbsenceProver) (workflowInputVerdict, error) {
		return workflowInputVerdict{}, nil
	}}
	custom.applyDefaults()
	if custom.InputVerdicts != nil {
		t.Fatal("ops with their own InputVerdict were given the default batch check")
	}
}

// TestDoHookClaimRetirementBudgetBoundedByWriteCap is gc-snsf.268: the total
// retirement scan budget is bounded by hookClaimWriteCap (5 s), so slow
// retirements cannot starve the claim query. The retirements get at most the
// write cap in total, not hookClaimMutationTimeout (10 s) each. They run after
// the claim, and the command ends inside the answer budget.
func TestDoHookClaimRetirementBudgetBoundedByWriteCap(t *testing.T) {
	scaleHookClaimBudgets(t)
	store := newInputBatchCountingStore()
	var steps []beads.Bead
	// Create more retirements than can fit in the 5 s retirement budget.
	// Each retirement will hang for ~hookClaimWriteCap.
	for range 6 {
		_, step := seedInputBatchWorkflow(t, store, "closed")
		steps = append(steps, step)
	}
	_, live := seedInputBatchWorkflow(t, store, "open")
	steps = append(steps, live)
	var retired []string
	ops := slowStoreClaimOps(t, store, steps, nil, &retired)
	ops.InvokedAt = time.Now()
	readDeadline := ops.InvokedAt.Add(hookClaimReadBudget)
	answerDeadline := ops.InvokedAt.Add(hookClaimAnswerBudget())

	var scanStarts atomic.Int32
	var claimStarts atomic.Int32

	// Each retirement hangs until its context ends, simulating a slow store.
	ops.RetireWorkflow = func(ctx context.Context, _ string, _ []string, _ workflowInputVerdict) error {
		scanStarts.Add(1)
		if time.Now().After(readDeadline) {
			t.Error("a retirement started past the read deadline")
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > hookClaimWriteCap || deadline.After(answerDeadline) {
			t.Errorf("retirement deadline = %v (set %t), want within the %s write cap and by the answer deadline", deadline, ok, hookClaimWriteCap)
		}
		<-ctx.Done()
		return ctx.Err()
	}

	// The claim runs before any retirement.
	originalClaim := ops.Claim
	ops.Claim = func(ctx context.Context, dir string, env []string, beadID, assignee string) (beads.Bead, bool, error) {
		claimStarts.Add(1)
		if scanStarts.Load() != 0 {
			t.Error("a retirement started before the claim")
		}
		if time.Now().After(readDeadline) {
			t.Error("claim started past the read deadline")
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > hookClaimWriteCap || deadline.After(answerDeadline) {
			t.Errorf("claim deadline = %v (set %t), want within the %s write cap and by the answer deadline", deadline, ok, hookClaimWriteCap)
		}
		return originalClaim(ctx, dir, env, beadID, assignee)
	}

	var stdout, stderr bytes.Buffer
	doHookClaim("query", "/rig", slowStoreClaimOptions, ops, &stdout, &stderr)
	answeredAfter := time.Since(ops.InvokedAt)

	// The first slow retirement spends the whole retirement budget (capped at
	// hookClaimWriteCap), so no second retirement starts on a spent budget.
	if got := scanStarts.Load(); got != 1 {
		t.Fatalf("retirements started = %d, want 1: the %s budget bounds all the retirements together", got, hookClaimWriteCap)
	}

	// The claim query MUST run — it gets its share of the answer budget.
	if claimStarts.Load() == 0 {
		t.Fatal("claim did not run; retirements starved the claim")
	}

	result := hookClaimResultOf(t, &stdout, &stderr)
	// The claim should succeed (work action), not answer deadline.
	if result.Action != "work" || result.BeadID != live.ID {
		t.Fatalf("result = %+v, want the live step %s claimed (stderr=%q)", result, live.ID, stderr.String())
	}
	if answeredAfter >= hookClaimAnswerBudget() {
		t.Fatalf("JSON arrived %s after the invocation began, want under %s", answeredAfter, hookClaimAnswerBudget())
	}
}
