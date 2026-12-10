package sling

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	convoycore "github.com/gastownhall/gascity/internal/convoy"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
)

// liveGraphV2Roots returns the non-closed graph.v2 workflow roots in store.
func liveGraphV2Roots(t *testing.T, store beads.Store) []beads.Bead {
	t.Helper()
	roots, err := store.ListByMetadata(map[string]string{"gc.formula_contract": "graph.v2"}, 0, beads.WithBothTiers)
	if err != nil {
		t.Fatalf("ListByMetadata: %v", err)
	}
	var live []beads.Bead
	for _, root := range roots {
		if sourceworkflow.IsWorkflowRoot(root) && root.Status != "closed" {
			live = append(live, root)
		}
	}
	return live
}

// TestLaunchWorkflowDuplicateAttemptReturnsSameLiveRoot proves the single
// dedupe guard: concurrent launches that resolve to the same RootKey converge
// on exactly one live root, and every loser receives the winner's root as an
// idempotent success (invariants I1 + I10) — never a second root, never an
// error. This is the #1053 "duplicate molecules" window closed.
func TestLaunchWorkflowDuplicateAttemptReturnsSameLiveRoot(t *testing.T) {
	formulaDir := t.TempDir()
	writeGraphV2ConvoyFormula(t, formulaDir)
	cfg := graphV2SlingTestConfig(t, formulaDir)
	deps := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
	deps.CityPath = t.TempDir()
	convoy, err := deps.Store.Create(beads.Bead{Title: "input", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	a := config.Agent{Name: "mayor", MaxActiveSessions: intPtr(1)}
	opts := molecule.Options{Vars: map[string]string{"convoy_id": convoy.ID}}

	const n = 6
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := InstantiateSlingFormula(context.Background(), "graph-work", []string{formulaDir}, opts, "", "default", "", a, deps)
			if err != nil {
				errs[i] = err
				return
			}
			ids[i] = res.RootID
		}(i)
	}
	wg.Wait()

	first := ids[0]
	for i, err := range errs {
		if err != nil {
			t.Fatalf("launch %d errored (a duplicate attempt must be an idempotent success, not an error): %v", i, err)
		}
		if ids[i] != first {
			t.Fatalf("launch %d RootID = %q, want the shared winner root %q (I10)", i, ids[i], first)
		}
	}
	if live := liveGraphV2Roots(t, deps.Store); len(live) != 1 {
		t.Fatalf("live graph roots = %d, want exactly one (I1); roots=%+v", len(live), live)
	}
}

// TestLaunchWorkflowUsesCrossProcessFileLock proves the dedupe guard is the
// cross-process sourceworkflow file lock, not the old process-local striped
// mutex. A graph launch must leave a lock file under the city runtime dir; the
// process-local mutex never touched the filesystem, so this fails before the
// #1053 fix and passes after.
func TestLaunchWorkflowUsesCrossProcessFileLock(t *testing.T) {
	formulaDir := t.TempDir()
	writeGraphV2ConvoyFormula(t, formulaDir)
	cfg := graphV2SlingTestConfig(t, formulaDir)
	deps := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
	deps.CityPath = t.TempDir()
	convoy, err := deps.Store.Create(beads.Bead{Title: "input", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	a := config.Agent{Name: "mayor", MaxActiveSessions: intPtr(1)}
	opts := molecule.Options{Vars: map[string]string{"convoy_id": convoy.ID}}

	if _, err := InstantiateSlingFormula(context.Background(), "graph-work", []string{formulaDir}, opts, "", "default", "", a, deps); err != nil {
		t.Fatalf("InstantiateSlingFormula: %v", err)
	}

	lockDir := filepath.Join(citylayout.RuntimeDataDir(deps.CityPath), "sling-source-locks")
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatalf("reading sling-source-locks dir %s (a cross-process file lock must have been taken on the RootKey): %v", lockDir, err)
	}
	if len(entries) == 0 {
		t.Fatalf("sling-source-locks dir %s is empty; the launch did not take a cross-process file lock on the RootKey", lockDir)
	}
}

// TestLaunchWorkflowLegitimateDistinctLaunchesAllowed proves the guard never
// blocks a legitimate launch (#720): distinct RootKeys (different convoy input)
// coexist, and a relaunch after the prior root is closed succeeds with a fresh
// root (invariants I6 + I7).
func TestLaunchWorkflowLegitimateDistinctLaunchesAllowed(t *testing.T) {
	formulaDir := t.TempDir()
	writeGraphV2ConvoyFormula(t, formulaDir)
	cfg := graphV2SlingTestConfig(t, formulaDir)
	deps := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
	deps.CityPath = t.TempDir()
	a := config.Agent{Name: "mayor", MaxActiveSessions: intPtr(1)}

	convoyA, err := deps.Store.Create(beads.Bead{Title: "input-a", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	convoyB, err := deps.Store.Create(beads.Bead{Title: "input-b", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}

	optsA := molecule.Options{Vars: map[string]string{"convoy_id": convoyA.ID}}
	optsB := molecule.Options{Vars: map[string]string{"convoy_id": convoyB.ID}}
	rootA, err := InstantiateSlingFormula(context.Background(), "graph-work", []string{formulaDir}, optsA, "", "default", "", a, deps)
	if err != nil {
		t.Fatalf("launch A: %v", err)
	}
	rootB, err := InstantiateSlingFormula(context.Background(), "graph-work", []string{formulaDir}, optsB, "", "default", "", a, deps)
	if err != nil {
		t.Fatalf("launch B: %v", err)
	}
	if rootA.RootID == rootB.RootID {
		t.Fatalf("distinct convoys shared a root %q, want two roots (I7)", rootA.RootID)
	}
	if live := liveGraphV2Roots(t, deps.Store); len(live) != 2 {
		t.Fatalf("live graph roots = %d, want two distinct identities (I7)", len(live))
	}

	// Relaunch after the prior root is closed: never blocked (I6).
	if _, err := sourceworkflow.CloseWorkflowSubtree(beadstest.GraphMolecule(deps.Store), rootA.RootID); err != nil {
		t.Fatalf("close root A: %v", err)
	}
	relaunch, err := InstantiateSlingFormula(context.Background(), "graph-work", []string{formulaDir}, optsA, "", "default", "", a, deps)
	if err != nil {
		t.Fatalf("relaunch after close: %v", err)
	}
	if relaunch.RootID == rootA.RootID {
		t.Fatalf("relaunch reused closed root %q, want a fresh root (I6)", rootA.RootID)
	}
}

// TestInstantiateCompiledSlingFormulaAcceptsPrecompiledRecipe pins the
// compile-once primitive: a recipe compiled by the caller is instantiated
// without a second disk compile, materializing the same graph root.
func TestInstantiateCompiledSlingFormulaAcceptsPrecompiledRecipe(t *testing.T) {
	formulaDir := t.TempDir()
	writeGraphV2ConvoyFormula(t, formulaDir)
	cfg := graphV2SlingTestConfig(t, formulaDir)
	deps := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
	deps.CityPath = t.TempDir()
	convoy, err := deps.Store.Create(beads.Bead{Title: "input", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	a := config.Agent{Name: "mayor", MaxActiveSessions: intPtr(1)}
	vars := map[string]string{"convoy_id": convoy.ID}
	opts := molecule.Options{Vars: vars}

	recipe, err := formula.CompileWithoutRuntimeVarValidation(context.Background(), "graph-work", []string{formulaDir}, vars)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	res, err := InstantiateCompiledSlingFormula(context.Background(), recipe, "graph-work", opts, "", "default", "", a, deps)
	if err != nil {
		t.Fatalf("InstantiateCompiledSlingFormula: %v", err)
	}
	if res.RootID == "" {
		t.Fatalf("no root materialized")
	}
	if live := liveGraphV2Roots(t, deps.Store); len(live) != 1 {
		t.Fatalf("live graph roots = %d, want one", len(live))
	}
}

// The claim gate reads each step, not the work bead. Exercise the sling
// boundary, not just the metadata helper, for both launch shapes involved
// in review assignment: attaching to a bead and launching with a convoy.
func TestSlingPropagatesExcludedClaimants(t *testing.T) {
	for _, mode := range []string{"graph-attach", "graph-split-attach", "legacy-attach", "convoy-launch"} {
		for _, excluded := range []string{"author-one, author-two", ""} {
			t.Run(mode+"/"+excluded, func(t *testing.T) {
				deps := graphV2ConvoyFirstSlingTestConfig(t)
				if mode == "graph-split-attach" {
					deps.GraphStore = beadstest.Graph(beads.NewMemStore())
				}
				work, err := deps.Store.Create(beads.Bead{
					Title: "review", Type: "task",
					Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: excluded},
				})
				if err != nil {
					t.Fatal(err)
				}
				a := config.Agent{Name: "mayor", MaxActiveSessions: intPtr(1)}
				var root string
				if mode == "convoy-launch" {
					convoy, err := deps.Store.Create(beads.Bead{Title: "input", Type: "convoy"})
					if err != nil {
						t.Fatal(err)
					}
					// tracks-only membership is the real convoy-first launch shape.
					if err := convoycore.TrackItemIn(convoycore.MemberClasses{Convoy: deps.Store}, convoy.ID, work.ID); err != nil {
						t.Fatal(err)
					}
					res, err := InstantiateSlingFormula(t.Context(), "graph-work", deps.Cfg.FormulaLayers.City,
						molecule.Options{Vars: map[string]string{"convoy_id": convoy.ID}}, "", "", "", a, deps)
					if err != nil {
						t.Fatal(err)
					}
					root = res.RootID
				} else {
					name := "graph-work"
					if mode == "legacy-attach" {
						name = "legacy-review"
						if err := os.WriteFile(filepath.Join(deps.Cfg.FormulaLayers.City[0], name+".formula.toml"), []byte(
							"formula = \"legacy-review\"\nversion = 1\n[[steps]]\nid = \"review\"\ntitle = \"Review\"\n"), 0o644); err != nil {
							t.Fatal(err)
						}
					}
					s, err := New(deps)
					if err != nil {
						t.Fatal(err)
					}
					res, err := s.AttachFormula(t.Context(), name, work.ID, a, FormulaOpts{})
					if err != nil {
						t.Fatal(err)
					}
					root = res.WorkflowID
					if root == "" {
						root = res.WispRootID
					}
				}
				all, err := deps.GraphStore.List(beads.ListQuery{IncludeClosed: true, AllowScan: true})
				if err != nil {
					t.Fatal(err)
				}
				seen := 0
				for _, b := range all {
					if b.ID != root && b.Metadata[beadmeta.RootBeadIDMetadataKey] != root && b.ParentID != root {
						continue
					}
					seen++
					for _, author := range []string{"author-one", "author-two"} {
						if got := beadmeta.ExcludesClaimant(b.Metadata, author); got != (excluded != "") {
							t.Errorf("step %s excludes %s = %v, want %v; metadata=%v", b.ID, author, got, excluded != "", b.Metadata)
						}
					}
					if beadmeta.ExcludesClaimant(b.Metadata, "unrelated-reviewer") {
						t.Errorf("step %s excludes an unrelated reviewer", b.ID)
					}
				}
				if root == "" || seen < 2 {
					t.Fatalf("root=%q, checked %d steps, want root and child", root, seen)
				}
			})
		}
	}
}

func TestSlingExclusionsMergeFormulaRestrictions(t *testing.T) {
	deps := graphV2ConvoyFirstSlingTestConfig(t)
	work, err := deps.Store.Create(beads.Bead{Title: "review", Metadata: map[string]string{
		beadmeta.ExcludeClaimantsMetadataKey: "author-one",
	}})
	if err != nil {
		t.Fatal(err)
	}
	recipe, err := formula.CompileWithoutRuntimeVarValidation(t.Context(), "graph-work", deps.Cfg.FormulaLayers.City, nil)
	if err != nil {
		t.Fatal(err)
	}
	recipe.Steps[1].Metadata = map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "formula-author"}
	res, err := InstantiateCompiledSlingFormula(t.Context(), recipe, "graph-work", molecule.Options{}, work.ID, "", "", config.Agent{Name: "mayor"}, deps)
	if err != nil {
		t.Fatal(err)
	}
	b, err := deps.GraphStore.Get(res.IDMapping[recipe.Steps[1].ID])
	if err != nil {
		t.Fatal(err)
	}
	if !beadmeta.ExcludesClaimant(b.Metadata, "author-one") || !beadmeta.ExcludesClaimant(b.Metadata, "formula-author") || beadmeta.ExcludesClaimant(b.Metadata, "unrelated-reviewer") {
		t.Fatalf("materialized step exclusions = %v", b.Metadata)
	}
}

func TestSlingExclusionsFailClosedOnUnreadableInput(t *testing.T) {
	for _, mode := range []string{"source", "convoy-member"} {
		t.Run(mode, func(t *testing.T) {
			deps := graphV2ConvoyFirstSlingTestConfig(t)
			sourceID := "missing"
			opts := molecule.Options{}
			if mode == "convoy-member" {
				input, err := deps.Store.Create(beads.Bead{Title: "input", Type: "convoy"})
				if err != nil {
					t.Fatal(err)
				}
				if err := deps.Store.DepAdd(input.ID, "missing", "tracks"); err != nil {
					t.Fatal(err)
				}
				sourceID = ""
				opts.Vars = map[string]string{"convoy_id": input.ID}
			}
			_, err := InstantiateSlingFormula(t.Context(), "graph-work", deps.Cfg.FormulaLayers.City, opts, sourceID, "", "", config.Agent{Name: "mayor"}, deps)
			if err == nil || !strings.Contains(err.Error(), "claim exclusions") {
				t.Fatalf("unreadable input must block creation with an exclusions error, got %v", err)
			}
			if roots := liveGraphV2Roots(t, deps.Store); len(roots) != 0 {
				t.Fatalf("created workflow despite unreadable exclusions: %v", roots)
			}
		})
	}
}

// routedReadStore is the shape cmd/gc gives SlingDeps.ExecutionWorkStore on a
// split-store city: a read leg whose primary miss is routed to the store that
// owns the id.
type routedReadStore struct {
	beads.Store
	owning beads.Store
}

func (s routedReadStore) Get(id string) (beads.Bead, error) {
	b, err := s.Store.Get(id)
	if errors.Is(err, beads.ErrNotFound) {
		return s.owning.Get(id)
	}
	return b, err
}

// gc-je5sg F1/F2: a convoy launch reads members that live in a rig store
// through the execution work leg, excludes every member's seats on the steps
// that work the whole input, and leaves only the convoy's own list for a
// per-member child (drain item) to inherit from the run root.
func TestSlingExclusionsReadSplitStoreConvoyMembers(t *testing.T) {
	deps := graphV2ConvoyFirstSlingTestConfig(t)
	rig := beads.NewMemStore()
	rig.HonorExplicitIDs = true
	rigMember, err := rig.Create(beads.Bead{
		ID: "rig-7", Title: "rig work", Type: "task",
		Metadata: beadmeta.MergeExcludedClaimants(nil, "rig-author"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rigMember.ID != "rig-7" {
		t.Fatalf("rig member id = %q, want rig-7", rigMember.ID)
	}
	cityMember, err := deps.Store.Create(beads.Bead{
		Title: "city work", Type: "task",
		Metadata: beadmeta.MergeExcludedClaimants(nil, "city-author"),
	})
	if err != nil {
		t.Fatal(err)
	}
	convoy, err := deps.Store.Create(beads.Bead{
		Title: "input", Type: "convoy",
		Metadata: beadmeta.MergeExcludedClaimants(nil, "convoy-owner"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{cityMember.ID, rigMember.ID} {
		if err := deps.Store.DepAdd(convoy.ID, id, "tracks"); err != nil {
			t.Fatal(err)
		}
	}
	deps.ExecutionWorkStore = routedReadStore{Store: deps.Store.Store, owning: rig}
	res, err := InstantiateSlingFormula(t.Context(), "graph-work", deps.Cfg.FormulaLayers.City,
		molecule.Options{Vars: map[string]string{"convoy_id": convoy.ID}}, "", "", "", config.Agent{Name: "mayor"}, deps)
	if err != nil {
		t.Fatalf("split-store convoy launch failed: %v", err)
	}
	all, err := deps.GraphStore.List(beads.ListQuery{IncludeClosed: true, AllowScan: true})
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, b := range all {
		if b.ID != res.RootID && b.Metadata[beadmeta.RootBeadIDMetadataKey] != res.RootID {
			continue
		}
		seen++
		for _, seat := range []string{"convoy-owner", "city-author", "rig-author"} {
			if !beadmeta.ExcludesClaimant(b.Metadata, seat) {
				t.Errorf("step %s does not exclude %s: %v", b.ID, seat, b.Metadata)
			}
		}
		if got := beadmeta.InheritableExcludedClaimants(b.Metadata); got != "convoy-owner" {
			t.Errorf("step %s passes on %q to per-member children, want the convoy's own list", b.ID, got)
		}
	}
	if seen < 2 {
		t.Fatalf("checked %d steps, want root and child", seen)
	}
}

// gc-je5sg F1: a member no store resolves (purged, or unreachable) still
// blocks the launch, because skipping it would drop its restrictions silently.
func TestSlingExclusionsFailClosedOnPurgedSplitStoreMember(t *testing.T) {
	deps := graphV2ConvoyFirstSlingTestConfig(t)
	deps.ExecutionWorkStore = routedReadStore{Store: deps.Store.Store, owning: beads.NewMemStore()}
	input, err := deps.Store.Create(beads.Bead{Title: "input", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := deps.Store.DepAdd(input.ID, "rig-purged", "tracks"); err != nil {
		t.Fatal(err)
	}
	_, err = InstantiateSlingFormula(t.Context(), "graph-work", deps.Cfg.FormulaLayers.City,
		molecule.Options{Vars: map[string]string{"convoy_id": input.ID}}, "", "", "", config.Agent{Name: "mayor"}, deps)
	if err == nil || !strings.Contains(err.Error(), "rig-purged") || !strings.Contains(err.Error(), "untrack") {
		t.Fatalf("purged member must block the launch and name the remedy, got %v", err)
	}
	if roots := liveGraphV2Roots(t, deps.Store); len(roots) != 0 {
		t.Fatalf("created workflow despite an unresolved member: %v", roots)
	}
}
