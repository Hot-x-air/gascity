package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/convoy"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
	"github.com/gastownhall/gascity/internal/storeref"
)

// The workflow input sweep retires open workflow roots whose input convoy work
// has settled even when no seat claims a step (gc-snsf.270). The claim-time
// retirement scan (retireDoneWorkflowCandidates) is bounded by the claim's
// shared 10 s budget and only sees candidates served to that claimant, so a
// leaked mol-do-work step past the budget, or in a workflow no seat is polling,
// keeps its root open and counts as an in-flight workflow for dispatch-ready.
//
// The sweep is housekeeping: it runs off the controller tick on its own
// goroutine, checks the input settlement predicate with handoff disabled
// because it has no claiming seat identity (so assigned members wait), and
// retires settled roots with the same skipped disposition. It reads live,
// rechecks the root and members immediately before the close, and closes the
// whole subtree with one guarded batch at the live revisions it checked, so a
// claim landing before the close refuses the whole batch instead of producing
// a half-closed workflow. A store without guarded batches is left open. It
// never purges input (prove is nil) and leaves genuinely waiting or live-owned
// work alone.
const (
	workflowInputSweepInterval = time.Minute
	workflowInputSweepBudget   = 60 * time.Second
	workflowInputSweepReason   = sourceworkflow.WorkflowInputSweepCloseReason
)

// workflowInputSweepPos is the resume point for a pass that ran out of budget:
// the last root checked in the named scope. Empty means start a full pass.
type workflowInputSweepPos struct {
	Scope  string
	RootID string
}

// workflowInputSweepReport is one sweep pass's totals.
type workflowInputSweepReport struct {
	Scanned int
	Retired int
	Failed  int
}

// errWorkflowInputSweepTooLarge marks a settled subtree above the guarded
// batch's item cap. The sweep leaves it open and reports it once rather than
// failing every minute; a seat polling it can still retire it through the
// claim path.
var errWorkflowInputSweepTooLarge = errors.New("workflow input sweep: subtree exceeds guarded batch limit")

// runWorkflowInputSweepLoop polls the workflow input sweep off-tick until ctx
// ends.
func (cr *CityRuntime) runWorkflowInputSweepLoop(ctx context.Context) {
	if cr.cs == nil {
		return
	}
	ticker := time.NewTicker(workflowInputSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cr.safeTick(func() { cr.retireSettledInputWorkflows(ctx) }, "workflow-input-sweep")
	}
}

// workflowInputSweepScope is one graph/work store pair a sweep pass checks: the
// city scope, or a non-suspended rig scope. Scopes are de-duplicated by their
// graph and work pair, because a shared graph can hold roots whose input convoys
// live in different rig work stores.
type workflowInputSweepScope struct {
	name  string
	graph beads.GraphStore
	work  beads.WorkStore
}

// retireSettledInputWorkflows runs one pick-up pass. It reads nothing while
// the city is quiescent, bounds the pass by workflowInputSweepBudget, resumes
// after the last scope/root checked by an earlier truncated pass, and skips a
// suspended rig's store.
func (cr *CityRuntime) retireSettledInputWorkflows(parent context.Context) workflowInputSweepReport {
	var report workflowInputSweepReport
	if cr.beadsQuiescent.Load() || (cr.cs != nil && cr.cs.storesQuiescent()) {
		return report
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, workflowInputSweepBudget)
	defer cancel()

	scopes := cr.workflowInputSweepScopes()
	if len(scopes) == 0 {
		cr.workflowInputSweepPos = workflowInputSweepPos{}
		return report
	}
	start := 0
	if cr.workflowInputSweepPos.Scope != "" {
		for i, scope := range scopes {
			if scope.name == cr.workflowInputSweepPos.Scope {
				start = i
				break
			}
		}
	}
	for step := 0; step < len(scopes); step++ {
		if ctx.Err() != nil {
			break
		}
		scope := scopes[(start+step)%len(scopes)]
		afterRoot := ""
		if scope.name == cr.workflowInputSweepPos.Scope {
			afterRoot = cr.workflowInputSweepPos.RootID
		}
		if !cr.retireSettledInputWorkflowsInScopeAfter(ctx, scope, &report, afterRoot) {
			break
		}
		if step == len(scopes)-1 {
			cr.workflowInputSweepPos = workflowInputSweepPos{}
		} else {
			next := scopes[(start+step+1)%len(scopes)]
			cr.workflowInputSweepPos = workflowInputSweepPos{Scope: next.name}
		}
	}
	if report.Retired > 0 && cr.stderr != nil {
		fmt.Fprintf(cr.stderr, "%s: workflow input sweep: retired %d settled workflow(s)\n", cr.logPrefix, report.Retired) //nolint:errcheck // best-effort stderr
	}
	return report
}

// retireSettledInputWorkflowsInScope checks every open workflow root in scope's
// graph store whose own input convoy settles, and retires it. It is the
// no-cursor entry point used by tests and when a pass starts at a scope's head.
func (cr *CityRuntime) retireSettledInputWorkflowsInScope(ctx context.Context, scope workflowInputSweepScope, report *workflowInputSweepReport) {
	_ = cr.retireSettledInputWorkflowsInScopeAfter(ctx, scope, report, "")
}

// retireSettledInputWorkflowsInScopeAfter checks roots after afterRoot (by ID)
// and reports whether the scope was scanned completely before the budget ran
// out. All reads go through the live handles so another process's claim is
// visible, and retirement uses one guarded batch over the whole subtree.
func (cr *CityRuntime) retireSettledInputWorkflowsInScopeAfter(ctx context.Context, scope workflowInputSweepScope, report *workflowInputSweepReport, afterRoot string) bool {
	if beads.IsNilStore(scope.graph) || beads.IsNilStore(scope.work) {
		return true
	}
	graphLive := beads.HandlesFor(scope.graph).Live
	workLive := beads.HandlesFor(scope.work).Live
	roots, err := listWorkflowInputSweepRoots(graphLive)
	if err != nil {
		report.Failed++
		if cr.stderr != nil {
			fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): listing workflows: %v\n", cr.logPrefix, scope.name, err) //nolint:errcheck // best-effort stderr
		}
		return true
	}
	members := func(convoyID string) ([]beads.Bead, error) {
		return convoy.MembersVia(workLive, convoyID, true)
	}
	presentRoots := make(map[string]bool, len(roots))
	for _, root := range roots {
		presentRoots[root.ID] = true
	}
	defer func() {
		for id, scopeName := range cr.workflowInputSweepNoticed {
			if scopeName == scope.name && !presentRoots[id] {
				delete(cr.workflowInputSweepNoticed, id)
			}
		}
	}()
	for _, root := range roots {
		if root.ID <= afterRoot {
			continue
		}
		if ctx.Err() != nil {
			return false
		}
		cr.workflowInputSweepPos = workflowInputSweepPos{Scope: scope.name, RootID: root.ID}
		report.Scanned++
		verdict, err := workflowInputDoneOver(ctx, graphLive, workLive, nil, members, root, nil, nil, false)
		if err != nil {
			report.Failed++
			if cr.stderr != nil {
				fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): checking %s: %v\n", cr.logPrefix, scope.name, root.ID, err) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		if verdict.State != workflowInputComplete {
			continue
		}
		// Re-read the root and rerun the check live before retiring: a claim,
		// rework, or member change may have landed since the candidate list.
		freshRoot, err := graphLive.Get(root.ID)
		if err != nil {
			report.Failed++
			if cr.stderr != nil {
				fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): rechecking %s: %v\n", cr.logPrefix, scope.name, root.ID, err) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		if convoy.IsTerminalStatus(freshRoot.Status) || !sourceworkflow.IsWorkflowRoot(freshRoot) || workflowRootIDForInputCheck(freshRoot) != freshRoot.ID {
			continue
		}
		verdict, err = workflowInputDoneOver(ctx, graphLive, workLive, nil, members, freshRoot, nil, nil, false)
		if err != nil {
			report.Failed++
			if cr.stderr != nil {
				fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): rechecking %s: %v\n", cr.logPrefix, scope.name, root.ID, err) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		if verdict.State != workflowInputComplete {
			continue
		}
		retired, err := retireSweepWorkflowSubtree(ctx, scope.graph, root.ID, func(ctx context.Context) (bool, error) {
			recheck, err := graphLive.Get(root.ID)
			if err != nil {
				return false, fmt.Errorf("rechecking workflow root %s: %w", root.ID, err)
			}
			if convoy.IsTerminalStatus(recheck.Status) || !sourceworkflow.IsWorkflowRoot(recheck) || workflowRootIDForInputCheck(recheck) != recheck.ID {
				return false, nil
			}
			verdict, err := workflowInputDoneOver(ctx, graphLive, workLive, nil, members, recheck, nil, nil, false)
			if err != nil {
				return false, err
			}
			return verdict.State == workflowInputComplete, nil
		})
		if err != nil {
			if errors.Is(err, errWorkflowInputSweepTooLarge) {
				cr.noteWorkflowInputSweepOversized(scope.name, root.ID, err)
				continue
			}
			report.Failed++
			if cr.stderr != nil {
				fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): retiring %s: %v\n", cr.logPrefix, scope.name, root.ID, err) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		if retired {
			delete(cr.workflowInputSweepNoticed, root.ID)
			report.Retired++
		}
	}
	return true
}

// listWorkflowInputSweepRoots returns live workflow roots in graphLive that
// own an input-convoy check, sorting them by ID for the budget cursor. It
// lists both legacy gc.kind=workflow roots and graph.v2-only roots marked by
// gc.formula_contract=graph.v2.
func listWorkflowInputSweepRoots(graphLive beads.LiveReader) ([]beads.Bead, error) {
	queries := []map[string]string{
		{beadmeta.KindMetadataKey: beadmeta.KindWorkflow},
		{beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2},
	}
	seen := make(map[string]bool)
	var roots []beads.Bead
	for _, metadata := range queries {
		rows, err := graphLive.List(beads.ListQuery{Metadata: metadata, TierMode: beads.TierBoth})
		if err != nil {
			return nil, err
		}
		for _, root := range rows {
			if seen[root.ID] || convoy.IsTerminalStatus(root.Status) || !sourceworkflow.IsWorkflowRoot(root) {
				continue
			}
			if workflowRootIDForInputCheck(root) != root.ID {
				continue
			}
			seen[root.ID] = true
			roots = append(roots, root)
		}
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].ID < roots[j].ID })
	return roots, nil
}

// noteWorkflowInputSweepOversized logs an oversized subtree once per root so a
// pass neither fails on it every minute nor hides the limit.
func (cr *CityRuntime) noteWorkflowInputSweepOversized(scopeName, rootID string, err error) {
	if cr.workflowInputSweepNoticed == nil {
		cr.workflowInputSweepNoticed = make(map[string]string)
	}
	if _, noticed := cr.workflowInputSweepNoticed[rootID]; noticed {
		return
	}
	cr.workflowInputSweepNoticed[rootID] = scopeName
	if cr.stderr != nil {
		fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): skipping %s until a claim retires it: %v\n", cr.logPrefix, scopeName, rootID, err) //nolint:errcheck // best-effort stderr
	}
}

// retireSweepWorkflowSubtree retires rootID and its non-terminal steps only
// when every step is unowned and not in_progress and the root has no assignee
// (an unassigned in_progress root is the idle graph.v2 launch state). It runs
// verify, which rechecks the root and input members live, immediately before
// applying one guarded batch at each row's live revision. A claim or ownership
// change landing before the batch refuses the whole batch, so no step is
// closed on its own while the root stays open. A store that cannot apply
// guarded batches leaves the subtree open.
func retireSweepWorkflowSubtree(ctx context.Context, graph beads.GraphStore, rootID string, verify func(context.Context) (bool, error)) (bool, error) {
	live := beads.HandlesFor(graph).Live
	batcher, ok := beads.GuardedBatcherFor(graph)
	if !ok {
		return false, nil
	}
	steps, err := live.List(beads.ListQuery{
		Metadata:      map[string]string{beadmeta.RootBeadIDMetadataKey: rootID},
		IncludeClosed: true,
		TierMode:      beads.TierBoth,
	})
	if err != nil {
		return false, fmt.Errorf("listing steps of %s: %w", rootID, err)
	}
	toClose := make([]beads.Bead, 0, len(steps)+1)
	for _, step := range steps {
		if step.ID == "" || step.ID == rootID || convoy.IsTerminalStatus(step.Status) {
			continue
		}
		if strings.TrimSpace(step.Assignee) != "" || strings.TrimSpace(step.Status) == "in_progress" {
			return false, nil
		}
		toClose = append(toClose, step)
	}
	root, err := live.Get(rootID)
	if err != nil {
		return false, fmt.Errorf("rechecking workflow root %s: %w", rootID, err)
	}
	if convoy.IsTerminalStatus(root.Status) {
		return false, nil
	}
	// A graph.v2 launch promotes its root to in_progress with no assignee, so
	// an unassigned in_progress root is still idle; only a live root owner
	// blocks retirement.
	if strings.TrimSpace(root.Assignee) != "" {
		return false, nil
	}
	toClose = append(toClose, root)
	if verify != nil {
		settled, err := verify(ctx)
		if err != nil {
			return false, err
		}
		if !settled {
			return false, nil
		}
	}
	if len(toClose) > beads.MaxGuardedItems {
		return false, fmt.Errorf("%w: %s has %d open beads, limit %d", errWorkflowInputSweepTooLarge, rootID, len(toClose), beads.MaxGuardedItems)
	}
	metadata := skipDoneWorkflowMetadata()
	metadata["close_reason"] = workflowInputSweepReason
	closedStatus := "closed"
	items := make([]beads.GuardedItem, 0, len(toClose))
	for _, bead := range toClose {
		revision := bead.Revision
		items = append(items, beads.GuardedItem{Update: &beads.GuardedUpdate{
			ID:               bead.ID,
			ExpectedRevision: &revision,
			Opts: beads.UpdateOpts{
				Status:   &closedStatus,
				Metadata: maps.Clone(metadata),
			},
		}})
	}
	_, err = batcher.ApplyGuarded(ctx, beads.GuardedBatch{
		Reason: "workflow input sweep: retire " + rootID,
		Items:  items,
	})
	if err != nil {
		if beads.IsPreconditionFailed(err) || errors.Is(err, beads.ErrNotFound) || errors.Is(err, beads.ErrGuardedBatchUnsupported) {
			return false, nil
		}
		return false, fmt.Errorf("conditional close of workflow %s: %w", rootID, err)
	}
	return true, nil
}

// workflowInputSweepScopes lists the city scope first, then each non-suspended
// rig scope whose graph/work store pair is not already queued. A shared graph
// paired with a different rig work store is kept: its roots' input convoys can
// live in that rig's work store.
func (cr *CityRuntime) workflowInputSweepScopes() []workflowInputSweepScope {
	stores := cr.cityStores()
	scopes := []workflowInputSweepScope{{
		name:  "city",
		graph: stores.Graph(),
		work:  stores.Work(),
	}}
	for _, rig := range stores.Rigs() {
		if cr.cs != nil && cr.cs.rigSuspended(rig.Name) {
			continue
		}
		graph, ok := stores.GraphFor(storeref.RigRef(rig.Name))
		if !ok {
			continue
		}
		duplicate := false
		for _, queued := range scopes {
			if beads.SameStore(graph, queued.graph) && beads.SameStore(rig.Work, queued.work) {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		scopes = append(scopes, workflowInputSweepScope{name: rig.Name, graph: graph, work: rig.Work})
	}
	return scopes
}
