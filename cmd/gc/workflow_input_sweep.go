package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync/atomic"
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
// whole subtree with guarded writes at the live revisions it checked, guarding
// every non-terminal input member row too, so a claim landing before the close
// refuses the write instead of producing a half-closed workflow. When graph
// and work are separate stores the member guard and graph close cannot be one
// transaction: members are checked again immediately before the graph batch,
// but a work-store claim landing inside that final cross-store window can
// still win. A store without guarded batches is left open. It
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
// visible, and retirement guards the whole subtree and its live input member
// rows.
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
	// Steps carrying a hold this sweep mirrored, by workflow root. A failed
	// read leaves them held until a later pass.
	mirrored := map[string][]beads.Bead{}
	rows, err := graphLive.List(beads.ListQuery{Metadata: map[string]string{beadmeta.InputHoldMetadataKey: "true"}, TierMode: beads.TierBoth})
	if err != nil {
		report.Failed++
		if cr.stderr != nil {
			fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): listing held steps: %v\n", cr.logPrefix, scope.name, err) //nolint:errcheck // best-effort stderr
		}
	}
	for _, step := range rows {
		rootID := step.Metadata[beadmeta.RootBeadIDMetadataKey]
		mirrored[rootID] = append(mirrored[rootID], step)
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
		// Only a successful check moves a hold: a failed one leaves the steps
		// as they are.
		if err := mirrorWorkflowInputHold(scope.graph, graphLive, root.ID, verdict.State == workflowInputHeld, mirrored[root.ID]); err != nil {
			report.Failed++
			if cr.stderr != nil {
				fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): holding steps of %s: %v\n", cr.logPrefix, scope.name, root.ID, err) //nolint:errcheck // best-effort stderr
			}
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
		retired, err := retireSweepWorkflowSubtree(ctx, scope.graph, scope.work, root.ID, func(ctx context.Context) (bool, []beads.Bead, error) {
			recheck, err := graphLive.Get(root.ID)
			if err != nil {
				return false, nil, fmt.Errorf("rechecking workflow root %s: %w", root.ID, err)
			}
			if convoy.IsTerminalStatus(recheck.Status) || !sourceworkflow.IsWorkflowRoot(recheck) || workflowRootIDForInputCheck(recheck) != recheck.ID {
				return false, nil, nil
			}
			convoyID := strings.TrimSpace(recheck.Metadata[beadmeta.InputConvoyIDMetadataKey])
			if convoyID == "" {
				return false, nil, nil
			}
			tracked, err := members(convoyID)
			if err != nil {
				return false, nil, fmt.Errorf("listing input convoy %s members: %w", convoyID, err)
			}
			verdict, err := workflowInputDoneOver(ctx, graphLive, workLive, nil, members, recheck, nil, nil, false)
			if err != nil {
				return false, nil, err
			}
			return verdict.State == workflowInputComplete, tracked, nil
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

// mirrorWorkflowInputHold carries a hold on rootID's tracked input onto its
// open steps, and takes it off again when the input's hold lifts (gc-snsf.365).
// The claim-time check already refuses such a step; the label is what also
// takes it out of the ready queue's claim window and the controller's demand,
// so held steps neither starve the work queued behind them nor wake seats. A
// step already on a hold is left alone, and only mirrored holds are removed.
func mirrorWorkflowInputHold(graph beads.GraphStore, live beads.LiveReader, rootID string, held bool, mirrored []beads.Bead) error {
	if !held {
		for _, step := range mirrored {
			if err := graph.Update(step.ID, beads.UpdateOpts{
				RemoveLabels: []string{beadmeta.HoldExternalLabel},
				Metadata:     map[string]string{beadmeta.InputHoldMetadataKey: ""},
			}); err != nil {
				return fmt.Errorf("releasing step %s: %w", step.ID, err)
			}
		}
		return nil
	}
	steps, err := live.List(beads.ListQuery{Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: rootID}, TierMode: beads.TierBoth})
	if err != nil {
		return fmt.Errorf("listing steps: %w", err)
	}
	for _, step := range steps {
		if step.Status != "open" || beadmeta.HasHoldLabel(step.Labels) {
			continue
		}
		if err := graph.Update(step.ID, beads.UpdateOpts{
			Labels:   []string{beadmeta.HoldExternalLabel},
			Metadata: map[string]string{beadmeta.InputHoldMetadataKey: "true"},
		}); err != nil {
			return fmt.Errorf("holding step %s: %w", step.ID, err)
		}
	}
	return nil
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
// the guarded writes. The closed root and steps carry their live
// ExpectedRevision, and every non-terminal input member receives a guarded
// metadata touch at its live ExpectedRevision (a fresh guard value in
// gc.input_sweep_touch, leaving status untouched so normalized SourceStatus and
// IndefinitelyDeferred survive): in the same batch when graph and work share a
// store, otherwise in a member batch on the work store before the graph batch.
// On one store a claim or ownership change landing before the batch refuses it
// all. On separate stores, a work-store claim or rework landing after the live
// re-verify and before the graph batch can still win the documented
// cross-store window; earlier races refuse the batch and leave the subtree
// open. A store that cannot apply guarded batches leaves the subtree open.
func retireSweepWorkflowSubtree(ctx context.Context, graph beads.GraphStore, work beads.WorkStore, rootID string, verify func(context.Context) (bool, []beads.Bead, error)) (bool, error) {
	live := beads.HandlesFor(graph).Live
	graphBatcher, ok := beads.GuardedBatcherFor(graph)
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
	var members []beads.Bead
	if verify != nil {
		settled, verifiedMembers, err := verify(ctx)
		if err != nil {
			return false, err
		}
		if !settled {
			return false, nil
		}
		members = verifiedMembers
	}
	metadata := skipDoneWorkflowMetadata()
	metadata["close_reason"] = workflowInputSweepReason
	closedStatus := "closed"
	closeItems := make([]beads.GuardedItem, 0, len(toClose))
	for _, bead := range toClose {
		revision := bead.Revision
		closeItems = append(closeItems, beads.GuardedItem{Update: &beads.GuardedUpdate{
			ID:               bead.ID,
			ExpectedRevision: &revision,
			Opts: beads.UpdateOpts{
				Status:   &closedStatus,
				Metadata: maps.Clone(metadata),
			},
		}})
	}
	memberItems := make([]beads.GuardedItem, 0, len(members))
	for _, member := range members {
		if member.ID == "" || convoy.IsTerminalStatus(member.Status) {
			continue
		}
		revision := member.Revision
		// A fresh metadata value is a real content change on every store, so
		// the guarded touch advances the revision (a same-value write may leave
		// it unchanged on bd-backed stores). It leaves status untouched, so bd's
		// normalized SourceStatus and IndefinitelyDeferred state survive.
		memberItems = append(memberItems, beads.GuardedItem{Update: &beads.GuardedUpdate{
			ID:               member.ID,
			ExpectedRevision: &revision,
			Opts: beads.UpdateOpts{Metadata: map[string]string{
				beadmeta.InputSweepTouchMetadataKey: workflowInputSweepTouchValue(),
			}},
		}})
	}
	if beads.SameStore(graph, work) {
		if total := len(memberItems) + len(closeItems); total > beads.MaxGuardedItems {
			return false, fmt.Errorf("%w: %s needs %d guarded rows, limit %d", errWorkflowInputSweepTooLarge, rootID, total, beads.MaxGuardedItems)
		}
		items := append(append(make([]beads.GuardedItem, 0, len(memberItems)+len(closeItems)), memberItems...), closeItems...)
		applied, err := applySweepGuardedBatch(ctx, graphBatcher, "workflow input sweep: retire "+rootID, items, rootID)
		if err != nil {
			return false, err
		}
		return applied, nil
	}
	if len(closeItems) > beads.MaxGuardedItems || len(memberItems) > beads.MaxGuardedItems {
		return false, fmt.Errorf("%w: %s has %d steps and %d members, limit %d per batch", errWorkflowInputSweepTooLarge, rootID, len(closeItems), len(memberItems), beads.MaxGuardedItems)
	}
	if len(memberItems) > 0 {
		workBatcher, ok := beads.GuardedBatcherFor(work)
		if !ok {
			return false, nil
		}
		applied, err := applySweepGuardedBatch(ctx, workBatcher, "workflow input sweep: guard members for "+rootID, memberItems, rootID)
		if err != nil || !applied {
			return false, err
		}
	}
	// Separate stores cannot share one transaction. Re-check the live members
	// immediately before the graph close, after the member batch, so a member
	// change that lands between the two batches refuses the close. This check
	// is not atomic with the graph batch: a work-store claim or rework landing
	// after verify returns and before the graph batch commits can still win
	// that cross-store window, because the graph batch guards only graph rows.
	if verify != nil {
		settled, _, err := verify(ctx)
		if err != nil {
			return false, err
		}
		if !settled {
			return false, nil
		}
	}
	applied, err := applySweepGuardedBatch(ctx, graphBatcher, "workflow input sweep: retire "+rootID, closeItems, rootID)
	if err != nil {
		return false, err
	}
	return applied, nil
}

var workflowInputSweepTouchSeq atomic.Int64

// workflowInputSweepTouchValue mints a fresh guard value for one member touch,
// so two sweeps or retries never write the same metadata content.
func workflowInputSweepTouchValue() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), workflowInputSweepTouchSeq.Add(1))
}

// applySweepGuardedBatch applies one guarded batch and reports whether it
// committed. A precondition miss, a missing row or an unsupported store is a
// lost race: the caller leaves the workflow open rather than reporting a
// failure.
func applySweepGuardedBatch(ctx context.Context, batcher beads.GuardedBatcher, reason string, items []beads.GuardedItem, rootID string) (bool, error) {
	if _, err := batcher.ApplyGuarded(ctx, beads.GuardedBatch{Reason: reason, Items: items}); err != nil {
		if beads.IsPreconditionFailed(err) || errors.Is(err, beads.ErrNotFound) || errors.Is(err, beads.ErrGuardedBatchUnsupported) {
			return false, nil
		}
		return false, fmt.Errorf("conditional update of workflow %s: %w", rootID, err)
	}
	return true, nil
}

// workflowInputSweepScopes lists the city scope first, then each non-suspended
// rig scope whose graph/work store pair is not already queued. The city scope
// is named city and rig scopes are prefixed rig:, so a rig named city cannot
// collide with the city scope's cursor or notice keys. A shared graph paired
// with a different rig work store is kept: its roots' input convoys can live
// in that rig's work store.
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
		scopes = append(scopes, workflowInputSweepScope{name: "rig:" + rig.Name, graph: graph, work: rig.Work})
	}
	return scopes
}
