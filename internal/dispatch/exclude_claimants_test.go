package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/formulatest"
	"github.com/gastownhall/gascity/internal/molecule"
)

// excludeLoopFormula has a retry step, and a Ralph loop with a plain and a
// retry-wrapped child.
const excludeLoopFormula = `formula = "exclude-loop"
version = 2
contract = "graph.v2"

[[steps]]
id = "review"
title = "Review"

[steps.retry]
max_attempts = 3
on_exhausted = "hard_fail"

[[steps]]
id = "loop"
title = "Loop"

[steps.ralph]
max_attempts = 3

[steps.ralph.check]
mode = "exec"
path = "unused.sh"
timeout = "30s"

[[steps.children]]
id = "write"
title = "Write"

[[steps.children]]
id = "proof"
title = "Proof"

[steps.children.retry]
max_attempts = 2
on_exhausted = "hard_fail"
`

// pourExcluded pours excludeLoopFormula with author excluded.
func pourExcluded(t *testing.T) (*beads.MemStore, string) {
	t.Helper()
	formulatest.EnableV2ForTest(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "exclude-loop.toml"), []byte(excludeLoopFormula), 0o644); err != nil {
		t.Fatal(err)
	}
	store := beads.NewMemStore()
	result, err := molecule.Cook(context.Background(), beadstest.GraphMolecule(store), "exclude-loop", []string{dir}, molecule.Options{ExcludeClaimants: []string{"author"}})
	if err != nil {
		t.Fatalf("Cook: %v", err)
	}
	return store, result.RootID
}

// requireMembersExclude checks every bead of the workflow but its root and
// returns them by step ref.
func requireMembersExclude(t *testing.T, store beads.Store, rootID, want string) map[string]beads.Bead {
	t.Helper()
	members, err := store.List(beads.ListQuery{Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: rootID}, IncludeClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	byRef := make(map[string]beads.Bead, len(members))
	for _, member := range members {
		if member.ID == rootID {
			continue
		}
		ref := member.Metadata[beadmeta.StepRefMetadataKey]
		byRef[ref] = member
		if got := member.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != want {
			t.Errorf("%s (%s) %s = %q, want %q", ref, member.ID, beadmeta.ExcludeClaimantsMetadataKey, got, want)
		}
	}
	return byRef
}

func mustRef(t *testing.T, byRef map[string]beads.Bead, ref string) beads.Bead {
	t.Helper()
	bead, ok := byRef[ref]
	if !ok {
		refs := make([]string, 0, len(byRef))
		for known := range byRef {
			refs = append(refs, known)
		}
		t.Fatalf("no bead for step %s in %q", ref, refs)
	}
	return bead
}

func closeWith(t *testing.T, store beads.Store, id string, metadata map[string]string) {
	t.Helper()
	if err := store.SetMetadataBatch(id, metadata); err != nil {
		t.Fatal(err)
	}
	mustClose(t, store, id)
}

// The first attempt is poured with the workflow, a later one by the control.
func TestRetryAttemptsCarryExcludedClaimants(t *testing.T) {
	store, rootID := pourExcluded(t)
	failed := map[string]string{"gc.outcome": "fail", "gc.failure_class": "transient", "gc.failure_reason": "rate_limited"}
	for _, attempt := range []string{"1", "2"} {
		steps := requireMembersExclude(t, store, rootID, "author")
		closeWith(t, store, mustRef(t, steps, "exclude-loop.review.attempt."+attempt).ID, failed)
		control := mustGet(t, store, mustRef(t, steps, "exclude-loop.review").ID)
		if _, err := ProcessControl(beadstest.Graph(store), control, ProcessOptions{Work: beadstest.Work(store)}); err != nil {
			t.Fatalf("ProcessControl(retry after attempt %s): %v", attempt, err)
		}
	}
	mustRef(t, requireMembersExclude(t, store, rootID, "author"), "exclude-loop.review.attempt.3")
}

// Iteration 2 is attached to the loop control: its scope bead, its children and
// the nested retry control all carry the list, and so does that control's next
// attempt.
func TestRalphIterationsCarryExcludedClaimants(t *testing.T) {
	store, rootID := pourExcluded(t)
	steps := requireMembersExclude(t, store, rootID, "author")
	mustRef(t, steps, "exclude-loop.loop.iteration.1")
	mustRef(t, steps, "exclude-loop.loop.iteration.1.write")
	for ref, bead := range steps {
		if strings.HasPrefix(ref, "exclude-loop.loop.iteration.1") {
			closeWith(t, store, bead.ID, map[string]string{"gc.outcome": "fail"})
		}
	}
	control := mustGet(t, store, mustRef(t, steps, "exclude-loop.loop").ID)
	if _, err := ProcessControl(beadstest.Graph(store), control, ProcessOptions{Work: beadstest.Work(store)}); err != nil {
		t.Fatalf("ProcessControl(ralph): %v", err)
	}

	steps = requireMembersExclude(t, store, rootID, "author")
	mustRef(t, steps, "exclude-loop.loop.iteration.2")
	mustRef(t, steps, "exclude-loop.loop.iteration.2.write")
	closeWith(t, store, mustRef(t, steps, "exclude-loop.loop.iteration.2.proof.attempt.1").ID,
		map[string]string{"gc.outcome": "fail", "gc.failure_class": "transient", "gc.failure_reason": "rate_limited"})
	nested := mustGet(t, store, mustRef(t, steps, "exclude-loop.loop.iteration.2.proof").ID)
	if _, err := ProcessControl(beadstest.Graph(store), nested, ProcessOptions{Work: beadstest.Work(store)}); err != nil {
		t.Fatalf("ProcessControl(nested retry): %v", err)
	}
	mustRef(t, requireMembersExclude(t, store, rootID, "author"), "exclude-loop.loop.iteration.2.proof.attempt.2")
}

func TestFanoutFragmentsCarryTheControlsExcludedClaimants(t *testing.T) {
	formulatest.EnableV2ForTest(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "expansion-review.toml"), []byte(`formula = "expansion-review"
type = "expansion"
version = 2
contract = "graph.v2"

[[template]]
id = "{target}.review"
title = "Review {reviewer}"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	store := beads.NewMemStore()
	root := mustCreate(t, store, beads.Bead{Title: "workflow", Type: "task", Metadata: map[string]string{
		"gc.kind": "workflow", "gc.formula_contract": "graph.v2",
	}})
	source := mustCreate(t, store, beads.Bead{Title: "survey", Type: "task", Metadata: map[string]string{
		"gc.root_bead_id": root.ID, "gc.step_ref": "demo.survey", "gc.outcome": "pass",
		"gc.output_json": `{"items":[{"name":"one"},{"name":"two"}]}`,
	}})
	mustClose(t, store, source.ID)
	fanout := mustCreate(t, store, beads.Bead{Title: "fanout", Type: "task", Metadata: map[string]string{
		"gc.kind": "fanout", "gc.root_bead_id": root.ID, "gc.control_for": "demo.survey",
		"gc.for_each": "output.items", "gc.bond": "expansion-review",
		"gc.bond_vars": `{"reviewer":"{item.name}"}`, "gc.fanout_mode": "sequential",
		beadmeta.ExcludeClaimantsMetadataKey: "author",
	}})
	mustDep(t, store, fanout.ID, source.ID, "blocks")
	if _, err := ProcessControl(beadstest.Graph(store), fanout, ProcessOptions{Work: beadstest.Work(store), FormulaSearchPaths: []string{dir}}); err != nil {
		t.Fatalf("ProcessControl(fanout): %v", err)
	}
	members, err := store.List(beads.ListQuery{Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: root.ID}})
	if err != nil {
		t.Fatal(err)
	}
	spawned := 0
	for _, member := range members {
		if member.ID == fanout.ID {
			continue
		}
		spawned++
		if got := member.Metadata[beadmeta.ExcludeClaimantsMetadataKey]; got != "author" {
			t.Errorf("%s %s = %q, want author", member.Title, beadmeta.ExcludeClaimantsMetadataKey, got)
		}
	}
	if spawned != 2 {
		t.Fatalf("spawned %d fragment beads, want 2", spawned)
	}
}

// Item 2 of a shared drain is poured only after item 1 closes, long after the
// control was. Its own member names another identity, which joins the list.
func TestDrainItemsCarryTheControlsAndTheirMembersExcludedClaimants(t *testing.T) {
	formulatest.EnableV2ForTest(t)
	dir := t.TempDir()
	writeDrainItemFormula(t, dir)
	store, drain := seedDrainWorkflow(t)
	if err := store.SetMetadataBatch(drain.ID, map[string]string{
		"gc.drain_context":                   "shared",
		"gc.drain_member_access":             "exclusive",
		"gc.drain_on_item_failure":           "skip_remaining",
		"gc.drain_item_single_lane":          "true",
		"gc.drain_continuation_group":        "impl",
		beadmeta.ExcludeClaimantsMetadataKey: "author",
	}); err != nil {
		t.Fatal(err)
	}
	tasks, err := store.List(beads.ListQuery{AllowScan: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.Title == "second" {
			if err := store.SetMetadata(task.ID, beadmeta.ExcludeClaimantsMetadataKey, "member-author, author"); err != nil {
				t.Fatal(err)
			}
		}
	}
	opts := ProcessOptions{Work: beadstest.Work(store), FormulaSearchPaths: []string{dir}}
	for item, want := range []string{"author", "author,member-author"} {
		if _, err := ProcessControl(beadstest.Graph(store), mustGet(t, store, drain.ID), opts); err != nil {
			t.Fatalf("ProcessControl(item %d): %v", item, err)
		}
		rootID := mustDrainManifest(t, mustGet(t, store, drain.ID)).Rows[item].ItemRootID
		if rootID == "" {
			t.Fatalf("item %d has no root", item)
		}
		if steps := requireMembersExclude(t, store, rootID, want); len(steps) == 0 {
			t.Fatalf("item %d has no steps", item)
		}
		if err := updateMetadataAndClose(beadstest.Graph(store), rootID, map[string]string{"gc.outcome": "pass"}); err != nil {
			t.Fatal(err)
		}
	}
}
