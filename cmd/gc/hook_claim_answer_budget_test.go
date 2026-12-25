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
// them the way BdStore does: the one-id DepList is bd's join over the
// depended-on beads' rows, so an edge to a bead this store does not hold
// (dangling, or in another store) is dropped.
type inputBatchCountingStore struct {
	*beads.MemStore
	gets, lists, seatLists, depLists atomic.Int32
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

func (s *inputBatchCountingStore) resetCounts() {
	for _, c := range []*atomic.Int32{&s.gets, &s.lists, &s.seatLists, &s.depLists} {
		c.Store(0)
	}
}

// reads is the count of all reads.
func (s *inputBatchCountingStore) reads() int32 {
	return s.gets.Load() + s.lists.Load() + s.seatLists.Load() + s.depLists.Load()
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

// scaleHookClaimBudgets shrinks the claim's read budget, write cap and input
// check cap for one test, keeping the production proportions (10 s, 5 s, 3 s),
// so a test can run a claim to its deadlines in real time.
func scaleHookClaimBudgets(t *testing.T) {
	t.Helper()
	prevRead, prevWrite, prevCheck := hookClaimReadBudget, hookClaimWriteCap, hookInputCheckCap
	hookClaimReadBudget, hookClaimWriteCap, hookInputCheckCap = time.Second, 500*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() {
		hookClaimReadBudget, hookClaimWriteCap, hookInputCheckCap = prevRead, prevWrite, prevCheck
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

// slowStoreClaimOps is a doHookClaim seam set whose work query serves steps,
// whose input check is the real one over a slowInputStore holding store and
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
		InputVerdict: func(ctx context.Context, _ string, _ []string, candidate beads.Bead, identity []string, prove workflowInputAbsenceProver) (workflowInputVerdict, error) {
			return workflowInputDone(ctx, beadstest.Work(&slowInputStore{inputBatchCountingStore: store, ctx: ctx, slow: slow}), candidate, identity, prove)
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
// gc-snsf.238 specimen: every input read hangs, the shape in which a 20 s
// caller killed `gc hook --claim` before it printed anything. The check of the
// first candidate ends at its cap, the candidate is claimed unchecked, and the
// JSON arrives inside the answer budget, measured from the invocation's start.
// A claim that gets there past the read deadline reads nothing, starts no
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
				if !claimed || strings.Count(stderr.String(), "checking input convoy for") != 1 {
					t.Fatalf("claimed=%t stderr=%q, want a claim and one warning about the failed check", claimed, stderr.String())
				}
				return
			}
			if claimed || result.Reason != hookClaimReasonDeadline || result.DrainAcknowledged {
				t.Fatalf("claimed=%t result=%+v, want no claim, reason deadline, drain not acknowledged", claimed, result)
			}
			if got := store.reads(); got != 0 {
				t.Fatalf("reads past the read deadline = %d, want 0", got)
			}
		})
	}
}

// TestDoHookClaimRetiresSettledWorkflowsOnItsWayToLiveWork is review finding F1:
// the settled workflows a claim meets before it finds live work are retired.
// The claim is set up as production sets it (InvokedAt at the invocation's
// start). Five workflows' input is terminal and their reads answer; the sixth
// candidate's root read hangs until the check's time ends. The five are retired
// as their checks land, and the claim still answers in time.
func TestDoHookClaimRetiresSettledWorkflowsOnItsWayToLiveWork(t *testing.T) {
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
		return nil // slow, but done: the claim goes on to the next candidate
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
// the input check's cap inside the read budget.
func TestHookClaimBudgetsFitTheShortestCaller(t *testing.T) {
	if hookClaimReadBudget != 10*time.Second || hookClaimWriteCap != 5*time.Second {
		t.Fatalf("read budget %s, write cap %s; want 10 s and 5 s (gc-snsf.245)", hookClaimReadBudget, hookClaimWriteCap)
	}
	if hookClaimAnswerBudget() > defaultHookRunTimeout {
		t.Fatalf("hookClaimAnswerBudget = %s, want <= the %s hook callback timeout", hookClaimAnswerBudget(), defaultHookRunTimeout)
	}
	if hookInputCheckCap <= 0 || hookInputCheckCap >= hookClaimReadBudget {
		t.Fatalf("hookInputCheckCap = %s, want inside (0, %s)", hookInputCheckCap, hookClaimReadBudget)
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
