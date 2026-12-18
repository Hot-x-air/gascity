package main

import (
	"context"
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
// settled roots with the same skipped disposition. It never purges input
// (prove is nil) and leaves genuinely waiting or live-owned work alone.
const (
	workflowInputSweepInterval = time.Minute
	workflowInputSweepBudget   = 60 * time.Second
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
// city scope, or a non-suspended rig scope whose graph store is its own.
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
// graph store whose own input convoy settles, and retires it.
func (cr *CityRuntime) retireSettledInputWorkflowsInScope(ctx context.Context, scope workflowInputSweepScope, report *workflowInputSweepReport) {
	if beads.IsNilStore(scope.graph) || beads.IsNilStore(scope.work) {
		return
	}
	roots, err := scope.graph.List(beads.ListQuery{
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
		return convoy.MembersIn(convoy.MemberClasses{Convoy: scope.work}, convoyID, true)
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
		verdict, err := workflowInputDoneOver(ctx, scope.graph, scope.work, nil, members, root, nil, nil)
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
		// Re-read the root and subtree fresh before retiring: a claim or
		// rework may have landed since the candidate list. A step owned by a
		// live (or unverifiable) seat keeps its workflow open.
		freshRoot, err := scope.graph.Get(root.ID)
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
		verdict, err = workflowInputDoneOver(ctx, scope.graph, scope.work, nil, members, freshRoot, nil, nil)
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
		idle, err := workflowInputSubtreeIdle(scope.graph, root.ID)
		if err != nil {
			report.Failed++
			if cr.stderr != nil {
				fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): checking owners of %s: %v\n", cr.logPrefix, scope.name, root.ID, err) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		if !idle {
			continue
		}
		if err := retireWorkflowSubtree(ctx, scope.graph, root.ID, skipDoneWorkflowMetadata()); err != nil {
			report.Failed++
			if cr.stderr != nil {
				fmt.Fprintf(cr.stderr, "%s: workflow input sweep (%s): retiring %s: %v\n", cr.logPrefix, scope.name, root.ID, err) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		report.Retired++
	}
}

// workflowInputSubtreeIdle reports whether every non-terminal step of rootID
// is unowned and not in_progress. The sweep must not close a step a live seat
// is still running; an in_progress step cannot be verified dead here, so it
// keeps the workflow open.
func workflowInputSubtreeIdle(graph workflowInputGraphReader, rootID string) (bool, error) {
	steps, err := graph.List(beads.ListQuery{
		Metadata:      map[string]string{beadmeta.RootBeadIDMetadataKey: rootID},
		IncludeClosed: true,
		TierMode:      beads.TierBoth,
	})
	if err != nil {
		return false, fmt.Errorf("listing steps of %s: %w", rootID, err)
	}
	for _, step := range steps {
		if convoy.IsTerminalStatus(step.Status) {
			continue
		}
		if strings.TrimSpace(step.Assignee) != "" || strings.TrimSpace(step.Status) == "in_progress" {
			return false, nil
		}
	}
	return true, nil
}

// workflowInputSweepScopes lists the city scope first, then each non-suspended
// rig whose graph store is not the same graph/work pair already queued.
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
