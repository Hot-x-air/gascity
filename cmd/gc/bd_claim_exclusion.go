package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/bdflags"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

// `gc bd update <id> --claim` honors gc.exclude_claimants as `gc hook --claim`
// does. Without this a session a pack excluded from a bead (the author of the
// pull request a closer bead reviews and merges) could take that bead, or its
// workflow step, with one direct claim, and the hook's refusal meant nothing.
// Both claim arms check it: the passthrough, before bd runs, and the by-id
// class route (doBdByIDClaim), before the store's claim.
//
// The check fails closed. A claim whose bead cannot be read (the store does not
// open, the read fails, or gc.exclude_claimants is not a string and the read
// reports ErrMetadataParse) is refused, as the hook skips such a bead; only a
// bead the store reports absent is left to the claim, which reports it.

// bdClaimExclusionIdentities are the identities a direct claim acts as: the
// claimant (BEADS_ACTOR) and the session identities the hook checks, plus the
// canonical identity a single-slot pool session serves after the supervisor
// collapsed it onto that identity (hookClaimCollapsedIdentity). The runtime
// env never learns that collapse, so without this read the hook refuses an
// exclusion naming the canonical identity and the direct claim succeeds.
//
// collapsed reports whether the session bead could be read. A read that fails
// for any reason other than a confirmed-absent session reports collapsed
// false: the caller then refuses the claim, because an exclusion naming the
// identity the session may serve cannot be checked. A confirmed-absent session
// reports collapsed true with no extra identity, as the hook's fence does.
func bdClaimExclusionIdentities(cfg *config.City, actor string, session *session.Info, collapsed bool) ([]string, bool) {
	if !collapsed {
		return nil, false
	}
	return []string{
		actor,
		os.Getenv("GC_SESSION_ID"),
		os.Getenv("GC_SESSION_NAME"),
		os.Getenv("GC_ALIAS"),
		os.Getenv("GC_AGENT"),
		hookClaimCollapsedIdentity(bdClaimExclusionAgent(cfg, session), session, os.Getenv("GC_ALIAS")),
	}, true
}

// bdClaimExclusionAgent is the configured agent of the session bead's template,
// whose pool shape decides whether the session can have collapsed. nil when the
// session carries no template or the agent is not configured, in which case
// hookClaimCollapsedIdentity reports no collapsed identity.
func bdClaimExclusionAgent(cfg *config.City, info *session.Info) *config.Agent {
	if info == nil || strings.TrimSpace(info.Template) == "" {
		return nil
	}
	return config.FindAgent(cfg, info.Template)
}

// bdClaimExcludedRefusal returns the refusal for claiming bead as actor when
// its gc.exclude_claimants names any of this session's identities.
func bdClaimExcludedRefusal(cfg *config.City, bead beads.Bead, actor string, session *session.Info, collapsed bool) (string, bool) {
	identities, ok := bdClaimExclusionIdentities(cfg, actor, session, collapsed)
	if !ok {
		return fmt.Sprintf("gc bd: refusing to claim %s: its %s cannot be checked: the session bead could not be read, so the identity this session serves is unknown\n",
			bead.ID, beadmeta.ExcludeClaimantsMetadataKey), true
	}
	if !beadmeta.ExcludesClaimant(bead.Metadata, identities...) {
		return "", false
	}
	return fmt.Sprintf("gc bd: refusing to claim %s: its %s (%s) names this session; an excluded claimant cannot take it\n",
		bead.ID, beadmeta.ExcludeClaimantsMetadataKey, bead.Metadata[beadmeta.ExcludeClaimantsMetadataKey]), true
}

// bdClaimExclusionRefusal is the check both claim arms make on a bead they
// read. A bead that excludes nobody is allowed without reading the session, so
// a slow or down session store blocks only the claims that need it.
func bdClaimExclusionRefusal(cityPath string, cfg *config.City, bead beads.Bead, actor string) (string, bool) {
	if len(beadmeta.ExcludedClaimants(bead.Metadata[beadmeta.ExcludeClaimantsMetadataKey])) == 0 {
		return "", false
	}
	info, readable := bdClaimExclusionSession(cityPath, cfg)
	return bdClaimExcludedRefusal(cfg, bead, actor, info, readable)
}

// bdClaimUnreadableRefusal returns the refusal for claiming id when reading
// it failed with err, or none when err is nil or the store reports the bead
// absent (the claim then reports that itself).
func bdClaimUnreadableRefusal(id string, err error) (string, bool) {
	// ErrIDCollision wraps ErrNotFound, so it must be named first. A short id
	// bd resolves to a different bead is not an absent bead: bd would then
	// expand it and claim the bead it resolved, so the claim is refused.
	if err == nil || (errors.Is(err, beads.ErrNotFound) && !errors.Is(err, beads.ErrIDCollision)) {
		return "", false
	}
	return fmt.Sprintf("gc bd: refusing to claim %s: its %s cannot be checked: %v\n",
		id, beadmeta.ExcludeClaimantsMetadataKey, err), true
}

// bdPassthroughClaim reports whether argv is a passthrough `update ... --claim`
// and the ids it would claim. bd parses --claim as a pflag bool, so `--claim`
// and `--claim=<v>` with any value strconv.ParseBool accepts (1, t, T, TRUE,
// true, True and the false spellings) are claims when the last occurrence is
// true. Global flags may precede the verb (`--json update <id> --claim`); they
// are scanned as if they followed it. err is set when
// argv is a claim this check cannot vouch for: a
// --claim value ParseBool rejects, ids the argv scanner cannot tell apart
// from flag values, or no id at all. The caller refuses such a claim.
func bdPassthroughClaim(args []string) (ids []string, claim bool, err error) {
	verb, rest := bdflags.SplitGlobalFlags(args)
	if verb != "update" {
		return nil, false, nil
	}
	args = slices.Concat([]string{verb}, args[:len(args)-len(rest)-1], rest)
	var badValue string
	values := bdflags.GlobalValueFlags()
	maps.Copy(values, bdflags.ValueFlags("update"))
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		name, value, hasValue := strings.Cut(arg, "=")
		if !isBdClaimFlag(name) {
			// The value of another flag is not a flag. Without this skip,
			// `update <id> --claim --notes --claim=false` reads the note's
			// value as a later --claim and decides there is no claim, while bd
			// takes --claim=false as the note and still claims.
			if !hasValue && values[name] {
				i++
			}
			continue
		}
		if !hasValue {
			claim, badValue = true, ""
			continue
		}
		parsed, parseErr := strconv.ParseBool(value)
		if parseErr != nil {
			claim, badValue = true, value
			continue
		}
		claim, badValue = parsed, ""
	}
	if !claim {
		return nil, false, nil
	}
	if badValue != "" {
		return nil, true, fmt.Errorf("--claim=%s is not a boolean bd accepts", badValue)
	}
	ids, ok, ambiguous := bdMutationWriteIDs(args)
	if !ok || ambiguous {
		return nil, true, fmt.Errorf("the beads it names cannot be told apart from flag values; name each bead as its own argument")
	}
	if len(ids) == 0 {
		return nil, true, fmt.Errorf("it names no bead")
	}
	return ids, true, nil
}

// bdPassthroughClaimActor is the claimant bd records for argv: its last
// --actor, else BEADS_ACTOR.
func bdPassthroughClaimActor(args []string) string {
	actor := os.Getenv("BEADS_ACTOR")
	values := bdflags.GlobalValueFlags()
	maps.Copy(values, bdflags.ValueFlags("update"))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if value, ok := strings.CutPrefix(arg, "--actor="); ok {
			actor = value
			continue
		}
		if arg == "--actor" && i+1 < len(args) {
			actor = args[i+1]
			i++
			continue
		}
		if _, _, hasValue := strings.Cut(arg, "="); !hasValue && values[arg] {
			i++
		}
	}
	return strings.TrimSpace(actor)
}

// bdPassthroughClaimRefusal reads each bead a passthrough claim names through
// get, a read of the store the claim would run against, and refuses the claim
// when any excludes this session, when any cannot be read, or when the claim
// itself cannot be checked (bdPassthroughClaim). A bead get reports absent is
// left to bd, which reports it.
func bdPassthroughClaimRefusal(get func(id string) (beads.Bead, error), cityPath string, cfg *config.City, args []string) (string, bool) {
	if flag, selects := bdPassthroughClaimStoreFlag(args); selects {
		return fmt.Sprintf("gc bd: refusing to claim: %s selects the store the claim runs against, so %s cannot be checked from the store gc resolved; drop the flag or claim from that store's directory\n",
			flag, beadmeta.ExcludeClaimantsMetadataKey), true
	}
	ids, claim, err := bdPassthroughClaim(args)
	if !claim {
		return "", false
	}
	if err != nil {
		return fmt.Sprintf("gc bd: refusing the claim %q: %v, so its %s cannot be checked\n",
			strings.Join(args, " "), err, beadmeta.ExcludeClaimantsMetadataKey), true
	}
	if get == nil {
		return fmt.Sprintf("gc bd: refusing to claim %s: no store to check its %s against\n",
			strings.Join(ids, ", "), beadmeta.ExcludeClaimantsMetadataKey), true
	}
	actor := bdPassthroughClaimActor(args)
	for _, id := range ids {
		bead, err := get(id)
		if msg, refused := bdClaimUnreadableRefusal(id, err); refused {
			return msg, true
		}
		if err != nil {
			continue
		}
		if msg, refused := bdClaimExclusionRefusal(cityPath, cfg, bead, actor); refused {
			return msg, true
		}
	}
	return "", false
}

// bdClaimStoreFlags are the flags that select the store a bd command runs
// against. A claim carrying one is refused: the read that checks
// gc.exclude_claimants would otherwise use the store gc resolved, while bd
// uses the one the flag names, so an excluded bead in that store is claimed.
var bdClaimStoreFlags = []string{"--city", "--rig", "-C", "--directory", "--db", "--database", "--global"}

// bdPassthroughClaimStoreFlag reports whether args carries a flag that selects
// the store the claim runs against. A flag before the verb counts: bd sees it.
// The values of other flags are skipped, so a note of "--" does not end the
// scan before a later store flag.
func bdPassthroughClaimStoreFlag(args []string) (string, bool) {
	values := bdflags.GlobalValueFlags()
	maps.Copy(values, bdflags.ValueFlags("update"))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		name, _, _ := strings.Cut(arg, "=")
		for _, flag := range bdClaimStoreFlags {
			if name == flag {
				return flag, true
			}
		}
		if !strings.Contains(arg, "=") && values[arg] {
			i++
		}
	}
	return "", false
}

// bdClaimExclusionSession reads the session bead the hook's claim fence reads,
// so the direct claim checks the identity the hook checks. ok is false when
// the session bead cannot be read, which refuses the claim. A runtime with no
// session id, or whose session bead is confirmed absent, reports ok with a nil
// session: it serves no collapsed identity.
// cityPath and cfg are the caller's, so the read follows `gc bd --city` rather
// than finding the city again from the environment.
func bdClaimExclusionSession(cityPath string, cfg *config.City) (*session.Info, bool) {
	id := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if id == "" {
		return nil, true
	}
	front, err := newHookCity(cityPath, cfg).sessionFront()
	if err != nil {
		return nil, false
	}
	info, err := front.Get(id)
	if err != nil {
		return nil, errors.Is(err, beads.ErrNotFound) || errors.Is(err, session.ErrSessionNotFound)
	}
	return &info, true
}
