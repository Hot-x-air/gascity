package sling

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/dispatch"
	"github.com/gastownhall/gascity/internal/runtime"
)

func mustCreateExcluding(t *testing.T, store beads.Store, title, excluded string) beads.Bead {
	t.Helper()
	bead := beads.Bead{Title: title, Type: "task", Status: "open"}
	if excluded != "" {
		bead.Metadata = map[string]string{beadmeta.ExcludeClaimantsMetadataKey: excluded}
	}
	created, err := store.Create(bead)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func mustCreateConvoyOf(t *testing.T, store beads.Store, members ...beads.Bead) beads.Bead {
	t.Helper()
	convoy, err := store.Create(beads.Bead{Title: "convoy", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		if err := store.DepAdd(convoy.ID, member.ID, "tracks"); err != nil {
			t.Fatal(err)
		}
	}
	return convoy
}

// A graph.v2 formula pours its steps with the exclusions of the bead it is
// attached to, or of every open member when the target is a convoy. Without
// them a pool handed the author of a pull request the review step of that same
// pull request.
func TestSlingGraphV2CopiesExclusionsOntoSteps(t *testing.T) {
	for _, split := range []bool{false, true} {
		name := "single store"
		if split {
			name = "split stores"
		}
		t.Run(name, func(t *testing.T) {
			cfg := graphV2SlingTestConfig(t, writeInitiatorGraphV2Formula(t))
			deps := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
			graph := beads.Store(deps.GraphStore)
			if split {
				deps, _, graph = splitSlingDeps(t, cfg)
			}
			deps.CityPath = t.TempDir()

			excluded := mustCreateExcluding(t, deps.Store, "closer", "author, other-author")
			plain := mustCreateExcluding(t, deps.Store, "work", "")
			convoy := mustCreateConvoyOf(t, deps.Store,
				mustCreateExcluding(t, deps.Store, "one", "author"),
				mustCreateExcluding(t, deps.Store, "two", ""),
				mustCreateExcluding(t, deps.Store, "three", "third, author"))

			for _, tc := range []struct{ target, want string }{
				{excluded.ID, "author,other-author"},
				{plain.ID, ""},
				{convoy.ID, "author,third"},
			} {
				res, err := DoSling(SlingOpts{Target: slingWorker(), BeadOrFormula: tc.target, OnFormula: "graph-work"}, deps, deps.Store)
				if err != nil {
					t.Fatalf("DoSling %s: %v", tc.target, err)
				}
				step := stepBead(t, graph, res.WorkflowID)
				if got := step.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != tc.want {
					t.Errorf("%s: step %s %s = %q, want %q", tc.target, step.ID, beadmeta.ExcludeClaimantsMetadataKey, got, tc.want)
				}
			}
		})
	}
}

// Each item of a drain over a convoy excludes the convoy's sessions and its own
// member's, never another member's. An item formula with no step to claim is
// claimed at its root, so the root carries the list.
func TestSlingConvoyDrainKeepsEachMembersExclusionsOnItsOwnItem(t *testing.T) {
	for _, rootOnly := range []bool{false, true} {
		name, phase := "item with a step", ""
		if rootOnly {
			name, phase = "root-only item", `phase = "vapor"`
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, content := range map[string]string{
				"drain-work.toml": `
formula = "drain-work"
version = 2
contract = "graph.v2"

[[steps]]
id = "drain"
title = "Drain"

[steps.drain]
context = "separate"
formula = "drain-item"
member_access = "read"
`,
				"drain-item.toml": `
formula = "drain-item"
version = 2
contract = "graph.v2"
` + phase + `

[[steps]]
id = "work"
title = "Do work"
`,
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := graphV2SlingTestConfig(t, dir)
			deps := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
			deps.CityPath = t.TempDir()
			first := mustCreateExcluding(t, deps.Store, "one", "seat-a")
			second := mustCreateExcluding(t, deps.Store, "two", "seat-b")
			convoy := mustCreateConvoyOf(t, deps.Store, first, second)
			if err := deps.Store.SetMetadata(convoy.ID, beadmeta.ExcludeClaimantsMetadataKey, "convoy-seat"); err != nil {
				t.Fatal(err)
			}
			res, err := DoSling(SlingOpts{Target: slingWorker(), BeadOrFormula: convoy.ID, OnFormula: "drain-work"}, deps, deps.Store)
			if err != nil {
				t.Fatalf("DoSling: %v", err)
			}

			graph := beads.Store(deps.GraphStore)
			find := func(match map[string]string) beads.Bead {
				t.Helper()
				found, err := graph.List(beads.ListQuery{Metadata: match, IncludeClosed: true, TierMode: beads.TierBoth})
				if err != nil || len(found) != 1 {
					t.Fatalf("beads matching %v = %d, %v", match, len(found), err)
				}
				return found[0]
			}
			control := find(map[string]string{beadmeta.RootBeadIDMetadataKey: res.WorkflowID, beadmeta.KindMetadataKey: beadmeta.KindDrain})
			if got := control.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != "convoy-seat" {
				t.Errorf("drain control %s = %q, want convoy-seat", beadmeta.ExcludeClaimantsMetadataKey, got)
			}
			if _, err := dispatch.ProcessControl(beadstest.Graph(graph), control, dispatch.ProcessOptions{FormulaSearchPaths: []string{dir}, Work: beadstest.Work(deps.Store)}); err != nil {
				t.Fatalf("ProcessControl: %v", err)
			}

			for member, want := range map[string]string{first.ID: "convoy-seat,seat-a", second.ID: "convoy-seat,seat-b"} {
				claimable := find(map[string]string{beadmeta.DrainMemberIDMetadataKey: member, beadmeta.KindMetadataKey: beadmeta.KindWorkflow})
				if !rootOnly {
					claimable = stepBead(t, graph, claimable.ID)
				}
				if got := claimable.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != want {
					t.Errorf("item of %s: %s %s = %q, want %q", member, claimable.ID, beadmeta.ExcludeClaimantsMetadataKey, got, want)
				}
			}
		})
	}
}

// Each child of a batch gets its own molecule, stamped with that child's list
// and the convoy's.
func TestSlingBatchCopiesEachChildsExclusions(t *testing.T) {
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
	excluded := mustCreateExcluding(t, deps.Store, "one", "author")
	plain := mustCreateExcluding(t, deps.Store, "two", "")
	convoy := mustCreateConvoyOf(t, deps.Store, excluded, plain)
	if err := deps.Store.SetMetadata(convoy.ID, beadmeta.ExcludeClaimantsMetadataKey, "convoy-seat"); err != nil {
		t.Fatal(err)
	}

	result, err := DoSlingBatch(SlingOpts{Target: slingWorker(), BeadOrFormula: convoy.ID, OnFormula: "code-review"}, deps, deps.Store)
	if err != nil {
		t.Fatalf("DoSlingBatch: %v", err)
	}
	want := map[string]string{excluded.ID: "convoy-seat,author", plain.ID: "convoy-seat"}
	if len(result.Children) != len(want) {
		t.Fatalf("children = %+v, want %d", result.Children, len(want))
	}
	for _, child := range result.Children {
		root, err := deps.Store.Get(child.WispRootID)
		if err != nil {
			t.Fatalf("child %s wisp root %q: %v", child.BeadID, child.WispRootID, err)
		}
		if got := root.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != want[child.BeadID] {
			t.Errorf("child %s: %s = %q, want %q", child.BeadID, beadmeta.ExcludeClaimantsMetadataKey, got, want[child.BeadID])
		}
	}
}

// An unreadable member refuses the sling: pouring anyway would hand the step to
// a session that member may exclude.
func TestSlingRefusesWhenExclusionsCannotBeRead(t *testing.T) {
	cfg := graphV2SlingTestConfig(t, writeInitiatorGraphV2Formula(t))
	backing := beads.NewMemStore()
	member := mustCreateExcluding(t, backing, "one", "author")
	convoy := mustCreateConvoyOf(t, backing, member)
	deps := withStore(testDeps(cfg, runtime.NewFake(), newFakeRunner().run), oneIDUnreadableStore{Store: backing, failID: member.ID})
	deps.CityPath = t.TempDir()

	_, err := DoSling(SlingOpts{Target: slingWorker(), BeadOrFormula: convoy.ID, OnFormula: "graph-work"}, deps, deps.Store)
	if err == nil || !strings.Contains(err.Error(), beadmeta.ExcludeClaimantsMetadataKey) {
		t.Fatalf("DoSling = %v, want a refusal that names %s", err, beadmeta.ExcludeClaimantsMetadataKey)
	}
	all, err := backing.List(beads.ListQuery{AllowScan: true, IncludeClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("the refused sling left %d beads, want the member and its convoy: %+v", len(all), all)
	}
}

func TestBeadExcludedClaimantsMembers(t *testing.T) {
	store := beads.NewMemStore()
	closed := mustCreateExcluding(t, store, "done", "past-author")
	deleted := mustCreateExcluding(t, store, "gone", "gone-author")
	convoy := mustCreateConvoyOf(t, store, closed, deleted, mustCreateExcluding(t, store, "open", "author"))
	if err := store.Close(closed.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(deleted.ID); err != nil {
		t.Fatal(err)
	}
	_, got, err := BeadExcludedClaimants(store, beadstest.Work(store), convoy.ID)
	if err != nil || strings.Join(got, ",") != "author" {
		t.Fatalf("BeadExcludedClaimants = %q, %v; want only the open member's author", got, err)
	}

	malformed := metadataParseErrStore{Store: store, failID: deleted.ID}
	if _, got, err := BeadExcludedClaimants(malformed, beadstest.Work(malformed), convoy.ID); err == nil {
		t.Fatalf("BeadExcludedClaimants = %q, want an error for a member whose metadata does not parse", got)
	}
}

// metadataParseErrStore answers one id with a bead it cannot project.
type metadataParseErrStore struct {
	beads.Store
	failID string
}

func (s metadataParseErrStore) Get(id string) (beads.Bead, error) {
	if id == s.failID {
		return beads.Bead{}, beads.ErrMetadataParse
	}
	return s.Store.Get(id)
}
