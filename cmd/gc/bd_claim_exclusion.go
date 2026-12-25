package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/bdflags"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// `gc bd update <id> --claim` honours gc.exclude_claimants as `gc hook --claim`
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
// claimant (BEADS_ACTOR) and the session identities the hook checks.
func bdClaimExclusionIdentities(actor string) []string {
	return []string{
		actor,
		os.Getenv("GC_SESSION_ID"),
		os.Getenv("GC_SESSION_NAME"),
		os.Getenv("GC_ALIAS"),
		os.Getenv("GC_AGENT"),
	}
}

// bdClaimExcludedRefusal returns the refusal for claiming bead as actor when
// its gc.exclude_claimants names any of this session's identities.
func bdClaimExcludedRefusal(bead beads.Bead, actor string) (string, bool) {
	if !beadmeta.ExcludesClaimant(bead.Metadata, bdClaimExclusionIdentities(actor)...) {
		return "", false
	}
	return fmt.Sprintf("gc bd: refusing to claim %s: its %s (%s) names this session; an excluded claimant cannot take it\n",
		bead.ID, beadmeta.ExcludeClaimantsMetadataKey, bead.Metadata[beadmeta.ExcludeClaimantsMetadataKey]), true
}

// bdClaimUnreadableRefusal returns the refusal for claiming id when reading
// it failed with err, or none when err is nil or the store reports the bead
// absent (the claim then reports that itself).
func bdClaimUnreadableRefusal(id string, err error) (string, bool) {
	if err == nil || errors.Is(err, beads.ErrNotFound) {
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
	for _, arg := range args[1:] {
		if arg == "--" {
			break
		}
		name, value, hasValue := strings.Cut(arg, "=")
		if name != "--claim" {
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
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if value, ok := strings.CutPrefix(arg, "--actor="); ok {
			actor = value
		} else if arg == "--actor" && i+1 < len(args) {
			actor = args[i+1]
		}
	}
	return strings.TrimSpace(actor)
}

// bdPassthroughClaimRefusal reads each bead a passthrough claim names through
// get, a read of the store the claim would run against, and refuses the claim
// when any excludes this session, when any cannot be read, or when the claim
// itself cannot be checked (bdPassthroughClaim). A bead get reports absent is
// left to bd, which reports it.
func bdPassthroughClaimRefusal(get func(id string) (beads.Bead, error), args []string) (string, bool) {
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
		if msg, refused := bdClaimExcludedRefusal(bead, actor); refused {
			return msg, true
		}
	}
	return "", false
}
