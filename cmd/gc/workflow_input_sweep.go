package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/convoy"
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
// goroutine, checks the same predicate the claim path uses
// (workflowInputMembersSettled, through workflowInputDoneOver), and retires
// settled roots with the same skipped disposition. It reads live and closes
// conditionally so a claim landing between the check and the close is not
// closed out from under a live seat. It never purges input (prove is nil) and
// leaves genuinely waiting or live-owned work alone.
const (
	workflowInputSweepInterval = time.Minute
	workflowInputSweepBudget   = 60 * time.Second
	workflowInputSweepReason   = "workflow input sweep: input convoy work already settled; nothing to do"
)

// workflowInputSweepReport is one sweep pass's totals.
type workflowInputSweepReport struct {
	Scanned int
	Retired int
	Failed  int
}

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
// city scope, or a non-suspended rig scope whose graph store is not already
// queued.
type workflowInputSweepScope struct {
	name  string
	graph beads.GraphStore
	work  beads.WorkStore
}

// retireSettledInputWorkflows runs one pick-up pass. It reads nothing while
// the city is quiescent, bounds the pass by workflowInputSweepBudget, and skips
// a suspended rig's store.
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

	for _, scope := range cr.workflowInputSweepScopes() {
		if ctx.Err() != nil {
			break
		}
		cr.retireSettledInputWorkflowsInScope(ctx, scope, &report)
	}
	if report.Retired > 0 && cr.stderr != nil {
		fmt.Fprintf(cr.stderr, "%s: workflow input sweep: retired %d settled workflow(s)\n", cr.logPrefix, report.Retired) //nolint:errcheck // best-effort stderr
	}
	return report
}

// retireSettledInputWorkflowsInScope checks every open workflow root in scope's
// graph store whose own input convoy settles, and retires it. All reads go
// through the live handles so another process's claim is visible, and the
// retirement closes each bead conditionally at the revision it checked.
func (cr *CityRuntime) retireSettledInputWorkflowsInScope(ctx context.Context, scope workflowInputSweepScope, report *workflowInputSweepReport) {
	if beads.IsNilStore(scope.graph) || beads.IsNilStore(scope.work) {
		return
	}
	graphLive := beads.HandlesFor(scope.graph).Live
	workLive := beads.HandlesFor(scope.work).Live
	roots, err := graphLive.List(beads.ListQuery{
		Metadata: map[string]string{beadmeta.KindMetadataKey: beadmeta.KindWorkflow},
		TierMode: beads.TierBoth,
	})
	if err != nil {
		report.Failed++
		if cr.stderr != nil {
			fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): listing workflows: %v\n", cr.logPrefix, scope.name, err) //nolint:errcheck // best-effort stderr
		}
		return
	}
	members := func(convoyID string) ([]beads.Bead, error) {
		return convoy.MembersVia(workLive, convoyID, true)
	}
	for _, root := range roots {
		if ctx.Err() != nil {
			return
		}
		if convoy.IsTerminalStatus(root.Status) {
			continue
		}
		if workflowRootIDForInputCheck(root) != root.ID {
			continue
		}
		report.Scanned++
		verdict, err := workflowInputDoneOver(ctx, graphLive, workLive, nil, members, root, nil, nil)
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
		if convoy.IsTerminalStatus(freshRoot.Status) || workflowRootIDForInputCheck(freshRoot) != freshRoot.ID {
			continue
		}
		verdict, err = workflowInputDoneOver(ctx, graphLive, workLive, nil, members, freshRoot, nil, nil)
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
		retired, err := retireSweepWorkflowSubtree(ctx, scope.graph, root.ID)
		if err != nil {
			report.Failed++
			if cr.stderr != nil {
				fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): retiring %s: %v\n", cr.logPrefix, scope.name, root.ID, err) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		if retired {
			report.Retired++
		}
	}
}

// retireSweepWorkflowSubtree retires rootID and its non-terminal steps only
// when every one is still unowned and not in_progress, closing each with a
// conditional write at the revision checked. It returns false when a step or
// the root moved before the close.
func retireSweepWorkflowSubtree(ctx context.Context, graph beads.GraphStore, rootID string) (bool, error) {
	live := beads.HandlesFor(graph).Live
	steps, err := live.List(beads.ListQuery{
		Metadata:      map[string]string{beadmeta.RootBeadIDMetadataKey: rootID},
		IncludeClosed: true,
		TierMode:      beads.TierBoth,
	})
	if err != nil {
		return false, fmt.Errorf("listing steps of %s: %w", rootID, err)
	}
	ids := []string{}
	for _, step := range steps {
		if step.ID == "" || step.ID == rootID || convoy.IsTerminalStatus(step.Status) {
			continue
		}
		if strings.TrimSpace(step.Assignee) != "" || strings.TrimSpace(step.Status) == "in_progress" {
			return false, nil
		}
		ids = append(ids, step.ID)
	}
	root, err := live.Get(rootID)
	if err != nil {
		return false, fmt.Errorf("rechecking workflow root %s: %w", rootID, err)
	}
	if convoy.IsTerminalStatus(root.Status) {
		return false, nil
	}
	if strings.TrimSpace(root.Assignee) != "" || strings.TrimSpace(root.Status) == "in_progress" {
		return false, nil
	}
	ids = append(ids, rootID)
	metadata := skipDoneWorkflowMetadata()
	metadata["close_reason"] = workflowInputSweepReason
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("retiring workflow %s: %w", rootID, err)
		}
		ok, err := closeSweepBeadIfIdle(graph, live, id, metadata)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// closeSweepBeadIfIdle live-reads id and closes it only while it is still
// non-terminal, unassigned and not in_progress, using the store's conditional
// writer at that revision. A moved row or an un-fenceable store leaves it open.
func closeSweepBeadIfIdle(graph beads.GraphStore, live beads.LiveReader, id string, metadata map[string]string) (bool, error) {
	fresh, err := live.Get(id)
	if err != nil {
		if errors.Is(err, beads.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("live reading %s: %w", id, err)
	}
	if convoy.IsTerminalStatus(fresh.Status) {
		return false, nil
	}
	if strings.TrimSpace(fresh.Assignee) != "" || strings.TrimSpace(fresh.Status) == "in_progress" {
		return false, nil
	}
	writer, _, err := beads.ResolveConditionalWriter(graph)
	if err != nil {
		return false, fmt.Errorf("resolving conditional writer for %s: %w", id, err)
	}
	if writer == nil {
		// No fenced close is available on this store configuration: re-read
		// live once more, then close this one bead only while it is still idle.
		fresh, err = live.Get(id)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				return false, nil
			}
			return false, fmt.Errorf("live reading %s: %w", id, err)
		}
		if convoy.IsTerminalStatus(fresh.Status) ||
			strings.TrimSpace(fresh.Assignee) != "" || strings.TrimSpace(fresh.Status) == "in_progress" {
			return false, nil
		}
		if _, err := graph.CloseAll([]string{id}, metadata); err != nil {
			return false, fmt.Errorf("closing %s: %w", id, err)
		}
		return true, nil
	}
	if closer, ok := beads.AtomicConditionalCloserFor(graph); ok {
		if _, err := closer.CloseWithMetadataIfMatch(id, fresh.Revision, metadata); err != nil {
			if beads.IsPreconditionFailed(err) {
				return false, nil
			}
			return false, fmt.Errorf("closing %s: %w", id, err)
		}
		return true, nil
	}
	if err := writer.CloseIfMatch(id, fresh.Revision); err != nil {
		if beads.IsPreconditionFailed(err) {
			return false, nil
		}
		return false, fmt.Errorf("closing %s: %w", id, err)
	}
	for key, value := range metadata {
		if err := graph.SetMetadata(id, key, value); err != nil {
			return false, fmt.Errorf("stamping %s on %s: %w", key, id, err)
		}
	}
	return true, nil
}

// workflowInputSweepScopes lists the city scope first, then each non-suspended
// rig whose graph store is not already queued. The graph store decides the
// roots listed, so a rig sharing the city graph does not re-list every root.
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
			if beads.SameStore(graph, queued.graph) {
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
