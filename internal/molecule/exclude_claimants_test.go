package molecule

import (
	"context"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/formula"
)

// excludeClaimantsRecipe is a root and two steps; the second step declares an
// exclusion of its own, which the work bead's must join rather than replace.
func excludeClaimantsRecipe() *formula.Recipe {
	return &formula.Recipe{
		Name: "wf",
		Steps: []formula.RecipeStep{
			{ID: "wf", Title: "Workflow", Type: "task", IsRoot: true, Metadata: map[string]string{"gc.kind": "workflow"}},
			{ID: "wf.work", Title: "Work", Type: "task"},
			{ID: "wf.close", Title: "Close", Type: "task", Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "seat-own, author"}},
		},
		Deps: []formula.RecipeDep{
			{StepID: "wf.work", DependsOnID: "wf", Type: "parent-child"},
			{StepID: "wf.close", DependsOnID: "wf", Type: "parent-child"},
		},
	}
}

// Options.ExcludeClaimants reaches every step at creation, in both create
// paths, so no step is ever visible to the pool without it, and never the
// root, which nothing claims.
func TestInstantiateExcludeClaimantsStampsEveryStep(t *testing.T) {
	want := map[string]string{
		"wf":       "",
		"wf.work":  "author,reviewer",
		"wf.close": "seat-own,author,reviewer",
	}
	for _, graphApply := range []bool{false, true} {
		withGraphApply(t, graphApply)
		store := &graphApplySpyStore{MemStore: beads.NewMemStore()}
		excluded := []string{"author", " reviewer ", ""}
		result, err := Instantiate(context.Background(), beadstest.GraphMolecule(store), excludeClaimantsRecipe(), Options{ExcludeClaimants: excluded})
		if err != nil {
			t.Fatalf("graphApply=%v Instantiate: %v", graphApply, err)
		}
		got := map[string]string{}
		if graphApply {
			if store.plan == nil {
				t.Fatal("ApplyGraphPlan was not called")
			}
			for _, node := range store.plan.Nodes {
				got[node.Key] = node.Metadata[beadmeta.ExcludeClaimantsMetadataKey]
			}
		} else {
			for step := range want {
				bead, err := store.Get(result.IDMapping[step])
				if err != nil {
					t.Fatalf("get %s: %v", step, err)
				}
				got[step] = bead.Metadata[beadmeta.ExcludeClaimantsMetadataKey]
			}
		}
		for step, value := range want {
			if got[step] != value {
				t.Errorf("graphApply=%v %s %s = %q, want %q", graphApply, step, beadmeta.ExcludeClaimantsMetadataKey, got[step], value)
			}
		}
		if len(excluded) != 3 || excluded[1] != " reviewer " {
			t.Fatalf("Instantiate mutated the caller's ExcludeClaimants: %q", excluded)
		}
	}
}

// Without ExcludeClaimants a step keeps exactly the exclusion it declares.
func TestInstantiateWithoutExcludeClaimantsKeepsStepExclusions(t *testing.T) {
	withGraphApply(t, false)
	store := beads.NewMemStore()
	result, err := Instantiate(context.Background(), beadstest.GraphMolecule(store), excludeClaimantsRecipe(), Options{})
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	for step, want := range map[string]string{"wf.work": "", "wf.close": "seat-own, author"} {
		bead, err := store.Get(result.IDMapping[step])
		if err != nil {
			t.Fatalf("get %s: %v", step, err)
		}
		if got := bead.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != want {
			t.Errorf("%s %s = %q, want %q", step, beadmeta.ExcludeClaimantsMetadataKey, got, want)
		}
	}
}
