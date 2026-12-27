package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/convoy"
)

// seedDoneWorkflow builds a store holding a workflow root whose input convoy
// tracks a single member, plus one open step under the root. memberStatus
// controls whether the tracked work is terminal.
func seedDoneWorkflow(t *testing.T, memberStatus string) (*beads.MemStore, beads.Bead, beads.Bead) {
	t.Helper()
	store := beads.NewMemStore()
	work, err := store.Create(beads.Bead{Title: "the work"})
	if err != nil {
		t.Fatalf("create work: %v", err)
	}
	if memberStatus == "closed" {
		if err := store.Close(work.ID); err != nil {
			t.Fatalf("close work: %v", err)
		}
	}
	if memberStatus == "handed_off" {
		if err := store.Update(work.ID, beads.UpdateOpts{Status: strPtr("open"), Assignee: strPtr("sysadmin/gastown.refinery")}); err != nil {
			t.Fatalf("update work: %v", err)
		}
	}
	conv, err := store.Create(beads.Bead{Title: "input convoy", Type: "convoy"})
	if err != nil {
		t.Fatalf("create convoy: %v", err)
	}
	if err := convoy.TrackItemIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, conv.ID, work.ID); err != nil {
		t.Fatalf("track: %v", err)
	}
	root, err := store.Create(beads.Bead{Title: "mol", Metadata: map[string]string{
		beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
		workflowInputSettleKeyMetadataKey:   "stage",
		workflowInputSettleValueMetadataKey: "built",
		beadmeta.InputConvoyIDMetadataKey:   conv.ID,
		beadmeta.RoutedToMetadataKey:        "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	step, err := store.Create(beads.Bead{Title: "Load context", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:        root.ID,
		beadmeta.ContinuationGroupMetadataKey: "pool-workflow",
		beadmeta.RoutedToMetadataKey:          "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create step: %v", err)
	}
	return store, root, step
}

// seedWorkflowInStore adds one input convoy tracking one work bead and one
// open workflow root and step to store. member is the work bead as created;
// its metadata and labels carry through, and a non-open status is applied
// after creation because MemStore.Create always opens the row.
func seedWorkflowInStore(t *testing.T, store *beads.MemStore, member beads.Bead) (beads.Bead, beads.Bead) {
	t.Helper()
	work, err := store.Create(beads.Bead{Title: "the work", Metadata: member.Metadata, Labels: member.Labels})
	if err != nil {
		t.Fatalf("create work: %v", err)
	}
	if member.Status != "" && member.Status != "open" {
		if err := store.Update(work.ID, beads.UpdateOpts{Status: strPtr(member.Status)}); err != nil {
			t.Fatalf("update work status: %v", err)
		}
	}
	conv, err := store.Create(beads.Bead{Title: "input convoy", Type: "convoy"})
	if err != nil {
		t.Fatalf("create convoy: %v", err)
	}
	if err := convoy.TrackItemIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, conv.ID, work.ID); err != nil {
		t.Fatalf("track: %v", err)
	}
	root, err := store.Create(beads.Bead{Title: "mol", Metadata: map[string]string{
		beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
		workflowInputSettleKeyMetadataKey:   "stage",
		workflowInputSettleValueMetadataKey: "built",
		beadmeta.InputConvoyIDMetadataKey:   conv.ID,
		beadmeta.RoutedToMetadataKey:        "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	step, err := store.Create(beads.Bead{Title: "Load context", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:        root.ID,
		beadmeta.ContinuationGroupMetadataKey: "pool-workflow",
		beadmeta.RoutedToMetadataKey:          "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create step: %v", err)
	}
	return root, step
}

// workflowInputCompleteIn is workflowInputDone over store with no absence
// prover, as the root id it resolved and whether the input is complete.
func workflowInputCompleteIn(store beads.Store, candidate beads.Bead, identityCandidates []string) (string, bool, error) {
	verdict, err := workflowInputDone(context.Background(), beadstest.Work(store), candidate, identityCandidates, nil)
	return verdict.RootID, verdict.State == workflowInputComplete, err
}

func TestWorkflowInputDoneDetectsTerminalConvoyMember(t *testing.T) {
	store, root, step := seedDoneWorkflow(t, "closed")

	rootID, done, err := workflowInputCompleteIn(store, root, nil)
	if err != nil {
		t.Fatalf("workflowInputDone(root): %v", err)
	}
	if !done || rootID != root.ID {
		t.Fatalf("root: done=%v rootID=%q, want done=true rootID=%q", done, rootID, root.ID)
	}

	rootID, done, err = workflowInputCompleteIn(store, step, nil)
	if err != nil {
		t.Fatalf("workflowInputDone(step): %v", err)
	}
	if !done || rootID != root.ID {
		t.Fatalf("step: done=%v rootID=%q, want done=true rootID=%q", done, rootID, root.ID)
	}

	// A step that carries the input convoy id beside its root id (a
	// formula's step metadata may stamp it) resolves to the same root, so
	// retiring the workflow closes the root and not that step alone.
	stamped, err := store.Create(beads.Bead{Title: "Review", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:    root.ID,
		beadmeta.InputConvoyIDMetadataKey: root.Metadata[beadmeta.InputConvoyIDMetadataKey],
		beadmeta.RoutedToMetadataKey:      "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create stamped step: %v", err)
	}
	rootID, done, err = workflowInputCompleteIn(store, stamped, nil)
	if err != nil {
		t.Fatalf("workflowInputDone(stamped step): %v", err)
	}
	if !done || rootID != root.ID {
		t.Fatalf("stamped step: done=%v rootID=%q, want done=true rootID=%q", done, rootID, root.ID)
	}
}

// TestWorkflowRootIDForInputCheck pins which bead a candidate's input check
// reads as its workflow root: the root a step names wins over an input convoy
// id the step also carries; a bead is its own root only when it names no
// other root and carries the input convoy id.
func TestWorkflowRootIDForInputCheck(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]string
		want     string
	}{
		{name: "root with input convoy", metadata: map[string]string{beadmeta.InputConvoyIDMetadataKey: "gc-in"}, want: "gc-self"},
		{name: "root naming itself with input convoy", metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: "gc-self", beadmeta.InputConvoyIDMetadataKey: "gc-in"}, want: "gc-self"},
		{name: "step", metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: "gc-root"}, want: "gc-root"},
		{name: "step stamped with the input convoy id", metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: "gc-root", beadmeta.InputConvoyIDMetadataKey: "gc-in"}, want: "gc-root"},
		{name: "root naming itself without input convoy", metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: "gc-self"}},
		{name: "bead outside any workflow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := workflowRootIDForInputCheck(beads.Bead{ID: "gc-self", Metadata: tc.metadata})
			if got != tc.want {
				t.Fatalf("workflowRootIDForInputCheck = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWorkflowInputDoneFalseWhileMemberOpen(t *testing.T) {
	store, root, _ := seedDoneWorkflow(t, "open")
	_, done, err := workflowInputCompleteIn(store, root, nil)
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if done {
		t.Fatal("done = true for an open convoy member, want false")
	}
}

func TestWorkflowInputDoneFalseWithoutInputConvoy(t *testing.T) {
	store := beads.NewMemStore()
	root, err := store.Create(beads.Bead{Metadata: map[string]string{
		beadmeta.KindMetadataKey: beadmeta.KindWorkflow,
	}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, done, err := workflowInputCompleteIn(store, root, nil)
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if done {
		t.Fatal("done = true with no input convoy, want false")
	}
}

func TestWorkflowInputDoneTrueWhenMemberHandedOffToOtherLane(t *testing.T) {
	store, root, _ := seedDoneWorkflow(t, "handed_off")
	_, done, err := workflowInputCompleteIn(store, root, []string{"gastown__polecat-gc-xxxx"})
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if !done {
		t.Fatal("done = false for a member handed off to another lane, want true")
	}
}

// A member still assigned to a seat that ran a step of this same workflow was
// not handed off: that seat is the workflow's own pool worker (typically dead,
// its routed steps already reopened). A successor seat must adopt the workflow,
// not retire it (sys-pxryan.44).
func TestWorkflowInputDoneFalseWhenMemberHeldBySiblingSeatOfSameWorkflow(t *testing.T) {
	store, root, step := seedDoneWorkflow(t, "open")
	const deadSeat = "homeops__homeops-luna-gc-5g2aze"
	claimStep, err := store.Create(beads.Bead{Title: "claim input", Assignee: deadSeat, Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:        root.ID,
		beadmeta.ContinuationGroupMetadataKey: "pool-workflow",
		beadmeta.RoutedToMetadataKey:          "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create claim step: %v", err)
	}
	if err := store.Close(claimStep.ID); err != nil {
		t.Fatalf("close claim step: %v", err)
	}
	members, err := convoy.MembersIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, root.Metadata[beadmeta.InputConvoyIDMetadataKey], true)
	if err != nil || len(members) != 1 {
		t.Fatalf("convoy.Members = %d, %v; want 1 member", len(members), err)
	}
	if err := store.Update(members[0].ID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr(deadSeat)}); err != nil {
		t.Fatalf("update work: %v", err)
	}

	_, done, err := workflowInputCompleteIn(store, step, []string{"homeops__homeops-luna-gc-9b2b0a"})
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if done {
		t.Fatal("done = true for a member held by a sibling seat of the same workflow, want false")
	}
}

// A seat that died before closing its step leaves that step reopened with the
// assignee cleared; only the step's gc.session_name/gc.session_id claim
// provenance still names it. That seat is still this workflow's own worker.
func TestWorkflowInputDoneFalseWhenMemberHeldBySiblingSeatWhoseStepWasReopened(t *testing.T) {
	store, root, step := seedDoneWorkflow(t, "open")
	const deadSeat = "homeops__homeops-luna-gc-5g2aze"
	if _, err := store.Create(beads.Bead{Title: "claim input", Status: "open", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:        root.ID,
		beadmeta.ContinuationGroupMetadataKey: "pool-workflow",
		beadmeta.RoutedToMetadataKey:          "rig/worker",
		beadmeta.SessionNameMetadataKey:       deadSeat,
		beadmeta.SessionIDMetadataKey:         "gc-5g2aze",
	}}); err != nil {
		t.Fatalf("create reopened claim step: %v", err)
	}
	members, err := convoy.MembersIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, root.Metadata[beadmeta.InputConvoyIDMetadataKey], true)
	if err != nil || len(members) != 1 {
		t.Fatalf("convoy.Members = %d, %v; want 1 member", len(members), err)
	}
	if err := store.Update(members[0].ID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr(deadSeat)}); err != nil {
		t.Fatalf("update work: %v", err)
	}

	_, done, err := workflowInputCompleteIn(store, step, []string{"homeops__homeops-luna-gc-9b2b0a"})
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if done {
		t.Fatal("done = true for a member held by a sibling seat whose step was reopened, want false")
	}
}

// A reopened step may keep only gc.session_id as provenance; a member whose
// assignee is that session id is still held by this workflow's own seat.
func TestWorkflowInputDoneFalseWhenMemberHeldBySessionIDOnlyProvenance(t *testing.T) {
	store, root, step := seedDoneWorkflow(t, "open")
	const deadSessionID = "gc-5g2aze"
	if _, err := store.Create(beads.Bead{Title: "claim input", Status: "open", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:        root.ID,
		beadmeta.ContinuationGroupMetadataKey: "pool-workflow",
		beadmeta.RoutedToMetadataKey:          "rig/worker",
		beadmeta.SessionIDMetadataKey:         deadSessionID,
	}}); err != nil {
		t.Fatalf("create reopened claim step: %v", err)
	}
	members, err := convoy.MembersIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, root.Metadata[beadmeta.InputConvoyIDMetadataKey], true)
	if err != nil || len(members) != 1 {
		t.Fatalf("convoy.Members = %d, %v; want 1 member", len(members), err)
	}
	if err := store.Update(members[0].ID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr(deadSessionID)}); err != nil {
		t.Fatalf("update work: %v", err)
	}

	_, done, err := workflowInputCompleteIn(store, step, []string{"homeops__homeops-luna-gc-9b2b0a"})
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if done {
		t.Fatal("done = true for a member held by a seat named only by gc.session_id provenance, want false")
	}
}

func TestWorkflowInputDoneFalseWhenMemberAssignedToIdentityCandidate(t *testing.T) {
	store, root, _ := seedDoneWorkflow(t, "handed_off")
	convoyID := root.Metadata[beadmeta.InputConvoyIDMetadataKey]
	members, err := convoy.MembersIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, convoyID, true)
	if err != nil {
		t.Fatalf("convoy.Members: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("members = %d, want 1", len(members))
	}
	if err := store.Update(members[0].ID, beads.UpdateOpts{Assignee: strPtr("gastown__polecat-gc-xxxx")}); err != nil {
		t.Fatalf("update work: %v", err)
	}
	_, done, err := workflowInputCompleteIn(store, root, []string{"gastown__polecat-gc-xxxx"})
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if done {
		t.Fatal("done = true for a member assigned to one of identityCandidates, want false")
	}
}

func TestWorkflowInputDoneFalseWhenMemberUnassignedOpen(t *testing.T) {
	store, root, _ := seedDoneWorkflow(t, "open")
	_, done, err := workflowInputCompleteIn(store, root, []string{"gastown__polecat-gc-xxxx"})
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if done {
		t.Fatal("done = true for an unassigned open member, want false")
	}
}

// In the mol-do-work builder workflow only an unassigned stage=built member has
// left the builder lane; blocked members and holds wait because lifting a hold
// revives them.
func TestWorkflowInputDoneTreatsBuiltAsSettledAndWaitsForBlockedOrHeld(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply beads.UpdateOpts
		want  bool
	}{
		{"stage built waiting for closer", beads.UpdateOpts{Metadata: map[string]string{"stage": "built"}}, true},
		{"blocked status waits", beads.UpdateOpts{Status: strPtr("blocked")}, false},
		{"dispatch hold waits", beads.UpdateOpts{Labels: []string{beadmeta.HoldMayorLabel}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, root, _ := seedDoneWorkflow(t, "open")
			members, err := convoy.MembersIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, root.Metadata[beadmeta.InputConvoyIDMetadataKey], true)
			if err != nil || len(members) != 1 {
				t.Fatalf("convoy.Members = %d, %v; want 1 member", len(members), err)
			}
			if err := store.Update(members[0].ID, tc.apply); err != nil {
				t.Fatalf("update work: %v", err)
			}
			_, done, err := workflowInputCompleteIn(store, root, []string{"gastown__polecat-gc-xxxx"})
			if err != nil {
				t.Fatalf("workflowInputDone: %v", err)
			}
			if done != tc.want {
				t.Fatalf("done = %v for %s, want %v", done, tc.name, tc.want)
			}
		})
	}
}

// A built bead sent back for rework (stage cleared, still unassigned) is a
// genuinely waiting member again: its step must be kept, not retired.
func TestWorkflowInputDoneKeepsStepWhenBuiltBeadReturnsForRework(t *testing.T) {
	store, root, _ := seedDoneWorkflow(t, "open")
	members, err := convoy.MembersIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, root.Metadata[beadmeta.InputConvoyIDMetadataKey], true)
	if err != nil || len(members) != 1 {
		t.Fatalf("convoy.Members = %d, %v; want 1 member", len(members), err)
	}
	if err := store.Update(members[0].ID, beads.UpdateOpts{Metadata: map[string]string{"stage": "built"}}); err != nil {
		t.Fatalf("mark built: %v", err)
	}
	if _, done, err := workflowInputCompleteIn(store, root, nil); err != nil || !done {
		t.Fatalf("built member done = %v, %v; want true", done, err)
	}
	if err := store.Update(members[0].ID, beads.UpdateOpts{UnsetMetadata: []string{"stage"}}); err != nil {
		t.Fatalf("clear stage for rework: %v", err)
	}
	_, done, err := workflowInputCompleteIn(store, root, nil)
	if err != nil {
		t.Fatalf("workflowInputDone: %v", err)
	}
	if done {
		t.Fatal("done = true after stage=built was cleared for rework, want false")
	}
}

// The member-state rules apply to an unassigned member when the root declares
// the settlement rule: blocked and held members wait even when their metadata
// matches the rule, assigned members follow the handoff rule, and a workflow
// without the rule keeps a built member waiting.
func settleKey(enabled bool) string {
	if enabled {
		return "stage"
	}
	return ""
}

func settleValue(enabled bool) string {
	if enabled {
		return "built"
	}
	return ""
}

func TestWorkflowInputMembersSettledBuilderStates(t *testing.T) {
	built := map[string]string{"stage": "built"}
	for _, tc := range []struct {
		name    string
		member  beads.Bead
		builder bool
		want    bool
	}{
		{"built unassigned with rule", beads.Bead{Status: "open", Metadata: built}, true, true},
		{"built unassigned without rule", beads.Bead{Status: "open", Metadata: built}, false, false},
		{"blocked status waits even when settled metadata is present", beads.Bead{Status: "blocked", Metadata: built}, true, false},
		{"blocked source status waits even when settled metadata is present", beads.Bead{Status: "open", SourceStatus: "blocked", Metadata: built}, true, false},
		{"hold:mayor waits even when settled metadata is present", beads.Bead{Status: "open", Labels: []string{beadmeta.HoldMayorLabel}, Metadata: built}, true, false},
		{"hold:external waits even when settled metadata is present", beads.Bead{Status: "open", Labels: []string{beadmeta.HoldExternalLabel}, Metadata: built}, true, false},
		{"blocked assigned to another lane waits", beads.Bead{Status: "blocked", Assignee: "worker-2", Metadata: built}, true, false},
		{"built assigned to us", beads.Bead{Status: "open", Assignee: "worker-1", Metadata: built}, true, false},
		{"built assigned to another lane", beads.Bead{Status: "open", Assignee: "worker-2", Metadata: built}, true, true},
		{"blocked assigned to us", beads.Bead{Status: "blocked", Assignee: "worker-1"}, true, false},
		{"held assigned to us", beads.Bead{Status: "open", Assignee: "worker-1", Labels: []string{beadmeta.HoldMayorLabel}}, true, false},
		{"rework open unassigned", beads.Bead{Status: "open"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := workflowInputMembersSettled([]beads.Bead{tc.member}, []string{"worker-1"}, func() ([]string, error) { return nil, nil }, settleKey(tc.builder), settleValue(tc.builder))
			if err != nil {
				t.Fatalf("workflowInputMembersSettled: %v", err)
			}
			if got != tc.want {
				t.Fatalf("workflowInputMembersSettled = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWorkflowInputMembersSettledNilIdentityUsesWorkflowSeats(t *testing.T) {
	got, err := workflowInputMembersSettled(
		[]beads.Bead{{Status: "open", Assignee: "worker-2"}},
		nil,
		func() ([]string, error) { return []string{"worker-2"}, nil },
		"stage", "built",
	)
	if err != nil {
		t.Fatalf("workflowInputMembersSettled: %v", err)
	}
	if got {
		t.Fatal("nil identityCandidates treated a workflow seat as handed off, want waiting")
	}
}

// A workflow without a declared settlement rule and a drain item root carrying
// inherited settlement metadata both keep a built member waiting.
func TestWorkflowInputDoneLeavesNonBuilderAndDrainBuiltMembersPending(t *testing.T) {
	for _, tc := range []struct {
		name   string
		update beads.UpdateOpts
	}{
		{"no settlement rule", beads.UpdateOpts{Metadata: map[string]string{beadmeta.FormulaNameMetadataKey: "some-other-formula", workflowInputSettleKeyMetadataKey: "", workflowInputSettleValueMetadataKey: ""}}},
		{"drain item root inherits rule", beads.UpdateOpts{Metadata: map[string]string{beadmeta.DrainControlIDMetadataKey: "drain-control-1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, root, _ := seedDoneWorkflow(t, "open")
			if err := store.Update(root.ID, tc.update); err != nil {
				t.Fatalf("update root: %v", err)
			}
			root, err := store.Get(root.ID)
			if err != nil {
				t.Fatalf("refetch root: %v", err)
			}
			members, err := convoy.MembersIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, root.Metadata[beadmeta.InputConvoyIDMetadataKey], true)
			if err != nil || len(members) != 1 {
				t.Fatalf("convoy.Members = %d, %v; want 1 member", len(members), err)
			}
			if err := store.Update(members[0].ID, beads.UpdateOpts{Metadata: map[string]string{"stage": "built"}}); err != nil {
				t.Fatalf("mark built: %v", err)
			}
			_, done, err := workflowInputCompleteIn(store, root, nil)
			if err != nil {
				t.Fatalf("workflowInputDone: %v", err)
			}
			if done {
				t.Fatalf("done = true for %s built member, want pending", tc.name)
			}
		})
	}
}

// Claim-time retirement drops a built member's step (closing its workflow) and
// keeps the step of a genuinely waiting open member.
func TestHookRetireDoneWorkflowRetiresBuiltAndKeepsWaiting(t *testing.T) {
	store := beads.NewMemStore()
	builtRoot, builtStep := seedWorkflowInStore(t, store, beads.Bead{Metadata: map[string]string{"stage": "built"}})
	waitRoot, waitStep := seedWorkflowInStore(t, store, beads.Bead{})

	ops := hookClaimOps{
		InputVerdict: func(ctx context.Context, _ string, _ []string, candidate beads.Bead, ids []string, prove workflowInputAbsenceProver) (workflowInputVerdict, error) {
			return workflowInputDone(ctx, beadstest.Work(store), candidate, ids, prove)
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			return skipDoneWorkflow(context.Background(), store, verdict.RootID)
		},
	}
	opts := hookClaimOptions{Assignee: "worker-1", RouteTargets: []string{"rig/worker"}}
	kept := scanAndRetire([]beads.Bead{builtStep, waitStep}, opts, ops, io.Discard)
	if len(kept) != 1 || kept[0].ID != waitStep.ID {
		t.Fatalf("kept = %v, want only waiting step %s", kept, waitStep.ID)
	}
	for _, id := range []string{builtRoot.ID, builtStep.ID} {
		got, err := store.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status != "closed" || got.Metadata[beadmeta.OutcomeMetadataKey] != beadmeta.OutcomeSkipped {
			t.Fatalf("%s status=%q outcome=%q, want closed/skipped", id, got.Status, got.Metadata[beadmeta.OutcomeMetadataKey])
		}
	}
	for _, id := range []string{waitRoot.ID, waitStep.ID} {
		got, err := store.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status == "closed" {
			t.Fatalf("waiting workflow bead %s was closed, want open", id)
		}
	}
}

func TestSkipDoneWorkflowClosesRootAndSteps(t *testing.T) {
	store, root, step := seedDoneWorkflow(t, "closed")
	if err := store.Update(step.ID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")}); err != nil {
		t.Fatalf("update step: %v", err)
	}

	if err := skipDoneWorkflow(context.Background(), store, root.ID); err != nil {
		t.Fatalf("skipDoneWorkflow: %v", err)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := store.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status != "closed" {
			t.Fatalf("%s status = %q, want closed", id, got.Status)
		}
		if got.Metadata[beadmeta.OutcomeMetadataKey] != beadmeta.OutcomeSkipped {
			t.Fatalf("%s gc.outcome = %q, want skipped", id, got.Metadata[beadmeta.OutcomeMetadataKey])
		}
	}
}

func TestDoHookClaimSkipsWorkflowWhoseInputIsDone(t *testing.T) {
	candidates := []beads.Bead{{
		ID:     "root-1",
		Status: "open",
		Metadata: map[string]string{
			beadmeta.KindMetadataKey:          beadmeta.KindWorkflow,
			beadmeta.InputConvoyIDMetadataKey: "convoy-1",
			beadmeta.RoutedToMetadataKey:      "worker",
		},
	}}
	output, err := json.Marshal(candidates)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	claimed := false
	skipped := ""
	drained := false
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) { return string(output), nil },
		Claim: func(_ context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
			claimed = true
			return beads.Bead{ID: beadID, Assignee: assignee}, true, nil
		},
		InputVerdict: func(_ context.Context, _ string, _ []string, _ beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			return workflowInputVerdict{RootID: "root-1", State: workflowInputComplete}, nil
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			skipped = verdict.RootID
			return nil
		},
		DrainAck: func(io.Writer) error {
			drained = true
			return nil
		},
	}

	var stdout, stderr bytes.Buffer
	code := doHookClaim("query", "/rig", hookClaimOptions{
		Assignee:     "worker-1",
		RouteTargets: []string{"worker"},
		DrainAck:     true,
		JSON:         true,
	}, ops, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("doHookClaim = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if claimed {
		t.Fatal("claimed a workflow whose input convoy work is already terminal")
	}
	if skipped != "root-1" {
		t.Fatalf("skipped root = %q, want root-1", skipped)
	}
	if !drained {
		t.Fatal("no-work drain not acknowledged after skipping the done workflow")
	}
	if !strings.Contains(stdout.String(), `"reason":"no_work"`) {
		t.Fatalf("stdout = %q, want no_work drain", stdout.String())
	}
}

func TestDoHookClaimSkipsExistingAssignmentWhoseInputIsDone(t *testing.T) {
	// The per-seat treadmill: the seat already holds an in_progress step of a
	// molecule whose work finished elsewhere. The hook must not hand that step
	// back as existing_assignment; it must close the molecule and drain.
	candidates := []beads.Bead{{
		ID:       "step-1",
		Status:   "in_progress",
		Assignee: "worker-1",
		Metadata: map[string]string{
			beadmeta.RootBeadIDMetadataKey:        "root-1",
			beadmeta.ContinuationGroupMetadataKey: "pool-workflow",
			beadmeta.RoutedToMetadataKey:          "worker",
		},
	}}
	output, err := json.Marshal(candidates)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	skipped := ""
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) { return string(output), nil },
		Claim: func(_ context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, bool, error) {
			t.Fatalf("unexpected claim of %s", beadID)
			return beads.Bead{}, false, nil
		},
		InputVerdict: func(_ context.Context, _ string, _ []string, _ beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			return workflowInputVerdict{RootID: "root-1", State: workflowInputComplete}, nil
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			skipped = verdict.RootID
			return nil
		},
		DrainAck: func(io.Writer) error { return nil },
	}

	var stdout, stderr bytes.Buffer
	code := doHookClaim("query", "/rig", hookClaimOptions{
		Assignee:     "worker-1",
		RouteTargets: []string{"worker"},
		DrainAck:     true,
		JSON:         true,
	}, ops, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("doHookClaim = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if skipped != "root-1" {
		t.Fatalf("skipped root = %q, want root-1", skipped)
	}
	if strings.Contains(stdout.String(), "existing_assignment") {
		t.Fatalf("stdout = %q, handed back a step of a done workflow", stdout.String())
	}
	if !strings.Contains(stdout.String(), `"reason":"no_work"`) {
		t.Fatalf("stdout = %q, want no_work drain", stdout.String())
	}
}

// TestDoHookClaimOwnDrainStepRetiredDrainsInsteadOfClaimingFreshWork pins
// gc-snsf.204: when the session's own drain step is retired because its
// workflow's input convoy work is already terminal, the hook drains. It must
// not fall through to a routed bead the work query also returned, which handed
// a draining session new work at the end of its burst window.
func TestDoHookClaimOwnDrainStepRetiredDrainsInsteadOfClaimingFreshWork(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stepRef     string
		wantClaimed string
		wantDrained bool
		lastClaim   string // what current code reads off a pool seat (gc-snsf.416)
	}{
		{name: "drain step drains", stepRef: "mol-do-work.drain", wantDrained: true},
		{name: "other step still claims fresh work", stepRef: "mol-do-work.do-work", wantClaimed: "fresh-1"},
		{name: "pool seat with a last claim drains", stepRef: "mol-do-work.drain", wantDrained: true, lastClaim: "own-work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidates := []beads.Bead{
				{
					ID:       "drain-1",
					Status:   "open",
					Assignee: "worker-1",
					Metadata: map[string]string{
						beadmeta.RootBeadIDMetadataKey: "root-1",
						beadmeta.StepRefMetadataKey:    tc.stepRef,
					},
				},
				{
					ID:     "fresh-1",
					Status: "open",
					Metadata: map[string]string{
						beadmeta.RoutedToMetadataKey: "worker",
					},
				},
			}
			output, err := json.Marshal(candidates)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			own := beads.NewMemStoreFrom(0, []beads.Bead{
				{ID: "own-work", Status: "closed", Metadata: map[string]string{
					beadmeta.RootBeadIDMetadataKey: "root-1",
					beadmeta.StepRefMetadataKey:    "mol-do-work.do-work",
				}},
				candidates[0],
			}, nil)
			claimedID := ""
			drained := false
			ops := hookClaimOps{
				Runner:        func(string, string) (string, error) { return string(output), nil },
				WorkflowStore: func(context.Context, string, []string, string, string) beads.Store { return own },
				Claim: func(_ context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
					claimedID = beadID
					return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
				},
				InputVerdict: func(_ context.Context, _ string, _ []string, candidate beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
					if candidate.ID == "drain-1" {
						return workflowInputVerdict{RootID: "root-1", State: workflowInputComplete}, nil
					}
					return workflowInputVerdict{}, nil
				},
				RetireWorkflow: func(context.Context, string, []string, workflowInputVerdict) error { return nil },
				DrainAck: func(io.Writer) error {
					drained = true
					return nil
				},
				ListContinuation: func(_ context.Context, _ string, _ []string, _, _ string) ([]beads.Bead, error) {
					return nil, nil
				},
				AssignContinuation: func(_ context.Context, _ string, _ []string, _, _ string) error { return nil },
				ResolveWorkBranch:  func(hookClaimWorkTree) string { return "" },
				StampWorkMeta: func(_ context.Context, _ string, _ []string, _, _ string, _ map[string]string) error {
					return nil
				},
				PublishRunMap: func(_, _ string, _ ...string) error { return nil },
			}

			var stdout, stderr bytes.Buffer
			code := doHookClaim("query", "/rig", hookClaimOptions{
				Assignee:     "worker-1",
				RouteTargets: []string{"worker"},
				DrainAck:     true,
				JSON:         true,
				PoolSeat:     hookPoolSeat{LastClaim: tc.lastClaim},
			}, ops, &stdout, &stderr)

			if code != 0 {
				t.Fatalf("doHookClaim = %d, want 0 (stderr=%q)", code, stderr.String())
			}
			if claimedID != tc.wantClaimed {
				t.Fatalf("claimed = %q, want %q (stdout=%q)", claimedID, tc.wantClaimed, stdout.String())
			}
			if drained != tc.wantDrained {
				t.Fatalf("drain acknowledged = %v, want %v", drained, tc.wantDrained)
			}
			if tc.wantDrained && !strings.Contains(stdout.String(), `"reason":"no_work"`) {
				t.Fatalf("stdout = %q, want no_work drain", stdout.String())
			}
		})
	}
}

func TestDoHookClaimStillClaimsWhenInputNotDone(t *testing.T) {
	candidates := []beads.Bead{{
		ID:     "root-1",
		Status: "open",
		Metadata: map[string]string{
			beadmeta.KindMetadataKey:          beadmeta.KindWorkflow,
			beadmeta.InputConvoyIDMetadataKey: "convoy-1",
			beadmeta.RoutedToMetadataKey:      "worker",
		},
	}}
	output, err := json.Marshal(candidates)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	claimedID := ""
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) { return string(output), nil },
		Claim: func(_ context.Context, _ string, _ []string, beadID, assignee string) (beads.Bead, bool, error) {
			claimedID = beadID
			return beads.Bead{ID: beadID, Assignee: assignee, Status: "in_progress"}, true, nil
		},
		InputVerdict: func(_ context.Context, _ string, _ []string, _ beads.Bead, _ []string, _ workflowInputAbsenceProver) (workflowInputVerdict, error) {
			return workflowInputVerdict{RootID: "root-1"}, nil
		},
		RetireWorkflow: func(_ context.Context, _ string, _ []string, verdict workflowInputVerdict) error {
			t.Fatalf("unexpected retirement of %s", verdict.RootID)
			return nil
		},
		ListContinuation: func(_ context.Context, _ string, _ []string, _, _ string) ([]beads.Bead, error) {
			return nil, nil
		},
		AssignContinuation: func(_ context.Context, _ string, _ []string, _, _ string) error { return nil },
		ResolveWorkBranch:  func(hookClaimWorkTree) string { return "" },
		StampWorkMeta: func(_ context.Context, _ string, _ []string, _, _ string, _ map[string]string) error {
			return nil
		},
		PublishRunMap: func(_, _ string, _ ...string) error { return nil },
	}

	var stdout, stderr bytes.Buffer
	code := doHookClaim("query", "/rig", hookClaimOptions{
		Assignee:     "worker-1",
		RouteTargets: []string{"worker"},
		JSON:         true,
	}, ops, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("doHookClaim = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if claimedID != "root-1" {
		t.Fatalf("claimed = %q, want root-1", claimedID)
	}
}

// TestSkipDoneWorkflowPreservesRecordedOutcomesAndExistingMetadata pins the
// done retirement's write shape: an already-terminal step keeps the outcome it
// recorded, the open step and the root gain exactly the skipped disposition
// and its close_reason, and every metadata key they carried before survives.
func TestSkipDoneWorkflowPreservesRecordedOutcomesAndExistingMetadata(t *testing.T) {
	store, root, step := seedDoneWorkflow(t, "closed")
	finished, err := store.Create(beads.Bead{Title: "finished step", Assignee: "worker-old", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey: root.ID,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(finished.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadata(finished.ID, beadmeta.OutcomeMetadataKey, beadmeta.OutcomePass); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadata(step.ID, "gc.attempt", "2"); err != nil {
		t.Fatal(err)
	}

	if err := skipDoneWorkflow(context.Background(), store, root.ID); err != nil {
		t.Fatalf("skipDoneWorkflow: %v", err)
	}

	fin, err := store.Get(finished.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fin.Metadata[beadmeta.OutcomeMetadataKey] != beadmeta.OutcomePass {
		t.Errorf("the finished step's recorded outcome = %q, want %s; terminal beads keep what they recorded", fin.Metadata[beadmeta.OutcomeMetadataKey], beadmeta.OutcomePass)
	}
	if fin.Metadata["close_reason"] == hookSkipDoneWorkflowCloseReason {
		t.Errorf("the finished step %s was stamped with the skip close_reason; terminal beads are not rewritten", finished.ID)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := store.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status != "closed" {
			t.Errorf("%s status = %q, want closed", id, got.Status)
		}
		if got.Metadata[beadmeta.OutcomeMetadataKey] != beadmeta.OutcomeSkipped {
			t.Errorf("%s gc.outcome = %q, want %s", id, got.Metadata[beadmeta.OutcomeMetadataKey], beadmeta.OutcomeSkipped)
		}
		if got.Metadata["close_reason"] != hookSkipDoneWorkflowCloseReason {
			t.Errorf("%s close_reason = %q, want %q", id, got.Metadata["close_reason"], hookSkipDoneWorkflowCloseReason)
		}
	}
	if got, _ := store.Get(step.ID); got.Metadata["gc.attempt"] != "2" {
		t.Errorf("the open step's pre-existing metadata was clobbered (gc.attempt = %q, want \"2\")", got.Metadata["gc.attempt"])
	}
	if got, _ := store.Get(root.ID); got.Metadata[beadmeta.InputConvoyIDMetadataKey] == "" {
		t.Errorf("the root's input convoy id was clobbered by the skip close")
	}
}

// seedSplitWorkflow adds a workflow whose root and step live in graph and whose
// input convoy and tracked work bead live in work, the split-store shape of a
// graph.v2 formula.
func seedSplitWorkflow(t *testing.T, graph beads.GraphStore, work beads.WorkStore, member beads.Bead) (root, step, workBead beads.Bead) {
	t.Helper()
	workBead, err := work.Create(member)
	if err != nil {
		t.Fatalf("create work: %v", err)
	}
	conv, err := work.Create(beads.Bead{Title: "input convoy", Type: "convoy"})
	if err != nil {
		t.Fatalf("create convoy: %v", err)
	}
	if err := convoy.TrackItemIn(convoy.MemberClasses{Convoy: work}, conv.ID, workBead.ID); err != nil {
		t.Fatalf("track: %v", err)
	}
	root, err = graph.Create(beads.Bead{Title: "mol", Metadata: map[string]string{
		beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
		workflowInputSettleKeyMetadataKey:   "stage",
		workflowInputSettleValueMetadataKey: "built",
		beadmeta.InputConvoyIDMetadataKey:   conv.ID,
		beadmeta.RoutedToMetadataKey:        "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create root: %v", err)
	}
	step, err = graph.Create(beads.Bead{Title: "Load context", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:        root.ID,
		beadmeta.ContinuationGroupMetadataKey: "pool-workflow",
		beadmeta.RoutedToMetadataKey:          "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create step: %v", err)
	}
	return root, step, workBead
}

// The controller sweep retires a settled workflow without a claim, across the
// split graph and work stores: a built member's root and step close, while a
// genuinely waiting member's root and step stay open.
func TestWorkflowInputSweepRetiresBuiltInputAcrossSplitStores(t *testing.T) {
	c := newGateLaneCity(t)
	stores := c.cr.cityStores()
	graph, work := stores.Graph(), stores.Work()
	builtRoot, builtStep, builtWork := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "the work", Metadata: map[string]string{"stage": "built"}})
	waitRoot, waitStep, _ := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "waiting work"})

	report := c.cr.retireSettledInputWorkflows(context.Background())
	if report.Retired != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 retired and no failures", report)
	}
	for _, id := range []string{builtRoot.ID, builtStep.ID} {
		got, err := graph.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status != "closed" || got.Metadata[beadmeta.OutcomeMetadataKey] != beadmeta.OutcomeSkipped {
			t.Fatalf("%s status=%q outcome=%q, want closed/skipped", id, got.Status, got.Metadata[beadmeta.OutcomeMetadataKey])
		}
	}
	for _, id := range []string{waitRoot.ID, waitStep.ID} {
		got, err := graph.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status == "closed" {
			t.Fatalf("waiting workflow bead %s was closed, want open", id)
		}
	}
	gotWork, err := work.Get(builtWork.ID)
	if err != nil {
		t.Fatalf("get work %s: %v", builtWork.ID, err)
	}
	if gotWork.Status == "closed" || gotWork.Metadata["stage"] != "built" {
		t.Fatalf("built work bead = status %q stage %q, want open at stage=built", gotWork.Status, gotWork.Metadata["stage"])
	}
}

// A live-owned in_progress step keeps its workflow open: the sweep only acts on
// idle subtrees.
func TestWorkflowInputSweepSkipsLiveOwnedInProgressStep(t *testing.T) {
	c := newGateLaneCity(t)
	stores := c.cr.cityStores()
	graph, work := stores.Graph(), stores.Work()
	root, step, _ := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "the work", Metadata: map[string]string{"stage": "built"}})
	if err := graph.Update(step.ID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")}); err != nil {
		t.Fatalf("claim step: %v", err)
	}
	report := c.cr.retireSettledInputWorkflows(context.Background())
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement while a step is live-owned", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := graph.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status == "closed" {
			t.Fatalf("%s was closed under a live owner", id)
		}
	}
}

// claimOnSubtreeReadStore claims the step when the sweep re-reads the subtree,
// modeling a concurrent claim between the candidate scan and retirement.
type claimOnSubtreeReadStore struct {
	*beads.MemStore
	stepID string
	once   sync.Once
}

func (s *claimOnSubtreeReadStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.Metadata[beadmeta.RootBeadIDMetadataKey] != "" && q.IncludeClosed {
		s.once.Do(func() {
			_ = s.Update(s.stepID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")})
		})
	}
	return s.MemStore.List(q)
}

func TestWorkflowInputSweepSkipsConcurrentlyClaimedStep(t *testing.T) {
	base := beads.NewMemStore()
	store := &claimOnSubtreeReadStore{MemStore: base}
	graph := beads.GraphStore{Store: store}
	work := beads.WorkStore{Store: store}
	root, step, _ := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "the work", Metadata: map[string]string{"stage": "built"}})
	store.stepID = step.ID
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: work}, &report)
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement after a concurrent claim", report)
	}
	gotStep, err := base.Get(step.ID)
	if err != nil {
		t.Fatalf("get step: %v", err)
	}
	if gotStep.Status != "in_progress" || gotStep.Assignee != "worker-1" {
		t.Fatalf("step = status %q assignee %q, want the concurrent claim kept", gotStep.Status, gotStep.Assignee)
	}
	gotRoot, err := base.Get(root.ID)
	if err != nil || gotRoot.Status == "closed" {
		t.Fatalf("root = %+v, %v; want open", gotRoot, err)
	}
}

// claimBetweenCheckAndCloseStore claims the step when the sweep applies its
// guarded batch, so the batch must lose the revision race and leave the step
// to the live worker.
type claimBetweenCheckAndCloseStore struct {
	*beads.MemStore
	stepID string
	once   sync.Once
}

func (s *claimBetweenCheckAndCloseStore) ApplyGuarded(ctx context.Context, b beads.GuardedBatch) (beads.GuardedResult, error) {
	s.once.Do(func() {
		_ = s.Update(s.stepID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")})
	})
	return s.MemStore.ApplyGuarded(ctx, b)
}

func TestWorkflowInputSweepSkipsClaimBetweenCheckAndClose(t *testing.T) {
	base := beads.NewMemStore()
	store := &claimBetweenCheckAndCloseStore{MemStore: base}
	graph := beads.GraphStore{Store: store}
	work := beads.WorkStore{Store: store}
	root, step, _ := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "the work", Metadata: map[string]string{"stage": "built"}})
	store.stepID = step.ID
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: work}, &report)
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement when a claim wins the close race", report)
	}
	gotStep, err := base.Get(step.ID)
	if err != nil {
		t.Fatalf("get step: %v", err)
	}
	if gotStep.Status != "in_progress" || gotStep.Assignee != "worker-1" {
		t.Fatalf("step = status %q assignee %q, want the concurrent claim kept", gotStep.Status, gotStep.Assignee)
	}
	gotRoot, err := base.Get(root.ID)
	if err != nil || gotRoot.Status == "closed" {
		t.Fatalf("root = %+v, %v; want open", gotRoot, err)
	}
}

// A quiescent city and a canceled pass read nothing and retire nothing.
func TestWorkflowInputSweepQuiescentAndCanceled(t *testing.T) {
	c := newGateLaneCity(t)
	stores := c.cr.cityStores()
	graph, work := stores.Graph(), stores.Work()
	root, step, _ := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "the work", Metadata: map[string]string{"stage": "built"}})
	c.cr.beadsQuiescent.Store(true)
	if report := c.cr.retireSettledInputWorkflows(context.Background()); report.Scanned != 0 || report.Retired != 0 {
		t.Fatalf("quiescent report = %+v, want no reads", report)
	}
	c.cr.beadsQuiescent.Store(false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if report := c.cr.retireSettledInputWorkflows(ctx); report.Retired != 0 {
		t.Fatalf("canceled report = %+v, want no retirement", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := graph.Get(id)
		if err != nil || got.Status == "closed" {
			t.Fatalf("%s = %+v, %v; want open", id, got, err)
		}
	}
}

// A later claim winning the guarded close batch refuses the whole batch, so
// earlier steps already read as idle stay open and the workflow is not left
// half closed.
type claimOnGuardedBatchStore struct {
	*beads.MemStore
	claimID string
	once    sync.Once
}

func (s *claimOnGuardedBatchStore) ApplyGuarded(ctx context.Context, b beads.GuardedBatch) (beads.GuardedResult, error) {
	s.once.Do(func() {
		_ = s.Update(s.claimID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")})
	})
	return s.MemStore.ApplyGuarded(ctx, b)
}

func TestWorkflowInputSweepDoesNotPartiallyCloseSubtree(t *testing.T) {
	base := beads.NewMemStore()
	store := &claimOnGuardedBatchStore{MemStore: base}
	graph := beads.GraphStore{Store: store}
	work := beads.WorkStore{Store: store}
	root, firstStep, _ := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "the work", Metadata: map[string]string{"stage": "built"}})
	secondStep, err := graph.Create(beads.Bead{Title: "Later step", Metadata: map[string]string{
		beadmeta.RootBeadIDMetadataKey:        root.ID,
		beadmeta.ContinuationGroupMetadataKey: "pool-workflow",
		beadmeta.RoutedToMetadataKey:          "rig/worker",
	}})
	if err != nil {
		t.Fatalf("create second step: %v", err)
	}
	store.claimID = secondStep.ID
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: work}, &report)
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement when the batch loses a revision race", report)
	}
	for _, id := range []string{root.ID, firstStep.ID} {
		got, err := base.Get(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.Status == "closed" {
			t.Fatalf("%s was closed while another step was claimed; subtree closed partially", id)
		}
	}
	gotSecond, err := base.Get(secondStep.ID)
	if err != nil || gotSecond.Status != "in_progress" || gotSecond.Assignee != "worker-1" {
		t.Fatalf("second step = %+v, %v; want the concurrent claim kept", gotSecond, err)
	}
}

// A shared graph paired with a rig work store is its own sweep scope, so
// settled roots whose input convoy lives in that rig store are retired.
func TestWorkflowInputSweepScopesKeepRigWorkPairingOnSharedGraph(t *testing.T) {
	c := newGateLaneCity(t, "myrig")
	stores := c.cr.cityStores()
	graph := stores.Graph()
	rigWork, ok := stores.Rig("myrig")
	if !ok {
		t.Fatal("myrig work store not found")
	}
	scopes := c.cr.workflowInputSweepScopes()
	if len(scopes) != 2 {
		t.Fatalf("scopes = %d (%+v), want city and myrig", len(scopes), scopes)
	}
	if !beads.SameStore(scopes[0].graph, scopes[1].graph) || beads.SameStore(scopes[0].work, scopes[1].work) {
		t.Fatalf("scope pair = %+v, want shared graph with distinct work stores", scopes)
	}
	root, rootStep, _ := seedSplitWorkflow(t, graph, rigWork, beads.Bead{Title: "rig work", Metadata: map[string]string{"stage": "built"}})
	report := c.cr.retireSettledInputWorkflows(context.Background())
	if report.Retired != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want the rig workflow retired", report)
	}
	for _, id := range []string{root.ID, rootStep.ID} {
		got, err := graph.Get(id)
		if err != nil || got.Status != "closed" {
			t.Fatalf("rig workflow %s = %+v, %v; want closed", id, got, err)
		}
	}
}

// A root marked only by gc.formula_contract=graph.v2 (no gc.kind=workflow) is
// still listed and retired by the sweep.
func TestWorkflowInputSweepRetiresGraphV2OnlyRoot(t *testing.T) {
	store := beads.NewMemStore()
	work, err := store.Create(beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
	if err != nil {
		t.Fatal(err)
	}
	conv, err := store.Create(beads.Bead{Title: "input convoy", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := convoy.TrackItemIn(convoy.MemberClasses{Convoy: beadstest.Work(store)}, conv.ID, work.ID); err != nil {
		t.Fatal(err)
	}
	root, err := store.Create(beads.Bead{Title: "graph v2 root", Metadata: map[string]string{
		beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
		workflowInputSettleKeyMetadataKey:   "stage",
		workflowInputSettleValueMetadataKey: "built",
		beadmeta.InputConvoyIDMetadataKey:   conv.ID,
	}})
	if err != nil {
		t.Fatal(err)
	}
	step, err := store.Create(beads.Bead{Title: "step", Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: root.ID}})
	if err != nil {
		t.Fatal(err)
	}
	graph := beads.GraphStore{Store: store}
	workHandle := beads.WorkStore{Store: store}
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: workHandle}, &report)
	if report.Retired != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want the graph.v2-only root retired", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := store.Get(id)
		if err != nil || got.Status != "closed" || got.Metadata["close_reason"] != workflowInputSweepReason {
			t.Fatalf("%s = status %q reason %q, want closed with sweep reason", id, got.Status, got.Metadata["close_reason"])
		}
	}
}

// A resumed pass starting after a root ID skips earlier roots and reaches the
// later ones, so budget expiry cannot starve the tail of a scope forever.
func TestWorkflowInputSweepResumesAfterCursor(t *testing.T) {
	store := beads.NewMemStore()
	graph := beads.GraphStore{Store: store}
	workHandle := beads.WorkStore{Store: store}
	roots := make([]beads.Bead, 0, 2)
	for i := 0; i < 2; i++ {
		root, _, _ := seedSplitWorkflow(t, graph, workHandle, beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
		roots = append(roots, root)
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].ID < roots[j].ID })
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	if completed := cr.retireSettledInputWorkflowsInScopeAfter(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: workHandle}, &report, roots[0].ID); !completed {
		t.Fatal("scope scan did not complete")
	}
	if report.Scanned != 1 || report.Retired != 1 {
		t.Fatalf("report = %+v, want only the later root scanned and retired", report)
	}
	first, err := store.Get(roots[0].ID)
	if err != nil || first.Status == "closed" {
		t.Fatalf("earlier root = %+v, %v; want skipped by cursor and open", first, err)
	}
	second, err := store.Get(roots[1].ID)
	if err != nil || second.Status != "closed" {
		t.Fatalf("later root = %+v, %v; want closed", second, err)
	}
	if cr.workflowInputSweepPos.Scope != "city" || cr.workflowInputSweepPos.RootID != roots[1].ID {
		t.Fatalf("cursor = %+v, want city/%s", cr.workflowInputSweepPos, roots[1].ID)
	}
}

// The sweep has no claiming seat identity, so a member already assigned to the
// seat that will work it must wait rather than read as handed off to another
// lane.
func TestWorkflowInputSweepWaitsForAssignedInput(t *testing.T) {
	store := beads.NewMemStore()
	graph := beads.GraphStore{Store: store}
	workHandle := beads.WorkStore{Store: store}
	root, step, workBead := seedSplitWorkflow(t, graph, workHandle, beads.Bead{Title: "assigned work", Metadata: map[string]string{"stage": "built"}})
	if err := store.Update(workBead.ID, beads.UpdateOpts{Assignee: strPtr("worker-1")}); err != nil {
		t.Fatalf("assign work: %v", err)
	}
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: workHandle}, &report)
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement while a member is assigned", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := store.Get(id)
		if err != nil || got.Status == "closed" {
			t.Fatalf("%s = %+v, %v; want open", id, got, err)
		}
	}
	gotWork, err := store.Get(workBead.ID)
	if err != nil || gotWork.Assignee != "worker-1" || gotWork.Status == "closed" {
		t.Fatalf("assigned work = %+v, %v; want open and assigned", gotWork, err)
	}
}

// A promoted graph.v2 launch root is in_progress with no assignee; the sweep
// must still retire it once its input settles.
func TestWorkflowInputSweepRetiresUnassignedPromotedRoot(t *testing.T) {
	store := beads.NewMemStore()
	graph := beads.GraphStore{Store: store}
	workHandle := beads.WorkStore{Store: store}
	root, step, _ := seedSplitWorkflow(t, graph, workHandle, beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
	if err := store.Update(root.ID, beads.UpdateOpts{Status: strPtr("in_progress")}); err != nil {
		t.Fatalf("promote root: %v", err)
	}
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: workHandle}, &report)
	if report.Retired != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want the promoted root retired", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := store.Get(id)
		if err != nil || got.Status != "closed" {
			t.Fatalf("%s = %+v, %v; want closed", id, got, err)
		}
	}
}

// A subtree above the guarded batch cap is left open, reported once, and not
// counted as a failed pass.
func TestWorkflowInputSweepSkipsOversizedSubtreeOnce(t *testing.T) {
	store := beads.NewMemStore()
	graph := beads.GraphStore{Store: store}
	workHandle := beads.WorkStore{Store: store}
	root, _, _ := seedSplitWorkflow(t, graph, workHandle, beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
	for i := 0; i < beads.MaxGuardedItems; i++ {
		if _, err := graph.Create(beads.Bead{Title: "step", Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: root.ID}}); err != nil {
			t.Fatalf("create step %d: %v", i, err)
		}
	}
	var logs bytes.Buffer
	cr := &CityRuntime{stderr: &logs}
	for pass := 0; pass < 2; pass++ {
		report := workflowInputSweepReport{}
		cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: workHandle}, &report)
		if report.Retired != 0 || report.Failed != 0 {
			t.Fatalf("pass %d report = %+v, want no retire and no failure", pass, report)
		}
	}
	got, err := store.Get(root.ID)
	if err != nil || got.Status == "closed" {
		t.Fatalf("oversized root = %+v, %v; want left open", got, err)
	}
	if got := strings.Count(logs.String(), "skipping "+root.ID); got != 1 {
		t.Fatalf("oversized notice count = %d, want 1; log=%q", got, logs.String())
	}
}

// A member claim after the sweep's candidate check is caught by the live
// recheck inside the guarded close path, leaving root and step open.
type claimMemberOnStepListStore struct {
	*beads.MemStore
	memberID string
	once     sync.Once
}

func (s *claimMemberOnStepListStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.Metadata[beadmeta.RootBeadIDMetadataKey] != "" && q.IncludeClosed {
		s.once.Do(func() {
			_ = s.Update(s.memberID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")})
		})
	}
	return s.MemStore.List(q)
}

func TestWorkflowInputSweepSkipsMemberClaimBeforeClose(t *testing.T) {
	base := beads.NewMemStore()
	store := &claimMemberOnStepListStore{MemStore: base}
	graph := beads.GraphStore{Store: store}
	workHandle := beads.WorkStore{Store: store}
	root, step, workBead := seedSplitWorkflow(t, graph, workHandle, beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
	store.memberID = workBead.ID
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: workHandle}, &report)
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement after the member was claimed", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := base.Get(id)
		if err != nil || got.Status == "closed" {
			t.Fatalf("%s = %+v, %v; want open", id, got, err)
		}
	}
	gotWork, err := base.Get(workBead.ID)
	if err != nil || gotWork.Status != "in_progress" || gotWork.Assignee != "worker-1" {
		t.Fatalf("member = %+v, %v; want the concurrent claim kept", gotWork, err)
	}
}

// A live root assignee keeps the workflow open even when its steps are idle.
func TestWorkflowInputSweepSkipsAssignedRoot(t *testing.T) {
	store := beads.NewMemStore()
	graph := beads.GraphStore{Store: store}
	workHandle := beads.WorkStore{Store: store}
	root, step, _ := seedSplitWorkflow(t, graph, workHandle, beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
	if err := store.Update(root.ID, beads.UpdateOpts{Assignee: strPtr("root-owner")}); err != nil {
		t.Fatalf("assign root: %v", err)
	}
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: workHandle}, &report)
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement while the root is assigned", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := store.Get(id)
		if err != nil || got.Status == "closed" {
			t.Fatalf("%s = %+v, %v; want open", id, got, err)
		}
	}
}

// A member change injected while the guarded batch is being applied must
// refuse the whole batch: the member row is guarded alongside the root/steps.
type claimMemberOnBatchStore struct {
	*beads.MemStore
	memberID string
	once     sync.Once
}

func (s *claimMemberOnBatchStore) ApplyGuarded(ctx context.Context, b beads.GuardedBatch) (beads.GuardedResult, error) {
	s.once.Do(func() {
		_ = s.Update(s.memberID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")})
	})
	return s.MemStore.ApplyGuarded(ctx, b)
}

func TestWorkflowInputSweepSkipsMemberChangeInsideBatch(t *testing.T) {
	base := beads.NewMemStore()
	store := &claimMemberOnBatchStore{MemStore: base}
	graph := beads.GraphStore{Store: store}
	workHandle := beads.WorkStore{Store: store}
	root, step, workBead := seedSplitWorkflow(t, graph, workHandle, beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
	store.memberID = workBead.ID
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: workHandle}, &report)
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement when the member changes inside the batch", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := base.Get(id)
		if err != nil || got.Status == "closed" {
			t.Fatalf("%s = %+v, %v; want open", id, got, err)
		}
	}
	gotWork, err := base.Get(workBead.ID)
	if err != nil || gotWork.Status != "in_progress" || gotWork.Assignee != "worker-1" {
		t.Fatalf("member = %+v, %v; want the concurrent claim kept", gotWork, err)
	}
}

// A rig named city gets a prefixed sweep scope name, so cursor and notice
// keys do not collide with the city scope.
func TestWorkflowInputSweepScopeNamesDoNotCollideWithCityRig(t *testing.T) {
	c := newGateLaneCity(t, "city")
	scopes := c.cr.workflowInputSweepScopes()
	if len(scopes) != 2 {
		t.Fatalf("scopes = %d (%+v), want city and rig:city", len(scopes), scopes)
	}
	if scopes[0].name != "city" || scopes[1].name != "rig:city" {
		t.Fatalf("scope names = %q, %q; want city and rig:city", scopes[0].name, scopes[1].name)
	}
}

// A member change injected between the member guard batch and the graph close
// batch on split stores must refuse the close: the second live verify runs
// immediately before the graph batch.
type changeMemberAfterGuardStore struct {
	*beads.MemStore
	memberID string
	once     sync.Once
}

func (s *changeMemberAfterGuardStore) ApplyGuarded(ctx context.Context, b beads.GuardedBatch) (beads.GuardedResult, error) {
	res, err := s.MemStore.ApplyGuarded(ctx, b)
	if err == nil && strings.Contains(b.Reason, "guard members") {
		s.once.Do(func() {
			_ = s.Update(s.memberID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")})
		})
	}
	return res, err
}

func TestWorkflowInputSweepSkipsSplitStoreMemberChangeAfterGuard(t *testing.T) {
	graphBase := beads.NewMemStore()
	workBase := beads.NewMemStore()
	workStore := &changeMemberAfterGuardStore{MemStore: workBase}
	graph := beads.GraphStore{Store: graphBase}
	work := beads.WorkStore{Store: workStore}
	root, step, workBead := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
	workStore.memberID = workBead.ID
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: work}, &report)
	if report.Retired != 0 {
		t.Fatalf("report = %+v, want no retirement after a member change between split-store batches", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := graphBase.Get(id)
		if err != nil || got.Status == "closed" {
			t.Fatalf("%s = %+v, %v; want open", id, got, err)
		}
	}
	gotWork, err := workBase.Get(workBead.ID)
	if err != nil || gotWork.Status != "in_progress" || gotWork.Assignee != "worker-1" {
		t.Fatalf("member = %+v, %v; want the concurrent claim kept", gotWork, err)
	}
}

// changeMemberOnGraphBatchStore injects a member claim during the graph close
// batch, after the split-store second verify has already returned.
type changeMemberOnGraphBatchStore struct {
	*beads.MemStore
	workStore *beads.MemStore
	memberID  string
	once      sync.Once
}

func (s *changeMemberOnGraphBatchStore) ApplyGuarded(ctx context.Context, b beads.GuardedBatch) (beads.GuardedResult, error) {
	if strings.Contains(b.Reason, "retire ") {
		s.once.Do(func() {
			_ = s.workStore.Update(s.memberID, beads.UpdateOpts{Status: strPtr("in_progress"), Assignee: strPtr("worker-1")})
		})
	}
	return s.MemStore.ApplyGuarded(ctx, b)
}

// Cross-store close is not atomic. A member claim landing inside the graph
// batch after the second live verify is not guarded by graph rows; this test
// pins that known residual window documented in workflow_input_sweep.go.
func TestWorkflowInputSweepSplitStoreMemberChangeInsideGraphBatch(t *testing.T) {
	graphBase := beads.NewMemStore()
	workBase := beads.NewMemStore()
	graphStore := &changeMemberOnGraphBatchStore{MemStore: graphBase, workStore: workBase}
	graph := beads.GraphStore{Store: graphStore}
	work := beads.WorkStore{Store: workBase}
	root, step, workBead := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "built work", Metadata: map[string]string{"stage": "built"}})
	graphStore.memberID = workBead.ID
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: work}, &report)
	if report.Retired != 1 {
		t.Fatalf("report = %+v, want the graph batch retired in the known cross-store window", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := graphBase.Get(id)
		if err != nil || got.Status != "closed" {
			t.Fatalf("%s = %+v, %v; want closed in the known cross-store window", id, got, err)
		}
	}
	gotWork, err := workBase.Get(workBead.ID)
	if err != nil || gotWork.Status != "in_progress" || gotWork.Assignee != "worker-1" {
		t.Fatalf("member = %+v, %v; want the concurrent claim kept", gotWork, err)
	}
}

// The member guard touch must advance the member revision without changing its
// normalized richer status state (SourceStatus, IndefinitelyDeferred), title or
// status.
func TestWorkflowInputSweepMemberGuardPreservesRicherStatus(t *testing.T) {
	store := beads.NewMemStore()
	graph := beads.GraphStore{Store: store}
	work := beads.WorkStore{Store: store}
	root, step, workBead := seedSplitWorkflow(t, graph, work, beads.Bead{
		Title:                "built work",
		Metadata:             map[string]string{"stage": "built"},
		SourceStatus:         "deferred",
		IndefinitelyDeferred: true,
	})
	before, err := store.Get(workBead.ID)
	if err != nil {
		t.Fatalf("get member before sweep: %v", err)
	}
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: work}, &report)
	if report.Retired != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want the workflow retired", report)
	}
	for _, id := range []string{root.ID, step.ID} {
		got, err := store.Get(id)
		if err != nil || got.Status != "closed" {
			t.Fatalf("%s = %+v, %v; want closed", id, got, err)
		}
	}
	got, err := store.Get(workBead.ID)
	if err != nil {
		t.Fatalf("get member after sweep: %v", err)
	}
	if got.Title != before.Title || got.Status != before.Status {
		t.Fatalf("member title/status = %q/%q, want %q/%q", got.Title, got.Status, before.Title, before.Status)
	}
	if got.SourceStatus != "deferred" || !got.IndefinitelyDeferred {
		t.Fatalf("member richer state = source %q deferred %v, want deferred/true", got.SourceStatus, got.IndefinitelyDeferred)
	}
	if got.Revision == before.Revision {
		t.Fatalf("member revision = %d, want it advanced past %d", got.Revision, before.Revision)
	}
	if got.Metadata[beadmeta.InputSweepTouchMetadataKey] == "" {
		t.Fatal("member guard touch metadata is missing")
	}
}

// Each member guard touch must write fresh metadata content (not a stable
// value) and advance the member revision, so bd-backed stores that turn a
// same-value write into a no-op still see a revision change.
func TestWorkflowInputSweepMemberGuardTouchIsFresh(t *testing.T) {
	store := beads.NewMemStore()
	graph := beads.GraphStore{Store: store}
	work := beads.WorkStore{Store: store}
	_, _, firstWork := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "first built work", Metadata: map[string]string{"stage": "built"}})
	_, _, secondWork := seedSplitWorkflow(t, graph, work, beads.Bead{Title: "second built work", Metadata: map[string]string{"stage": "built"}})
	beforeFirst, err := store.Get(firstWork.ID)
	if err != nil {
		t.Fatalf("get first member before sweep: %v", err)
	}
	beforeSecond, err := store.Get(secondWork.ID)
	if err != nil {
		t.Fatalf("get second member before sweep: %v", err)
	}
	cr := &CityRuntime{stderr: io.Discard}
	report := workflowInputSweepReport{}
	cr.retireSettledInputWorkflowsInScope(context.Background(), workflowInputSweepScope{name: "city", graph: graph, work: work}, &report)
	if report.Retired != 2 || report.Failed != 0 {
		t.Fatalf("report = %+v, want both workflows retired", report)
	}
	gotFirst, err := store.Get(firstWork.ID)
	if err != nil {
		t.Fatalf("get first member after sweep: %v", err)
	}
	gotSecond, err := store.Get(secondWork.ID)
	if err != nil {
		t.Fatalf("get second member after sweep: %v", err)
	}
	firstTouch := gotFirst.Metadata[beadmeta.InputSweepTouchMetadataKey]
	secondTouch := gotSecond.Metadata[beadmeta.InputSweepTouchMetadataKey]
	if firstTouch == "" || secondTouch == "" {
		t.Fatalf("guard touch values = %q/%q, want both set", firstTouch, secondTouch)
	}
	if firstTouch == secondTouch {
		t.Fatalf("guard touch values both %q, want a fresh value per touch", firstTouch)
	}
	if gotFirst.Revision <= beforeFirst.Revision || gotSecond.Revision <= beforeSecond.Revision {
		t.Fatalf("revisions = %d/%d from %d/%d, want both advanced", gotFirst.Revision, gotSecond.Revision, beforeFirst.Revision, beforeSecond.Revision)
	}
}
