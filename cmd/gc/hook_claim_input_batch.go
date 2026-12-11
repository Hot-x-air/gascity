package main

import (
	"context"
	"fmt"
	"reflect"
	"strings"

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

// hookInputVerdictsFunc checks the input convoys of many candidates in one
// pass. It returns one hookInputCheck per candidate, in order. It is the batch
// shape of hookInputVerdictFunc, and the default claim path uses it so the
// scan costs a fixed number of store reads per claim rather than several per
// candidate (gc-snsf.238).
type hookInputVerdictsFunc func(ctx context.Context, dir string, env []string, candidates []beads.Bead, identityCandidates []string, prove workflowInputAbsenceProver) []hookInputCheck

// hookInputVerdictsWithBdStore is the default InputVerdicts seam:
// workflowInputVerdictsBatch over the bd store at dir.
func hookInputVerdictsWithBdStore(ctx context.Context, dir string, env []string, candidates []beads.Bead, identityCandidates []string, prove workflowInputAbsenceProver) []hookInputCheck {
	return workflowInputVerdictsBatch(ctx, hookClaimBdStoreContext(ctx, dir, env, ""), candidates, identityCandidates, prove)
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
// need in batches.
//
// Each check used to read its workflow root, its input convoy, the convoy's
// legacy children and tracks edges, and every tracked member, one store round
// trip each. Under a loaded Dolt server that was about a second per candidate,
// so a dozen stale workflows spent the whole scan budget and a 20 s caller
// killed `gc hook --claim` before it printed its result (gc-snsf.238). The
// reads are now made once per claim, in four stages, whatever the number of
// candidates: the roots, the convoys' DOWN edges, the convoys and their tracked
// members, and the convoys' legacy children.
//
// The verdicts come from workflowInputDoneOver, the check workflowInputDone
// runs, over a read-through cache of those batches (workflowInputPrefetch). A
// read the batches did not answer (a stage the store cannot batch or that
// failed, a bead only Get's fallback reaches, an absent id, a step-seat list)
// goes to the store, so the batch makes a check cheaper but never changes its
// answer. A candidate reached after ctx ends is left unchecked.
func workflowInputVerdictsBatch(ctx context.Context, reads workflowInputBatchReads, candidates []beads.Bead, identityCandidates []string, prove workflowInputAbsenceProver) []hookInputCheck {
	checks := make([]hookInputCheck, len(candidates))
	if len(candidates) == 0 || ctx.Err() != nil {
		return checks
	}
	cache := prefetchWorkflowInputs(ctx, reads, candidates)
	members := func(convoyID string) ([]beads.Bead, error) {
		return convoy.MembersVia(cache, convoyID, true)
	}
	for i, candidate := range candidates {
		if ctx.Err() != nil {
			break
		}
		verdict, err := workflowInputDoneOver(ctx, cache, cache, nil, members, candidate, identityCandidates, prove)
		checks[i] = hookInputCheck{Verdict: verdict, Err: err, Checked: true}
	}
	return checks
}

// workflowInputPrefetch is a read-through cache over a store for the reads
// workflowInputDoneOver makes. It answers Get for the beads the batches found,
// the legacy-children List membership makes for each convoy whose children
// were read, and DepList DOWN for each convoy the edge batch answered.
// Everything else goes to the store.
type workflowInputPrefetch struct {
	next     convoy.MemberReads
	found    map[string]beads.Bead
	children map[string][]beads.Bead
	down     map[string][]beads.Dep
}

func (p *workflowInputPrefetch) Get(id string) (beads.Bead, error) {
	if b, ok := p.found[id]; ok {
		return b, nil
	}
	return p.next.Get(id)
}

// List answers the exact query convoy membership makes for a convoy's legacy
// children (beads.Store.Children with IncludeClosed); any other query goes to
// the store.
func (p *workflowInputPrefetch) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.ParentID != "" && reflect.DeepEqual(query, legacyChildrenQuery(query.ParentID)) {
		if kids, ok := p.children[query.ParentID]; ok {
			return append([]beads.Bead(nil), kids...), nil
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

// prefetchWorkflowInputs reads, in batches, what checking candidates' input
// convoys needs. A stage that fails, or that ctx has ended before, is skipped:
// its reads are made by the checks themselves, through the store.
func prefetchWorkflowInputs(ctx context.Context, reads workflowInputBatchReads, candidates []beads.Bead) *workflowInputPrefetch {
	p := &workflowInputPrefetch{
		next:     reads,
		found:    map[string]beads.Bead{},
		children: map[string][]beads.Bead{},
		down:     map[string][]beads.Dep{},
	}
	getExact := func(ids []string) {
		for start := 0; start < len(ids) && ctx.Err() == nil; start += workflowInputBatchChunk {
			found, _, err := reads.GetExactBatch(ids[start:min(start+workflowInputBatchChunk, len(ids))])
			if err != nil {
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
	getExact(rootIDs)

	var convoyIDs []string
	seenConvoy := map[string]bool{}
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
		if convoyID != "" && !seenConvoy[convoyID] {
			seenConvoy[convoyID] = true
			convoyIDs = append(convoyIDs, convoyID)
		}
	}
	if len(convoyIDs) == 0 {
		return p
	}

	// Stage 2: every convoy's DOWN edges, which hold its tracks edges. A
	// convoy the batch has no entry for (an absent convoy, or one with no
	// edges) is read by its own check.
	var memberIDs []string
	seenMember := map[string]bool{}
	if ctx.Err() == nil {
		if down, err := reads.DepListBatch(convoyIDs); err == nil {
			for _, convoyID := range convoyIDs {
				deps, ok := down[convoyID]
				if !ok {
					continue
				}
				p.down[convoyID] = deps
				for _, dep := range deps {
					if dep.Type == convoy.TrackingDepType && !seenMember[dep.DependsOnID] {
						seenMember[dep.DependsOnID] = true
						memberIDs = append(memberIDs, dep.DependsOnID)
					}
				}
			}
		}
	}

	// Stage 3: the convoys themselves and the members they track.
	getExact(append(append([]string(nil), convoyIDs...), memberIDs...))

	// Stage 4: the legacy parent-child members of the convoys found. Asking
	// only for convoys the store holds keeps a missing one from turning the
	// whole batch into a not-found that reads as "no children".
	var held []string
	for _, convoyID := range convoyIDs {
		if _, ok := p.found[convoyID]; ok {
			held = append(held, convoyID)
		}
	}
	if len(held) > 0 && ctx.Err() == nil {
		if kids, err := reads.ChildrenOfAny(held); err == nil {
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
	return p
}

// hookInputChecks runs the done-workflow scan's input checks for candidates
// inside scan: through ops.InputVerdicts in one pass when the ops have it, or
// ops.InputVerdict one candidate at a time (a class-routed claim, whose roots
// may live in another store, and test seams). A candidate the scan budget did
// not reach is returned unchecked.
func hookInputChecks(scan context.Context, candidates []beads.Bead, opts hookClaimOptions, ops hookClaimOps, dir string) []hookInputCheck {
	if len(candidates) == 0 || scan.Err() != nil {
		return make([]hookInputCheck, len(candidates))
	}
	if ops.InputVerdicts != nil {
		checks := ops.InputVerdicts(scan, dir, opts.Env, candidates, opts.IdentityCandidates, ops.ProveInputAbsent)
		if len(checks) != len(candidates) {
			err := fmt.Errorf("input check answered %d of %d candidates", len(checks), len(candidates))
			checks = make([]hookInputCheck, len(candidates))
			for i := range checks {
				checks[i] = hookInputCheck{Err: err, Checked: true}
			}
		}
		return checks
	}
	checks := make([]hookInputCheck, len(candidates))
	for i, candidate := range candidates {
		if scan.Err() != nil {
			break
		}
		verdict, err := ops.InputVerdict(scan, dir, opts.Env, candidate, opts.IdentityCandidates, ops.ProveInputAbsent)
		checks[i] = hookInputCheck{Verdict: verdict, Err: err, Checked: true}
	}
	return checks
}
