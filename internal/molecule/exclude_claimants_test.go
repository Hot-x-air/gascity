package molecule

import (
	"context"
	"maps"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/formula"
)

// excludeClaimantsRecipe is a graph workflow root and two steps; the second
// declares an exclusion of its own, which a pour's list joins, not replaces.
func excludeClaimantsRecipe() *formula.Recipe {
	recipe := makeWorkflowRecipe("wf", "work", "close")
	recipe.Steps[2].Metadata = map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "seat-own, author"}
	return recipe
}

func requireExcluded(t *testing.T, store beads.Store, idMapping, want map[string]string) {
	t.Helper()
	for step, value := range want {
		bead, err := store.Get(idMapping[step])
		if err != nil {
			t.Fatalf("get %s: %v", step, err)
		}
		if got := bead.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != value {
			t.Errorf("%s %s = %q, want %q", step, beadmeta.ExcludeClaimantsMetadataKey, got, value)
		}
	}
}

// Every step carries the list from its creation on, in both create paths, so
// none is ever visible to a pool without it. The root is not claimable.
func TestInstantiateStampsExcludedClaimantsOnEveryStep(t *testing.T) {
	want := map[string]string{
		"wf":       "",
		"wf.work":  "author,reviewer",
		"wf.close": "seat-own,author,reviewer",
	}
	opts := Options{ExcludeClaimants: []string{"author", " reviewer ", ""}}

	t.Run("per bead", func(t *testing.T) {
		withGraphApply(t, false)
		store := beads.NewMemStore()
		recipe := excludeClaimantsRecipe()
		result, err := Instantiate(context.Background(), beadstest.GraphMolecule(store), recipe, opts)
		if err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		requireExcluded(t, store, result.IDMapping, want)
		if got := recipe.Steps[1].Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != "" {
			t.Errorf("Instantiate stamped the caller's recipe: %q", got)
		}
	})
	t.Run("graph apply", func(t *testing.T) {
		withGraphApply(t, true)
		store := &graphApplySpyStore{MemStore: beads.NewMemStore()}
		if _, err := Instantiate(context.Background(), beadstest.GraphMolecule(store), excludeClaimantsRecipe(), opts); err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		if store.plan == nil || len(store.plan.Nodes) != len(want) {
			t.Fatalf("plan = %+v, want %d nodes", store.plan, len(want))
		}
		for _, node := range store.plan.Nodes {
			if got := node.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != want[node.Key] {
				t.Errorf("%s %s = %q, want %q", node.Key, beadmeta.ExcludeClaimantsMetadataKey, got, want[node.Key])
			}
		}
	})
	t.Run("without the option", func(t *testing.T) {
		withGraphApply(t, false)
		store := beads.NewMemStore()
		result, err := Instantiate(context.Background(), beadstest.GraphMolecule(store), excludeClaimantsRecipe(), Options{})
		if err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		requireExcluded(t, store, result.IDMapping, map[string]string{"wf": "", "wf.work": "", "wf.close": "seat-own, author"})
	})
}

// A root-only recipe creates the root alone, and a pool claims it.
func TestInstantiateStampsExcludedClaimantsOnARootOnlyWorkflow(t *testing.T) {
	recipe := func() *formula.Recipe {
		recipe := excludeClaimantsRecipe()
		recipe.RootOnly = true
		return recipe
	}
	opts := Options{ExcludeClaimants: []string{"author"}, MemberExcludeClaimants: []string{"member"}}

	t.Run("per bead", func(t *testing.T) {
		withGraphApply(t, false)
		store := beads.NewMemStore()
		result, err := Instantiate(context.Background(), beadstest.GraphMolecule(store), recipe(), opts)
		if err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		requireExcluded(t, store, result.IDMapping, map[string]string{"wf": "author,member"})
	})
	t.Run("graph apply", func(t *testing.T) {
		withGraphApply(t, true)
		store := &graphApplySpyStore{MemStore: beads.NewMemStore()}
		if _, err := Instantiate(context.Background(), beadstest.GraphMolecule(store), recipe(), opts); err != nil {
			t.Fatalf("Instantiate: %v", err)
		}
		if store.plan == nil || len(store.plan.Nodes) != 1 {
			t.Fatalf("plan = %+v, want the root alone", store.plan)
		}
		if got := store.plan.Nodes[0].Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != "author,member" {
			t.Errorf("root %s = %q, want author,member", beadmeta.ExcludeClaimantsMetadataKey, got)
		}
	})
}

func TestInstantiateFragmentStampsExcludedClaimants(t *testing.T) {
	withGraphApply(t, false)
	store := beads.NewMemStore()
	root := setupWorkflow(t, store)
	fragment := &formula.FragmentRecipe{Name: "frag", Steps: []formula.RecipeStep{{ID: "frag.a", Title: "A", Type: "task"}, {ID: "frag.b", Title: "B", Type: "task"}}}
	result, err := InstantiateFragment(context.Background(), beadstest.GraphMolecule(store), fragment, FragmentOptions{RootID: root.ID, ExcludeClaimants: []string{"author"}})
	if err != nil {
		t.Fatalf("InstantiateFragment: %v", err)
	}
	requireExcluded(t, store, result.IDMapping, map[string]string{"frag.a": "author", "frag.b": "author"})
}

// Attach carries the attach bead's list onto the whole sub-DAG, root included:
// a simple retry's sub-DAG root is the claimable attempt itself.
func TestAttachCarriesTheAttachBeadsExcludedClaimants(t *testing.T) {
	withGraphApply(t, false)
	store := beads.NewMemStore()
	root := setupWorkflow(t, store)
	control := setupWorkflowChild(t, store, root.ID, "control")
	if err := store.SetMetadata(control.ID, beadmeta.ExcludeClaimantsMetadataKey, "author"); err != nil {
		t.Fatal(err)
	}
	attempt := func() *formula.Recipe {
		return &formula.Recipe{
			Name: "attempt",
			Steps: []formula.RecipeStep{
				{ID: "attempt", Title: "Attempt", Type: "task", IsRoot: true},
				{ID: "attempt.child", Title: "Child", Type: "task", Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "seat-own"}},
			},
			Deps: []formula.RecipeDep{{StepID: "attempt.child", DependsOnID: "attempt", Type: "parent-child"}},
		}
	}
	want := map[string]string{"attempt": "author,extra", "attempt.child": "seat-own,author,extra"}
	opts := AttachOptions{IdempotencyKey: "attempt:2", ExcludeClaimants: []string{"extra"}}
	first, err := Attach(context.Background(), beadstest.GraphMolecule(store), attempt(), control.ID, opts)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	requireExcluded(t, store, first.IDMapping, want)

	// The duplicate returns the existing sub-DAG and restamps nothing.
	if err := store.SetMetadata(control.ID, beadmeta.ExcludeClaimantsMetadataKey, "author,later"); err != nil {
		t.Fatal(err)
	}
	second, err := Attach(context.Background(), beadstest.GraphMolecule(store), attempt(), control.ID, opts)
	if err != nil {
		t.Fatalf("Attach (duplicate): %v", err)
	}
	if !second.Duplicate || second.RootID != first.RootID {
		t.Fatalf("second Attach = %+v, want a duplicate of %s", second, first.RootID)
	}
	requireExcluded(t, store, first.IDMapping, want)
}

// A name only a convoy member put on the attach bead stays off a drain control
// of the sub-DAG, and of a fragment poured with the same lists.
func TestLaterPoursKeepMemberExcludedClaimantsOffADrainControl(t *testing.T) {
	withGraphApply(t, false)
	store := beads.NewMemStore()
	root := setupWorkflow(t, store)
	control := setupWorkflowChild(t, store, root.ID, "control")
	if err := store.SetMetadataBatch(control.ID, map[string]string{
		beadmeta.ExcludeClaimantsMetadataKey:       "convoy,member",
		beadmeta.MemberExcludeClaimantsMetadataKey: "member",
	}); err != nil {
		t.Fatal(err)
	}
	drain := map[string]string{beadmeta.KindMetadataKey: beadmeta.KindDrain}
	check := func(idMapping map[string]string) {
		t.Helper()
		requireExcluded(t, store, idMapping, map[string]string{"sub": "convoy,member", "sub.drain": "convoy"})
		for step, want := range map[string]string{"sub": "member", "sub.drain": ""} {
			bead, err := store.Get(idMapping[step])
			if err != nil {
				t.Fatalf("get %s: %v", step, err)
			}
			if got := bead.Metadata[beadmeta.MemberExcludeClaimantsMetadataKey]; got != want {
				t.Errorf("%s %s = %q, want %q", step, beadmeta.MemberExcludeClaimantsMetadataKey, got, want)
			}
		}
	}

	attached, err := Attach(context.Background(), beadstest.GraphMolecule(store), &formula.Recipe{
		Name: "sub",
		Steps: []formula.RecipeStep{
			{ID: "sub", Title: "Sub", Type: "task", IsRoot: true},
			{ID: "sub.drain", Title: "Drain", Type: "task", Metadata: maps.Clone(drain)},
		},
		Deps: []formula.RecipeDep{{StepID: "sub.drain", DependsOnID: "sub", Type: "parent-child"}},
	}, control.ID, AttachOptions{})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	check(attached.IDMapping)

	fragment := &formula.FragmentRecipe{Name: "sub", Steps: []formula.RecipeStep{{ID: "sub", Title: "Sub", Type: "task"}, {ID: "sub.drain", Title: "Drain", Type: "task", Metadata: maps.Clone(drain)}}}
	expanded, err := InstantiateFragment(context.Background(), beadstest.GraphMolecule(store), fragment, FragmentOptions{RootID: root.ID, ExcludeClaimants: []string{"convoy"}, MemberExcludeClaimants: []string{"member"}})
	if err != nil {
		t.Fatalf("InstantiateFragment: %v", err)
	}
	check(expanded.IDMapping)
}
