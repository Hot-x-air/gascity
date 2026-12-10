package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// TestBdByIDClaimRefusesAnExcludedClaimant: `gc bd update <id> --claim` of a
// class-store bead (a workflow step) whose gc.exclude_claimants names this
// session is refused and leaves the bead unclaimed, whichever of the session's
// identities the exclusion names. A session it does not name claims it.
func TestBdByIDClaimRefusesAnExcludedClaimant(t *testing.T) {
	for _, tc := range []struct {
		name, env, value string
	}{
		{"actor", "BEADS_ACTOR", "by-id-tester"},
		{"session id", "GC_SESSION_ID", "gc-wisp-author"},
		{"session name", "GC_SESSION_NAME", "claude-burst-gc-wisp-author"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, classStore := foreignProviderCity(t)
			step := mustCreateClassBead(t, classStore, beads.Bead{Title: "closer step", Type: "task", Status: "open",
				Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "someone-else, " + tc.value}})
			t.Setenv("BEADS_ACTOR", "by-id-tester")
			t.Setenv(tc.env, tc.value)

			var stdout, stderr bytes.Buffer
			code, handled := maybeRouteBdByID(cityPath, "", []string{"update", step.ID, "--claim"}, &stdout, &stderr)
			if !handled || code == 0 {
				t.Fatalf("claiming the excluding %s = (%d, %t), want a refusal: %s%s", step.ID, code, handled, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), beadmeta.ExcludeClaimantsMetadataKey) || !strings.Contains(stderr.String(), step.ID) {
				t.Errorf("the refusal does not name the bead and the key: %s", stderr.String())
			}
			got, err := classStore.Get(step.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "open" || got.Assignee != "" {
				t.Errorf("the refused claim changed %s: status %q, assignee %q", step.ID, got.Status, got.Assignee)
			}
		})
	}

	t.Run("not excluded", func(t *testing.T) {
		cityPath, classStore := foreignProviderCity(t)
		step := mustCreateClassBead(t, classStore, beads.Bead{Title: "closer step", Type: "task", Status: "open",
			Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "gc-wisp-author"}})
		t.Setenv("BEADS_ACTOR", "by-id-tester")
		t.Setenv("GC_SESSION_ID", "gc-wisp-reviewer")

		var stdout, stderr bytes.Buffer
		code, handled := maybeRouteBdByID(cityPath, "", []string{"update", step.ID, "--claim"}, &stdout, &stderr)
		if !handled || code != 0 {
			t.Fatalf("claiming %s as a session it does not exclude = (%d, %t): %s%s", step.ID, code, handled, stdout.String(), stderr.String())
		}
		got, err := classStore.Get(step.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Assignee != "by-id-tester" {
			t.Errorf("%s assignee = %q, want by-id-tester", step.ID, got.Assignee)
		}
	})
}

// TestBdPassthroughClaimRefusesAnExcludedClaimant: a passthrough
// `gc bd update <id> --claim` of a work bead whose gc.exclude_claimants names
// this session is refused before bd runs. Other updates, other sessions and
// beads the store cannot read are left to bd.
func TestBdPassthroughClaimRefusesAnExcludedClaimant(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("BEADS_ACTOR", "gc-wisp-author")
	t.Setenv("GC_SESSION_ID", "gc-wisp-author")
	store := beads.NewMemStore()
	work, err := store.Create(beads.Bead{Title: "closer", Type: "task", Status: "open",
		Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "gc-wisp-author"}})
	if err != nil {
		t.Fatal(err)
	}
	free, err := store.Create(beads.Bead{Title: "other work", Type: "task", Status: "open"})
	if err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"update", work.ID, "--claim"},
		{"update", "--claim", work.ID, "--json"},
		{"update", work.ID, "--claim=true"},
		{"update", free.ID, work.ID, "--claim"},
	} {
		msg, refused := bdPassthroughClaimRefusal(store.Get, args)
		if !refused {
			t.Errorf("%q was not refused", args)
			continue
		}
		if !strings.Contains(msg, work.ID) || !strings.Contains(msg, beadmeta.ExcludeClaimantsMetadataKey) {
			t.Errorf("%q refusal does not name the bead and the key: %s", args, msg)
		}
	}
	for _, args := range [][]string{
		{"update", free.ID, "--claim"},
		{"update", work.ID, "--status", "open"},
		{"update", "missing-1", "--claim"},
		{"show", work.ID},
	} {
		if msg, refused := bdPassthroughClaimRefusal(store.Get, args); refused {
			t.Errorf("%q was refused: %s", args, msg)
		}
	}

	t.Setenv("BEADS_ACTOR", "gc-wisp-reviewer")
	t.Setenv("GC_SESSION_ID", "gc-wisp-reviewer")
	if msg, refused := bdPassthroughClaimRefusal(store.Get, []string{"update", work.ID, "--claim"}); refused {
		t.Errorf("a session the bead does not exclude was refused: %s", msg)
	}
}
