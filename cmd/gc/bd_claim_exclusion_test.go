package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/storebinding"
)

// stubHookCitySessionStoreAbsent gives the session-identity read a store that
// opens but holds no sessions, so the session is confirmed absent and the
// claim's env identities are the ones checked. The claim-exclusion read reaches
// the session store through hookCityStoreOpener, so that is the seam to stub.
func stubHookCitySessionStoreAbsent(t *testing.T) {
	t.Helper()
	prev := hookCityStoreOpener
	hookCityStoreOpener = func(string, *config.City) (beads.Store, error) {
		return beads.NewMemStore(), nil
	}
	t.Cleanup(func() { hookCityStoreOpener = prev })
}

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
			step := mustCreateClassBead(t, classStore, beads.Bead{
				Title: "closer step", Type: "task", Status: "open",
				Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "someone-else, " + tc.value},
			})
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
		step := mustCreateClassBead(t, classStore, beads.Bead{
			Title: "closer step", Type: "task", Status: "open",
			Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "gc-wisp-author"},
		})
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
	stubHookCitySessionStoreAbsent(t)
	cityPath, cfg := t.TempDir(), &config.City{}
	store := beads.NewMemStore()
	work, err := store.Create(beads.Bead{
		Title: "closer", Type: "task", Status: "open",
		Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "gc-wisp-author"},
	})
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
		{"--json", "update", work.ID, "--claim"},
		{"--actor", "someone", "update", work.ID, "--claim"},
	} {
		msg, refused := bdPassthroughClaimRefusal(store.Get, cityPath, cfg, args)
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
		if msg, refused := bdPassthroughClaimRefusal(store.Get, cityPath, cfg, args); refused {
			t.Errorf("%q was refused: %s", args, msg)
		}
	}

	t.Setenv("BEADS_ACTOR", "gc-wisp-reviewer")
	t.Setenv("GC_SESSION_ID", "gc-wisp-reviewer")
	if msg, refused := bdPassthroughClaimRefusal(store.Get, cityPath, cfg, []string{"update", work.ID, "--claim"}); refused {
		t.Errorf("a session the bead does not exclude was refused: %s", msg)
	}
	for _, args := range [][]string{
		{"update", work.ID, "--claim", "--actor", "gc-wisp-author"},
		{"--actor=gc-wisp-author", "update", work.ID, "--claim"},
	} {
		if _, refused := bdPassthroughClaimRefusal(store.Get, cityPath, cfg, args); !refused {
			t.Errorf("%q claims as the excluded actor and was not refused", args)
		}
	}
}

// TestBdPassthroughClaimReadsEveryBoolSpelling: bd parses --claim as a pflag
// bool, so every value strconv.ParseBool accepts is a claim when true and none
// when false, the last occurrence wins, and a token after "--" is a
// positional. A claim this check cannot vouch for (a value ParseBool rejects,
// argv whose ids the scanner cannot tell apart, no id) is reported with an
// error, which the caller refuses.
func TestBdPassthroughClaimReadsEveryBoolSpelling(t *testing.T) {
	for _, tc := range []struct {
		args      []string
		claim     bool
		wantError bool
	}{
		{[]string{"update", "demo-1", "--claim"}, true, false},
		{[]string{"update", "demo-1", "--claim=true"}, true, false},
		{[]string{"update", "demo-1", "--claim=1"}, true, false},
		{[]string{"update", "demo-1", "--claim=t"}, true, false},
		{[]string{"update", "demo-1", "--claim=T"}, true, false},
		{[]string{"update", "demo-1", "--claim=TRUE"}, true, false},
		{[]string{"update", "demo-1", "--claim=True"}, true, false},
		{[]string{"update", "demo-1", "--claim=false"}, false, false},
		{[]string{"update", "demo-1", "--claim=0"}, false, false},
		{[]string{"update", "demo-1", "--claim=F"}, false, false},
		{[]string{"update", "demo-1", "--claim=False"}, false, false},
		{[]string{"update", "demo-1", "--claim", "--claim=false"}, false, false},
		{[]string{"update", "demo-1", "--claim=false", "--claim"}, true, false},
		{[]string{"update", "demo-1", "--", "--claim"}, false, false},
		{[]string{"update", "demo-1", "--status", "open"}, false, false},
		{[]string{"show", "demo-1", "--claim"}, false, false},
		{[]string{"update", "demo-1", "--claim=maybe"}, true, true},
		{[]string{"update", "--no-such-flag", "demo-1", "--claim"}, true, true},
		{[]string{"update", "--claim"}, true, true},
	} {
		ids, claim, err := bdPassthroughClaim(tc.args)
		if claim != tc.claim || (err != nil) != tc.wantError {
			t.Errorf("bdPassthroughClaim(%q) = (%q, %t, %v), want claim %t, error %t", tc.args, ids, claim, err, tc.claim, tc.wantError)
			continue
		}
		if claim && err == nil && (len(ids) != 1 || ids[0] != "demo-1") {
			t.Errorf("bdPassthroughClaim(%q) ids = %q, want [demo-1]", tc.args, ids)
		}
	}
}

// TestBdPassthroughClaimFailsClosed: a claim whose bead cannot be read, or
// whose gc.exclude_claimants does not parse, is refused, as the hook skips
// such a bead; so is a claim with no store to read and one this check cannot
// vouch for. Only a bead the store reports absent is left to bd.
func TestBdPassthroughClaimFailsClosed(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("BEADS_ACTOR", "gc-wisp-reviewer")
	failing := func(err error) func(string) (beads.Bead, error) {
		return func(string) (beads.Bead, error) { return beads.Bead{}, err }
	}
	claim := []string{"update", "demo-1", "--claim"}
	for name, tc := range map[string]struct {
		get  func(string) (beads.Bead, error)
		args []string
	}{
		"read error":          {failing(errors.New("dolt: connection refused")), claim},
		"metadata parse":      {failing(fmt.Errorf("reading demo-1: %w", beads.ErrMetadataParse)), claim},
		"no store":            {nil, claim},
		"unparseable --claim": {failing(beads.ErrNotFound), []string{"update", "demo-1", "--claim=maybe"}},
		"ambiguous argv":      {failing(beads.ErrNotFound), []string{"update", "--no-such-flag", "demo-1", "--claim"}},
	} {
		msg, refused := bdPassthroughClaimRefusal(tc.get, "", nil, tc.args)
		if !refused {
			t.Errorf("%s: %q was not refused", name, tc.args)
			continue
		}
		if !strings.Contains(msg, beadmeta.ExcludeClaimantsMetadataKey) {
			t.Errorf("%s: refusal does not name %s: %s", name, beadmeta.ExcludeClaimantsMetadataKey, msg)
		}
	}
	if msg, refused := bdPassthroughClaimRefusal(failing(fmt.Errorf("demo-1: %w", beads.ErrNotFound)), "", nil, claim); refused {
		t.Errorf("a claim of an absent bead was refused instead of left to bd: %s", msg)
	}
	if msg, refused := bdPassthroughClaimRefusal(failing(errors.New("dolt: connection refused")), "", nil, []string{"update", "demo-1", "--claim=false"}); refused {
		t.Errorf("an update that does not claim was refused: %s", msg)
	}
}

// TestDoBdClaimChecksExclusionsBeforeBd drives the passthrough through doBd
// and a stub bd: an excluded claim in any bool spelling is refused and bd never
// sees the update; a bead whose exclusion cannot be read is refused rather than
// let through; an allowed claim and an update with --claim=false reach bd. The
// exclusion is read from the store the claim runs against, the bd front door, so
// the fake `show` carries the metadata. The session store is stubbed absent so
// a readable exclusion is checked against the env identities, as a live claim
// with no matching session bead is.
func TestDoBdClaimChecksExclusionsBeforeBd(t *testing.T) {
	stubHookCitySessionStoreAbsent(t)
	excludedArm := `    "show --json demo-abc")
      printf '[{"id":"demo-abc","status":"open","metadata":{"gc.exclude_claimants":"gc-wisp-author"}}]\n' ;;`
	// A bd show that cannot answer is a read this check cannot vouch for: the
	// claim is refused rather than let through unread.
	unreadableArm := `    "show --json demo-abc")
      printf 'error: cannot read the ledger\n' >&2; exit 3 ;;`

	run := func(t *testing.T, actor string, args ...string) (int, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		t.Setenv("BEADS_ACTOR", actor)
		t.Setenv("GC_SESSION_ID", actor)
		code := doBd(args, &stdout, &stderr)
		return code, stderr.String()
	}

	for _, spelling := range []string{"--claim", "--claim=1", "--claim=t", "--claim=True"} {
		t.Run("excluded "+spelling, func(t *testing.T) {
			_, cityDir := bdSQLRefusalCityDir(t, "")
			setCwd(t, cityDir)
			calls := writeBatchGuardBdStub(t, excludedArm)
			code, stderr := run(t, "gc-wisp-author", "update", "demo-abc", spelling)
			if code != 1 || !strings.Contains(stderr, "refusing to claim demo-abc") {
				t.Fatalf("doBd update %s = %d, stderr %q; want the exclusion refusal", spelling, code, stderr)
			}
			if log := readBdCallLog(t, calls); strings.Contains(log, "update ") {
				t.Fatalf("bd ran the refused claim:\n%s", log)
			}
		})
	}

	// bd answers a short id with the bead it resolved it to.
	collisionArm := `    "show --json demo-ab")
      printf '[{"id":"demo-abc","status":"open"}]\n' ;;`
	for name, args := range map[string][]string{
		"short id":                   {"update", "demo-ab", "--claim"},
		"short id after global flag": {"--json", "update", "demo-ab", "--claim"},
	} {
		t.Run(name, func(t *testing.T) {
			_, cityDir := bdSQLRefusalCityDir(t, "")
			setCwd(t, cityDir)
			calls := writeBatchGuardBdStub(t, collisionArm)
			code, stderr := run(t, "gc-wisp-reviewer", args...)
			if code != 1 || !strings.Contains(stderr, "cannot be checked") {
				t.Fatalf("doBd %q = %d, stderr %q; want a fail-closed refusal", args, code, stderr)
			}
			if log := readBdCallLog(t, calls); strings.Contains(log, "update ") {
				t.Fatalf("bd ran a claim of a short id:\n%s", log)
			}
		})
	}

	t.Run("bead cannot be read", func(t *testing.T) {
		_, cityDir := bdSQLRefusalCityDir(t, "")
		setCwd(t, cityDir)
		calls := writeBatchGuardBdStub(t, unreadableArm)
		code, stderr := run(t, "gc-wisp-reviewer", "update", "demo-abc", "--claim")
		if code != 1 || !strings.Contains(stderr, "cannot be checked") {
			t.Fatalf("doBd update --claim = %d, stderr %q; want a fail-closed refusal", code, stderr)
		}
		if log := readBdCallLog(t, calls); strings.Contains(log, "update ") {
			t.Fatalf("bd ran a claim whose exclusion could not be read:\n%s", log)
		}
	})

	for name, args := range map[string][]string{
		"allowed claimant":   {"update", "demo-abc", "--claim"},
		"claim set to false": {"update", "demo-abc", "--claim=false"},
	} {
		t.Run(name, func(t *testing.T) {
			_, cityDir := bdSQLRefusalCityDir(t, "")
			setCwd(t, cityDir)
			calls := writeBatchGuardBdStub(t, excludedArm)
			actor := "gc-wisp-reviewer"
			if name == "claim set to false" {
				actor = "gc-wisp-author"
			}
			code, stderr := run(t, actor, args...)
			if code != 0 {
				t.Fatalf("doBd %q = %d, stderr %q; want it forwarded", args, code, stderr)
			}
			if log := readBdCallLog(t, calls); !strings.Contains(log, strings.Join(args, " ")) {
				t.Fatalf("bd did not receive %q:\n%s", args, log)
			}
		})
	}
}

// claimGraphStub is a graph store whose Get answers bead or err and whose
// Claim records that it ran; no other method is called.
type claimGraphStub struct {
	storebinding.GraphStore
	bead    beads.Bead
	err     error
	claimed bool
}

func (s *claimGraphStub) Get(string) (beads.Bead, error) { return s.bead, s.err }

func (s *claimGraphStub) Claim(id, assignee string) (beads.Bead, bool, error) {
	s.claimed = true
	return beads.Bead{ID: id, Assignee: assignee, Status: "in_progress"}, true, nil
}

// TestBdByIDClaimFailsClosedOnUnreadableBead: the class route refuses a claim
// whose bead does not read or whose metadata does not parse, without calling
// the store's claim, and leaves an absent bead to the claim, which reports it.
func TestBdByIDClaimFailsClosedOnUnreadableBead(t *testing.T) {
	clearGCEnv(t)
	for name, err := range map[string]error{
		"read error":     errors.New("read timed out"),
		"metadata parse": fmt.Errorf("gc-1: %w", beads.ErrMetadataParse),
	} {
		graph := &claimGraphStub{err: err}
		var stdout, stderr bytes.Buffer
		if code := doBdByIDClaim(graph, "", "gc-1", "by-id-tester", false, "graph", &stdout, &stderr); code != 1 {
			t.Errorf("%s: claim = %d, want 1; stderr %q", name, code, stderr.String())
		}
		if graph.claimed {
			t.Errorf("%s: the store's claim ran although the exclusion could not be read", name)
		}
		if !strings.Contains(stderr.String(), "cannot be checked") {
			t.Errorf("%s: stderr %q does not explain the refusal", name, stderr.String())
		}
	}
	graph := &claimGraphStub{err: fmt.Errorf("gc-1: %w", beads.ErrNotFound)}
	var stdout, stderr bytes.Buffer
	doBdByIDClaim(graph, "", "gc-1", "by-id-tester", false, "graph", &stdout, &stderr)
	if !graph.claimed {
		t.Errorf("an absent bead was refused instead of left to the claim: %q", stderr.String())
	}
}

// TestBdPassthroughClaimRefusesAShortID: a short id bd resolves to a different
// bead is refused, with or without a flag before the verb. bd would expand the
// short id and claim the bead it resolved, so a read that reports the
// collision must not let the claim through. A plain miss is left to bd.
func TestBdPassthroughClaimRefusesAShortID(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("BEADS_ACTOR", "gc-wisp-reviewer")
	collision := func(string) (beads.Bead, error) {
		return beads.Bead{}, fmt.Errorf("getting bead %q (resolved to %q): %w", "gc-1", "gc-wisp-1", beads.ErrIDCollision)
	}
	absent := func(string) (beads.Bead, error) {
		return beads.Bead{}, fmt.Errorf("getting bead %q: %w", "gc-1", beads.ErrNotFound)
	}
	for _, args := range [][]string{
		{"update", "gc-1", "--claim"},
		{"--json", "update", "gc-1", "--claim"},
	} {
		// A short id bd would resolve to a different bead is a collision and is
		// refused: bd would expand it and claim the bead it resolved. Refused with
		// or without a flag before the verb.
		msg, refused := bdPassthroughClaimRefusal(collision, "", nil, args)
		if !refused || !strings.Contains(msg, "cannot be checked") {
			t.Errorf("%q was not refused as uncheckable: %q", args, msg)
		}
		// A plain miss is left to bd, which reports it.
		if msg, refused := bdPassthroughClaimRefusal(absent, "", nil, args); refused {
			t.Errorf("%q left a native miss to bd, but it was refused: %q", args, msg)
		}
	}
}

// TestBdPassthroughClaimSkipsFlagValues: the value of another flag is never
// read as --claim or --actor. bd takes `--claim --notes --claim=false` as a
// claim whose note is "--claim=false"; a value of "--" must not end the scan;
// and a flag value shaped like `--actor=x` must not replace the claimant.
func TestBdPassthroughClaimSkipsFlagValues(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("BEADS_ACTOR", "gc-wisp-reviewer")
	excluded := beads.Bead{ID: "demo-1", Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "gc-wisp-author"}}
	get := func(id string) (beads.Bead, error) {
		if id == "demo-1" {
			return excluded, nil
		}
		return beads.Bead{}, fmt.Errorf("getting bead %q: %w", id, beads.ErrNotFound)
	}
	// The note's value looks like a claim set to false. It is a claim, and the
	// excluded actor must still be refused.
	if _, refused := bdPassthroughClaimRefusal(get, "", nil, []string{"update", "demo-1", "--claim", "--notes", "--claim=false", "--actor", "gc-wisp-author"}); !refused {
		t.Error("a claim whose note is --claim=false was read as not a claim, or its actor was lost")
	}
	// A value of "--" does not end the scan: the claim after it still counts.
	if _, refused := bdPassthroughClaimRefusal(get, "", nil, []string{"update", "demo-1", "--notes", "--", "--claim", "--actor", "gc-wisp-author"}); !refused {
		t.Error("a --claim after a flag value of -- was not seen")
	}
	// A flag value shaped like --actor=x does not replace the claimant, so a
	// session the bead does not exclude is not refused.
	if msg, refused := bdPassthroughClaimRefusal(get, "", nil, []string{"update", "demo-1", "--claim", "--notes", "--actor=gc-wisp-author"}); refused {
		t.Errorf("a flag value shaped like --actor replaced the claimant: %s", msg)
	}
}

// TestBdPassthroughClaimRefusesAStoreFlag: a claim that names its own store is
// refused, because the exclusion would be read from the store gc resolved
// while bd claims in the store the flag names.
func TestBdPassthroughClaimRefusesAStoreFlag(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("BEADS_ACTOR", "gc-wisp-reviewer")
	get := func(string) (beads.Bead, error) { return beads.Bead{}, fmt.Errorf("demo-1: %w", beads.ErrNotFound) }
	for _, args := range [][]string{
		{"--city", "other", "update", "demo-1", "--claim"},
		{"update", "demo-1", "--claim", "-C", "/some/rig"},
		{"--db", "/some/db", "update", "demo-1", "--claim"},
		{"--database=/some/db", "update", "demo-1", "--claim"},
		{"--global", "update", "demo-1", "--claim"},
		{"--rig", "packs", "update", "demo-1", "--claim"},
		{"update", "demo-1", "--claim", "--notes", "--", "-C", "/some/rig"},
	} {
		msg, refused := bdPassthroughClaimRefusal(get, "", nil, args)
		if !refused || !strings.Contains(msg, beadmeta.ExcludeClaimantsMetadataKey) {
			t.Errorf("%q was not refused: %q", args, msg)
		}
	}
}

// TestBdClaimExclusionChecksTheCollapsedIdentity: a single-slot pool session
// whose session bead carries the canonical identity is excluded by that
// identity on both claim arms, as the hook excludes it.
func TestBdClaimExclusionChecksTheCollapsedIdentity(t *testing.T) {
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	cityDir := writeCollapsedIdentityCity(t)
	sessionID := newCollapsedPoolSessionBead(t, cityDir, "olivia", "olivia", "live-token")
	setCollapsedPoolClaimEnv(t, cityDir, sessionID, "live-token")
	t.Setenv("BEADS_ACTOR", "olivia-pool")
	cfg, err := loadCityConfig(cityDir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	bead := beads.Bead{ID: "demo-1", Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "olivia"}}
	get := func(string) (beads.Bead, error) { return bead, nil }

	msg, refused := bdPassthroughClaimRefusal(get, cityDir, cfg, []string{"update", "demo-1", "--claim"})
	if !refused || !strings.Contains(msg, "names this session") {
		t.Errorf("passthrough claim by a collapsed pool session = (%q, %t), want the exclusion refusal", msg, refused)
	}

	graph := &claimGraphStub{bead: bead}
	var stdout, stderr bytes.Buffer
	if code := doBdByIDClaim(graph, cityDir, "demo-1", "olivia-pool", false, "graph", &stdout, &stderr); code != 1 || graph.claimed {
		t.Errorf("by-id claim by a collapsed pool session = %d, claimed %t, want a refusal: %s", code, graph.claimed, stderr.String())
	}
	if !strings.Contains(stderr.String(), "names this session") {
		t.Errorf("by-id refusal = %q, want the exclusion refusal", stderr.String())
	}
}

// TestBdClaimExclusionReadsTheSessionOnlyWhenNeeded: a bead that excludes
// nobody is claimed without opening the session store, so a down store does not
// block it. A bead with an exclusion reads the session from the caller's city,
// and is refused when that read fails.
func TestBdClaimExclusionReadsTheSessionOnlyWhenNeeded(t *testing.T) {
	clearGCEnv(t)
	t.Setenv("BEADS_ACTOR", "gc-wisp-reviewer")
	t.Setenv("GC_SESSION_ID", "gc-wisp-reviewer")
	var opened []string
	prev := hookCityStoreOpener
	hookCityStoreOpener = func(cityPath string, _ *config.City) (beads.Store, error) {
		opened = append(opened, cityPath)
		return nil, errors.New("session store down")
	}
	t.Cleanup(func() { hookCityStoreOpener = prev })
	cityPath, cfg := t.TempDir(), &config.City{}
	claim := []string{"update", "demo-1", "--claim"}

	free := beads.Bead{ID: "demo-1"}
	if msg, refused := bdPassthroughClaimRefusal(func(string) (beads.Bead, error) { return free, nil }, cityPath, cfg, claim); refused {
		t.Errorf("a claim of a bead with no exclusion was refused: %s", msg)
	}
	graph := &claimGraphStub{bead: free}
	var stdout, stderr bytes.Buffer
	doBdByIDClaim(graph, cityPath, "demo-1", "gc-wisp-reviewer", false, "graph", &stdout, &stderr)
	if !graph.claimed {
		t.Errorf("a by-id claim of a bead with no exclusion was refused: %s", stderr.String())
	}
	if len(opened) != 0 {
		t.Fatalf("the session store was opened for a bead with no exclusion: %q", opened)
	}

	excluding := beads.Bead{ID: "demo-1", Metadata: map[string]string{beadmeta.ExcludeClaimantsMetadataKey: "someone-else"}}
	msg, refused := bdPassthroughClaimRefusal(func(string) (beads.Bead, error) { return excluding, nil }, cityPath, cfg, claim)
	if !refused || !strings.Contains(msg, "cannot be checked") {
		t.Errorf("an unreadable session bead was not refused: %q", msg)
	}
	if len(opened) != 1 || opened[0] != cityPath {
		t.Errorf("session store opened for %q, want the caller's city %q", opened, cityPath)
	}
}
