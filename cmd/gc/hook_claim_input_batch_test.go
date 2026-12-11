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
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/convoy"
)

// inputBatchCountingStore is a MemStore that counts its reads and answers the three
// batch reads the claim-time input check uses (an exact batch Get, a batched
// DOWN dep list and a batched children list) the way a served store does: one
// round trip each, whatever the number of ids.
type inputBatchCountingStore struct {
	*beads.MemStore
	gets, lists, depLists                  atomic.Int32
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
	s.lists.Add(1)
	return s.MemStore.List(query)
}

func (s *inputBatchCountingStore) DepList(id, direction string) ([]beads.Dep, error) {
	s.depLists.Add(1)
	return s.MemStore.DepList(id, direction)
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
		out[id] = deps
	}
	return out, nil
}

func (s *inputBatchCountingStore) ChildrenOfAny(parentIDs []string, _ ...beads.QueryOpt) ([]beads.Bead, error) {
	s.childBatches.Add(1)
	var out []beads.Bead
	for _, id := range parentIDs {
		kids, err := s.MemStore.Children(id, beads.IncludeClosed)
		if err != nil {
			return nil, err
		}
		out = append(out, kids...)
	}
	return out, nil
}

func (s *inputBatchCountingStore) resetCounts() {
	for _, c := range []*atomic.Int32{&s.gets, &s.lists, &s.depLists, &s.exactBatches, &s.depBatches, &s.childBatches} {
		c.Store(0)
	}
}

// inputBatchMeta builds a metadata map from key, value pairs.
func inputBatchMeta(kv ...string) map[string]string {
	m := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// seedInputBatchWorkflow adds to store a workflow root whose input convoy tracks one
// work bead, set up by shape, and returns the root and a routed step under it.
// shape is "closed" (input terminal), "self" (input assigned to worker-1),
// "handed_off" (input assigned to another lane), "legacy" (input a legacy
// parent-child convoy member, terminal) or "no_root" (the step names a root
// that does not exist, and no root is returned).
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
	work := beads.Bead{Title: "the work"}
	if shape == "legacy" {
		work.ParentID = conv.ID
	}
	work = mustCreate(work)
	switch shape {
	case "closed", "legacy":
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
		if err := convoy.TrackItemIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, conv.ID, work.ID); err != nil {
			t.Fatalf("track: %v", err)
		}
	}
	root := mustCreate(beads.Bead{Title: "mol", Metadata: inputBatchMeta(
		beadmeta.KindMetadataKey, beadmeta.KindWorkflow,
		beadmeta.InputConvoyIDMetadataKey, conv.ID,
		beadmeta.RoutedToMetadataKey, "rig/worker")})
	step := mustCreate(beads.Bead{Title: "do work", Metadata: inputBatchMeta(
		beadmeta.RootBeadIDMetadataKey, root.ID,
		beadmeta.RoutedToMetadataKey, "rig/worker")})
	return root, step
}

// TestWorkflowInputVerdictsBatchChecksTwentyCandidatesInOneBatchPerStage is
// the gc-snsf.238 cost pin. Twenty candidates, each under its own workflow
// root and input convoy, used to cost a root Get, a legacy-children List, a
// DepList and a member Get each: about a second per candidate on the loaded
// city store. The batch answers all twenty with one read per stage and no
// per-candidate read at all.
func TestWorkflowInputVerdictsBatchChecksTwentyCandidatesInOneBatchPerStage(t *testing.T) {
	store := newInputBatchCountingStore()
	var steps []beads.Bead
	for i := range 20 {
		shape := "self"
		if i%2 == 0 {
			shape = "closed"
		}
		_, step := seedInputBatchWorkflow(t, store, shape)
		steps = append(steps, step)
	}
	store.resetCounts()

	checks := workflowInputVerdictsBatch(context.Background(), store, steps, []string{"worker-1"}, nil)

	if got := store.gets.Load() + store.lists.Load() + store.depLists.Load(); got != 0 {
		t.Fatalf("per-candidate reads = %d (Get %d, List %d, DepList %d), want 0: every read is batched",
			got, store.gets.Load(), store.lists.Load(), store.depLists.Load())
	}
	if got := store.exactBatches.Load(); got != 2 {
		t.Errorf("exact batch Gets = %d, want 2 (the roots, then the convoys with their members)", got)
	}
	if got := store.depBatches.Load(); got != 1 {
		t.Errorf("batched dep lists = %d, want 1", got)
	}
	if got := store.childBatches.Load(); got != 1 {
		t.Errorf("batched children lists = %d, want 1", got)
	}
	for i, check := range checks {
		if !check.Checked || check.Err != nil {
			t.Fatalf("check %d = %+v, want checked without error", i, check)
		}
		want := workflowInputPending
		if i%2 == 0 {
			want = workflowInputComplete
		}
		if check.Verdict.State != want {
			t.Errorf("check %d state = %v, want %v", i, check.Verdict.State, want)
		}
	}
}

// TestWorkflowInputVerdictsBatchAgreesWithPerCandidateCheck pins that the
// batch changes what a check costs, never what it answers: for every input
// shape, including those whose reads the batch cannot answer (a missing root,
// a step-seat list for handed-off work), the batch's verdict is the one
// workflowInputDone gives for the candidate alone.
func TestWorkflowInputVerdictsBatchAgreesWithPerCandidateCheck(t *testing.T) {
	store := newInputBatchCountingStore()
	var candidates []beads.Bead
	for _, shape := range []string{"closed", "self", "handed_off", "legacy", "no_root"} {
		root, step := seedInputBatchWorkflow(t, store, shape)
		candidates = append(candidates, step)
		if root.ID != "" {
			candidates = append(candidates, root)
		}
	}
	identity := []string{"worker-1"}

	checks := workflowInputVerdictsBatch(context.Background(), store, candidates, identity, nil)

	states := map[workflowInputState]int{}
	for i, candidate := range candidates {
		want, wantErr := workflowInputDone(context.Background(), beadstest.Work(store.MemStore), candidate, identity, nil)
		got := checks[i]
		if !got.Checked {
			t.Fatalf("%s: unchecked", candidate.ID)
		}
		if (got.Err == nil) != (wantErr == nil) || fmt.Sprint(got.Verdict) != fmt.Sprint(want) {
			t.Errorf("%s: batch = %+v / %v, per-candidate = %+v / %v", candidate.ID, got.Verdict, got.Err, want, wantErr)
		}
		states[got.Verdict.State]++
	}
	// The fixture must exercise both answers, or agreement proves little.
	if states[workflowInputComplete] == 0 || states[workflowInputPending] == 0 {
		t.Fatalf("verdict states = %v, want both complete and pending among the shapes", states)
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

	checks := workflowInputVerdictsBatch(ctx, store, []beads.Bead{step}, nil, nil)

	if checks[0].Checked {
		t.Fatalf("check = %+v, want unchecked", checks[0])
	}
	if got := store.gets.Load() + store.lists.Load() + store.depLists.Load() + store.exactBatches.Load() + store.depBatches.Load() + store.childBatches.Load(); got != 0 {
		t.Fatalf("reads after the scan ended = %d, want 0", got)
	}
}

// TestDoHookClaimAnswersInsideTheCallerTimeoutWithASlowInputStore is the
// gc-snsf.238 specimen: the claim reached its done-workflow scan eight seconds
// in, the input store then hung, and the 20 s caller killed `gc hook --claim`
// before it printed anything. The scan now ends at the invocation's answer
// deadline, defers its candidates, and the claim's JSON arrives inside the
// shortest caller timeout, 15 s, measured from the invocation's start.
func TestDoHookClaimAnswersInsideTheCallerTimeoutWithASlowInputStore(t *testing.T) {
	for _, spent := range []time.Duration{8 * time.Second, 12 * time.Second} {
		t.Run(spent.String(), func(t *testing.T) {
			candidates := make([]beads.Bead, 0, 20)
			for i := range 20 {
				candidates = append(candidates, retireScanStep(fmt.Sprintf("step-%d", i), fmt.Sprintf("root-%d", i)))
			}
			output, err := json.Marshal(candidates)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var scans atomic.Int32
			ops := hookClaimOps{
				Runner: func(string, string) (string, error) { return string(output), nil },
				Claim: func(_ context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
					return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
				},
				InputVerdict: func(context.Context, string, []string, beads.Bead, []string, workflowInputAbsenceProver) (workflowInputVerdict, error) {
					t.Error("per-candidate check used beside a batch seam")
					return workflowInputVerdict{}, nil
				},
				// A loaded store: the batch read only ends when its context does.
				InputVerdicts: func(ctx context.Context, _ string, _ []string, cs []beads.Bead, _ []string, _ workflowInputAbsenceProver) []hookInputCheck {
					scans.Add(1)
					<-ctx.Done()
					return make([]hookInputCheck, len(cs))
				},
				RetireWorkflow: func(context.Context, string, []string, workflowInputVerdict) error {
					t.Error("unexpected retirement")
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
				// The config load, session fence and work query already took spent.
				InvokedAt: time.Now().Add(-spent),
			}

			var stdout, stderr bytes.Buffer
			code := doHookClaim("query", "/rig", hookClaimOptions{
				Assignee:     "worker-1",
				RouteTargets: []string{"worker"},
				JSON:         true,
			}, ops, &stdout, &stderr)
			answeredAfter := time.Since(ops.InvokedAt)

			if code != 0 || !strings.Contains(stdout.String(), `"action":"work"`) {
				t.Fatalf("doHookClaim = %d, stdout %q, want a work result (stderr=%q)", code, stdout.String(), stderr.String())
			}
			if answeredAfter >= 15*time.Second || answeredAfter >= hookClaimAnswerBudget {
				t.Fatalf("JSON arrived %s after the invocation began, want under 15 s", answeredAfter)
			}
			if !strings.Contains(stderr.String(), "20 left unchecked") {
				t.Fatalf("stderr = %q, want the 20 deferred candidates reported", stderr.String())
			}
			// Past the scan deadline the store is not read at all.
			wantScans := int32(1)
			if spent >= hookClaimAnswerBudget-hookClaimAnswerReserve {
				wantScans = 0
			}
			if got := scans.Load(); got != wantScans {
				t.Fatalf("input scans = %d, want %d", got, wantScans)
			}
		})
	}
}

// TestHookClaimAnswerBudgetFitsTheShortestCaller pins the budget to the 15 s
// a provider hook callback gets, and leaves the claim a reserve inside it.
func TestHookClaimAnswerBudgetFitsTheShortestCaller(t *testing.T) {
	if hookClaimAnswerBudget > defaultHookRunTimeout {
		t.Fatalf("hookClaimAnswerBudget = %s, want <= the %s hook callback timeout", hookClaimAnswerBudget, defaultHookRunTimeout)
	}
	if hookClaimAnswerReserve <= 0 || hookClaimAnswerReserve >= hookClaimAnswerBudget {
		t.Fatalf("hookClaimAnswerReserve = %s, want inside (0, %s)", hookClaimAnswerReserve, hookClaimAnswerBudget)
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
