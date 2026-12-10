package sling

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// A graph.v2 formula attached to a work bead pours its steps with the work
// bead's gc.exclude_claimants, so the step a seat claims excludes the same
// identities the work bead does. Without it the pool handed the author of a
// pull request the closer step of that pull request's own review bead.
func TestSlingGraphV2CopiesWorkBeadExclusionsOntoSteps(t *testing.T) {
	for _, split := range []bool{false, true} {
		name := "single-store"
		if split {
			name = "split"
		}
		t.Run(name, func(t *testing.T) {
			cfg := graphV2SlingTestConfig(t, writeInitiatorGraphV2Formula(t))
			deps := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
			graph := beads.Store(deps.GraphStore)
			if split {
				deps, _, graph = splitSlingDeps(t, cfg)
			}
			deps.CityPath = t.TempDir()
			excluded, err := deps.Store.Create(beads.Bead{Title: "closer", Type: "task", Status: "open",
				Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "author-session, other-author"}})
			if err != nil {
				t.Fatal(err)
			}
			plain, err := deps.Store.Create(beads.Bead{Title: "work", Type: "task", Status: "open"})
			if err != nil {
				t.Fatal(err)
			}

			for src, want := range map[string]string{excluded.ID: "author-session,other-author", plain.ID: ""} {
				res, err := DoSling(SlingOpts{Target: slingWorker(), BeadOrFormula: src, OnFormula: "graph-work"}, deps, deps.Store)
				if err != nil {
					t.Fatalf("DoSling --on graph.v2 %s: %v", src, err)
				}
				if res.WorkflowID == "" {
					t.Fatalf("%s: WorkflowID empty, want a graph.v2 root", src)
				}
				step := stepBead(t, graph, res.WorkflowID)
				if got := step.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != want {
					t.Errorf("%s: step %s %s = %q, want %q", src, step.ID, beadmeta.ExcludeClaimantsMetadataKey, got, want)
				}
			}
		})
	}
}
