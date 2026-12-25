package main

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/convoy"
)

// hookInputCheck is one candidate's answer from the done-workflow scan: the
// verdict and error its input check returned, and whether the check ran at all
// (false when the scan budget was spent before it started).
type hookInputCheck struct {
	Verdict workflowInputVerdict
	Err     error
	Checked bool
}

// hookInputSettleFunc receives candidate i's check as soon as it is made,
// before the next check starts, so the scan can act on a settled workflow
// while it still has time to.
type hookInputSettleFunc func(i int, check hookInputCheck)

// hookInputVerdictsFunc checks the input convoys of many candidates in one
// pass. It hands each check to settle as soon as it is made, and returns one
// hookInputCheck per candidate, in order. A batch read it could not use is
// reported once on warn. It is the batch shape of hookInputVerdictFunc, and the
// default claim path uses it so the scan costs a fixed number of store reads
// per claim rather than several per candidate (gc-snsf.238).
type hookInputVerdictsFunc func(ctx context.Context, dir string, env []string, candidates []beads.Bead, identityCandidates []string, prove workflowInputAbsenceProver, settle hookInputSettleFunc, warn io.Writer) []hookInputCheck

// hookInputVerdictsWithBdStore is the default InputVerdicts seam:
// workflowInputVerdictsBatch over the bd store at dir.
func hookInputVerdictsWithBdStore(ctx context.Context, dir string, env []string, candidates []beads.Bead, identityCandidates []string, prove workflowInputAbsenceProver, settle hookInputSettleFunc, warn io.Writer) []hookInputCheck {
	return workflowInputVerdictsBatch(ctx, hookClaimBdStoreContext(ctx, dir, env, ""), candidates, identityCandidates, prove, settle, warn)
}

// workflowInputBatchReads is what the batched input check reads from the
// store holding the workflows and their input: the per-id reads a check makes,
// and the three batch reads that answer them for every candidate at once.
type workflowInputBatchReads interface {
	convoy.MemberReads
	GetExactBatch(ids []string) (map[string]beads.Bead, []string, error)
	DepListBatch(ids []string) (map[string][]beads.Dep, error)
	ChildrenOfAny(parentIDs []string, opts ...beads.QueryOpt) ([]beads.Bead, error)
}

// workflowInputVerdictsBatch answers, for every candidate, what
// workflowInputDone answers for it alone, after reading what those checks
// need in batches (prefetchWorkflowInputs): a fixed number of store reads per
// claim, whatever the number of candidates, plus one step-seat list per
// workflow whose input is handed off.
//
// The verdicts come from workflowInputDoneOver, the check workflowInputDone
// runs, over a read-through cache of those batches (workflowInputPrefetch).
// The cache holds only answers the per-id reads would give, and a read it
// does not hold (a stage the store cannot batch or that failed, a bead only
// Get's fallback reaches, an absent id, a convoy with an edge to a bead this
// store does not hold) goes to the store, so the batch makes a check cheaper
// but never changes its answer. Each check is handed to settle as it is made.
// A candidate reached after ctx ends is left unchecked.
func workflowInputVerdictsBatch(ctx context.Context, reads workflowInputBatchReads, candidates []beads.Bead, identityCandidates []string, prove workflowInputAbsenceProver, settle hookInputSettleFunc, warn io.Writer) []hookInputCheck {
	checks := make([]hookInputCheck, len(candidates))
	if len(candidates) == 0 || ctx.Err() != nil {
		return checks
	}
	cache := prefetchWorkflowInputs(ctx, reads, candidates, identityCandidates, warn)
	members := func(convoyID string) ([]beads.Bead, error) {
		return convoy.MembersVia(cache, convoyID, true)
	}
	for i, candidate := range candidates {
		if ctx.Err() != nil {
			break
		}
		verdict, err := workflowInputDoneOver(ctx, cache, cache, nil, members, candidate, identityCandidates, prove, true)
		checks[i] = hookInputCheck{Verdict: verdict, Err: err, Checked: true}
		if settle != nil {
			settle(i, checks[i])
		}
	}
	return checks
}

// workflowInputPrefetch is a read-through cache over a store for the reads
// workflowInputDoneOver makes. It answers Get for the beads the batches found,
// the legacy-children List membership makes for each convoy whose children
// were read, DepList DOWN for each convoy whose edges the batches answered
// exactly as the one-id read does, and the step-seat List for each workflow
// root whose steps were read. Everything else goes to the store.
type workflowInputPrefetch struct {
	next     convoy.MemberReads
	found    map[string]beads.Bead
	children map[string][]beads.Bead
	down     map[string][]beads.Dep
	steps    map[string][]beads.Bead
}

func (p *workflowInputPrefetch) Get(id string) (beads.Bead, error) {
	if b, ok := p.found[id]; ok {
		return b, nil
	}
	return p.next.Get(id)
}

// List answers the exact queries the check makes for a convoy's legacy
// children (beads.Store.Children with IncludeClosed) and for a workflow's step
// seats (workflowStepSeatQuery); any other query goes to the store.
func (p *workflowInputPrefetch) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.ParentID != "" && reflect.DeepEqual(query, legacyChildrenQuery(query.ParentID)) {
		if kids, ok := p.children[query.ParentID]; ok {
			return append([]beads.Bead(nil), kids...), nil
		}
	}
	if rootID := query.Metadata[beadmeta.RootBeadIDMetadataKey]; rootID != "" && reflect.DeepEqual(query, workflowStepSeatQuery(rootID)) {
		if steps, ok := p.steps[rootID]; ok {
			return append([]beads.Bead(nil), steps...), nil
		}
	}
	return p.next.List(query)
}

func (p *workflowInputPrefetch) DepList(id, direction string) ([]beads.Dep, error) {
	if direction == "down" {
		if deps, ok := p.down[id]; ok {
			return append([]beads.Dep(nil), deps...), nil
		}
	}
	return p.next.DepList(id, direction)
}

// legacyChildrenQuery is the List convoy membership makes for convoyID's
// legacy parent-child members: the query beads.Store.Children(convoyID,
// IncludeClosed) runs, which ChildrenOfAny answers for many parents at once.
func legacyChildrenQuery(convoyID string) beads.ListQuery {
	return beads.ListQuery{ParentID: convoyID, IncludeClosed: true, Sort: beads.SortCreatedAsc}
}

// workflowInputBatchChunk caps the ids one batch read names, so a long ready
// list cannot build an unbounded bd command line.
const workflowInputBatchChunk = 100

// workflowInputSeatReadsAtOnce bounds how many step-seat lists the prefetch
// runs at once. No store read answers "the steps of any of these roots" in one
// call (a metadata match takes one value), so the seats are read per root, in
// parallel.
const workflowInputSeatReadsAtOnce = 4

// prefetchWorkflowInputs reads, in batches, what checking candidates' input
// convoys needs, in five stages: the workflow roots, their input convoys, the
// DOWN edges of the convoys the store holds, the beads those edges name, and
// the convoys' legacy children; then the step seats of each root whose input
// is handed off to an assignee outside identityCandidates. A stage that fails,
// or that ctx has ended before, is skipped and reported once on warn: its
// reads are made by the checks themselves, through the store.
func prefetchWorkflowInputs(ctx context.Context, reads workflowInputBatchReads, candidates []beads.Bead, identityCandidates []string, warn io.Writer) *workflowInputPrefetch {
	p := &workflowInputPrefetch{
		next:     reads,
		found:    map[string]beads.Bead{},
		children: map[string][]beads.Bead{},
		down:     map[string][]beads.Dep{},
		steps:    map[string][]beads.Bead{},
	}
	stageFailed := func(stage string, err error) {
		if warn != nil {
			fmt.Fprintf(warn, "gc hook --claim: input check: the batched read of %s failed, so those reads go one at a time: %v\n", stage, err) //nolint:errcheck
		}
	}
	getExact := func(stage string, ids []string) {
		for start := 0; start < len(ids) && ctx.Err() == nil; start += workflowInputBatchChunk {
			found, _, err := reads.GetExactBatch(ids[start:min(start+workflowInputBatchChunk, len(ids))])
			if err != nil {
				stageFailed(stage, err)
				return
			}
			for id, b := range found {
				p.found[id] = b
			}
		}
	}

	// Stage 1: the workflow roots the candidates do not carry themselves.
	var rootIDs []string
	seenRoot := map[string]bool{}
	for _, candidate := range candidates {
		if rootID := workflowRootIDForInputCheck(candidate); rootID != "" && rootID != candidate.ID && !seenRoot[rootID] {
			seenRoot[rootID] = true
			rootIDs = append(rootIDs, rootID)
		}
	}
	getExact("workflow roots", rootIDs)

	// rootOf maps each input convoy to the workflow roots that name it, and
	// rootByID keeps each root so the handed-off predicate matches the check's
	// own formula scoping.
	var convoyIDs []string
	rootOf := map[string][]string{}
	rootByID := map[string]beads.Bead{}
	for _, candidate := range candidates {
		rootID := workflowRootIDForInputCheck(candidate)
		root, ok := candidate, rootID != "" && rootID == candidate.ID
		if !ok && rootID != "" {
			root, ok = p.found[rootID]
		}
		if !ok {
			continue
		}
		convoyID := strings.TrimSpace(root.Metadata[beadmeta.InputConvoyIDMetadataKey])
		if convoyID == "" {
			continue
		}
		if _, seen := rootOf[convoyID]; !seen {
			convoyIDs = append(convoyIDs, convoyID)
		}
		if !containsString(rootOf[convoyID], rootID) {
			rootOf[convoyID] = append(rootOf[convoyID], rootID)
			rootByID[rootID] = root
		}
	}
	if len(convoyIDs) == 0 {
		return p
	}

	// Stage 2: the convoys. The later stages name only the convoys the store
	// holds, so one missing convoy cannot turn a batch into a not-found that
	// answers for every convoy in it.
	getExact("input convoys", convoyIDs)
	var held []string
	for _, convoyID := range convoyIDs {
		if _, ok := p.found[convoyID]; ok {
			held = append(held, convoyID)
		}
	}
	if len(held) == 0 {
		return p
	}

	// Stage 3: the held convoys' DOWN edges, which hold their tracks edges. A
	// held convoy the batch has no entry for has no edges.
	edges := map[string][]beads.Dep{}
	edgesRead := false
	if ctx.Err() == nil {
		if down, err := reads.DepListBatch(held); err != nil {
			stageFailed("input convoy edges", err)
		} else {
			edgesRead = true
			for _, convoyID := range held {
				edges[convoyID] = down[convoyID]
			}
		}
	}

	// Stage 4: the beads the edges name. A convoy's edges are cached only when
	// every one of them names a bead this store holds: the one-id DepList the
	// check would otherwise make drops an edge to a bead the store does not
	// hold (dangling, or in another store) while the batch keeps it, so a
	// convoy with such an edge, or one this stage could not confirm, is left
	// to its own read.
	if edgesRead {
		var targetIDs []string
		seenTarget := map[string]bool{}
		for _, convoyID := range held {
			for _, dep := range edges[convoyID] {
				if _, ok := p.found[dep.DependsOnID]; !ok && !seenTarget[dep.DependsOnID] {
					seenTarget[dep.DependsOnID] = true
					targetIDs = append(targetIDs, dep.DependsOnID)
				}
			}
		}
		getExact("input convoy members", targetIDs)
		for _, convoyID := range held {
			if allEdgeTargetsFound(edges[convoyID], p.found) {
				p.down[convoyID] = append([]beads.Dep{}, edges[convoyID]...)
			}
		}
	}

	// Stage 5: the legacy parent-child members of the held convoys.
	if ctx.Err() == nil {
		if kids, err := reads.ChildrenOfAny(held); err != nil {
			stageFailed("legacy convoy children", err)
		} else {
			for _, convoyID := range held {
				p.children[convoyID] = []beads.Bead{}
			}
			for _, kid := range kids {
				if _, ok := p.children[kid.ParentID]; ok {
					p.children[kid.ParentID] = append(p.children[kid.ParentID], kid)
				}
			}
		}
	}

	// Stage 6: the step seats of each root whose input is handed off, the one
	// read a check makes when a member is held by an assignee outside
	// identityCandidates (workflowInputMembersSettled).
	var seatRoots []string
	seenSeatRoot := map[string]bool{}
	for _, convoyID := range held {
		if !p.membersCached(convoyID) {
			continue
		}
		for _, rootID := range rootOf[convoyID] {
			if seenSeatRoot[rootID] {
				continue
			}
			settleKey, settleValue := workflowInputSettleRule(rootByID[rootID])
			if !workflowInputHandedOff(p, convoyID, identityCandidates, settleKey, settleValue) {
				continue
			}
			seenSeatRoot[rootID] = true
			seatRoots = append(seatRoots, rootID)
		}
	}
	p.readStepSeats(ctx, reads, seatRoots, stageFailed)
	return p
}

// membersCached reports whether convoyID's whole membership is answered by the
// cache: its legacy children, its edges, and every bead its tracks edges name.
func (p *workflowInputPrefetch) membersCached(convoyID string) bool {
	if _, ok := p.children[convoyID]; !ok {
		return false
	}
	_, ok := p.down[convoyID]
	return ok
}

// workflowInputHandedOff reports whether the check of a workflow whose input is
// convoyID can read the workflow's step seats: some non-terminal,
// non-settled member is assigned outside identityCandidates
// (workflowInputMembersSettled). A member matching the workflow's declared
// settlement rule is skipped just as the check does.
func workflowInputHandedOff(p *workflowInputPrefetch, convoyID string, identityCandidates []string, settleKey, settleValue string) bool {
	members, err := convoy.MembersVia(p, convoyID, true)
	if err != nil {
		return false
	}
	for _, m := range members {
		if convoy.IsTerminalStatus(m.Status) {
			continue
		}
		if workflowInputMemberHeld(m) {
			return false
		}
		if workflowInputMemberLeftLane(m, settleKey, settleValue) {
			continue
		}
		// The check stops at the first member still unassigned or still ours,
		// before it would read the seats.
		return strings.TrimSpace(m.Assignee) != "" && !hookClaimHasIdentity(m.Assignee, identityCandidates)
	}
	return false
}

// readStepSeats reads the step-seat list of every root in rootIDs, at most
// workflowInputSeatReadsAtOnce at a time, and caches each that answered. A
// failed read is reported once and left to the check.
func (p *workflowInputPrefetch) readStepSeats(ctx context.Context, reads workflowInputBatchReads, rootIDs []string, stageFailed func(string, error)) {
	if len(rootIDs) == 0 || ctx.Err() != nil {
		return
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
	)
	slots := make(chan struct{}, workflowInputSeatReadsAtOnce)
	for _, rootID := range rootIDs {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			steps, err := reads.List(workflowStepSeatQuery(rootID))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			p.steps[rootID] = steps
		}()
	}
	wg.Wait()
	if firstErr != nil {
		stageFailed("workflow step seats", firstErr)
	}
}

// allEdgeTargetsFound reports whether every edge in deps names a bead in found.
func allEdgeTargetsFound(deps []beads.Dep, found map[string]beads.Bead) bool {
	for _, dep := range deps {
		if _, ok := found[dep.DependsOnID]; !ok {
			return false
		}
	}
	return true
}

// hookInputChecks runs the done-workflow scan's input checks for candidates
// inside scan: through ops.InputVerdicts in one pass when the ops have it, or
// ops.InputVerdict one candidate at a time (a class-routed claim, whose roots
// may live in another store, and test seams). Each check is handed to settle
// once, as soon as it is made; a check a seam returned without settling it is
// settled when the seam returns. A candidate the scan budget did not reach is
// returned unchecked and never settled.
func hookInputChecks(scan context.Context, candidates []beads.Bead, opts hookClaimOptions, ops hookClaimOps, dir string, settle hookInputSettleFunc, stderr io.Writer) []hookInputCheck {
	if len(candidates) == 0 || scan.Err() != nil {
		return make([]hookInputCheck, len(candidates))
	}
	settled := make([]bool, len(candidates))
	settleOnce := func(i int, check hookInputCheck) {
		if i < 0 || i >= len(candidates) || settled[i] || !check.Checked {
			return
		}
		settled[i] = true
		if settle != nil {
			settle(i, check)
		}
	}
	var checks []hookInputCheck
	if ops.InputVerdicts != nil {
		checks = ops.InputVerdicts(scan, dir, opts.Env, candidates, opts.IdentityCandidates, ops.ProveInputAbsent, settleOnce, stderr)
		if len(checks) != len(candidates) {
			err := fmt.Errorf("input check answered %d of %d candidates", len(checks), len(candidates))
			checks = make([]hookInputCheck, len(candidates))
			for i := range checks {
				checks[i] = hookInputCheck{Err: err, Checked: true}
			}
		}
	} else {
		checks = make([]hookInputCheck, len(candidates))
		for i, candidate := range candidates {
			if scan.Err() != nil {
				break
			}
			verdict, err := ops.InputVerdict(scan, dir, opts.Env, candidate, opts.IdentityCandidates, ops.ProveInputAbsent)
			checks[i] = hookInputCheck{Verdict: verdict, Err: err, Checked: true}
			settleOnce(i, checks[i])
		}
	}
	for i, check := range checks {
		settleOnce(i, check)
	}
	return checks
}
