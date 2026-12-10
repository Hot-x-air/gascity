package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// `gc bd update <id> --claim` honours gc.exclude_claimants as `gc hook --claim`
// does. Without this a session a pack excluded from a bead (the author of the
// pull request a closer bead reviews and merges) could take that bead, or its
// workflow step, with one direct claim, and the hook's refusal meant nothing.
// Both claim arms check it: the passthrough, before bd runs, and the by-id
// class route (doBdByIDClaim), before the store's claim.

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

// bdPassthroughClaimIDs returns the ids a passthrough `update ... --claim`
// would claim, or none when argv is not such a claim. An argv whose ids cannot
// be scanned is left to bd, which refuses or answers it on its own terms.
func bdPassthroughClaimIDs(args []string) []string {
	if len(args) == 0 || args[0] != "update" {
		return nil
	}
	claim := false
	for _, arg := range args[1:] {
		if arg == "--" {
			break
		}
		if arg == "--claim" || arg == "--claim=true" {
			claim = true
		}
	}
	if !claim {
		return nil
	}
	ids, ok, ambiguous := bdMutationWriteIDs(args)
	if !ok || ambiguous {
		return nil
	}
	return ids
}

// bdPassthroughClaimRefusal reads each bead a passthrough claim names through
// get, a read of the store the claim would run against, and refuses the claim
// when any excludes this session. A bead get cannot read is left to bd, which
// reports it.
func bdPassthroughClaimRefusal(get func(id string) (beads.Bead, error), args []string) (string, bool) {
	ids := bdPassthroughClaimIDs(args)
	if len(ids) == 0 || get == nil {
		return "", false
	}
	actor := strings.TrimSpace(os.Getenv("BEADS_ACTOR"))
	for _, id := range ids {
		bead, err := get(id)
		if err != nil {
			continue
		}
		if msg, refused := bdClaimExcludedRefusal(bead, actor); refused {
			return msg, true
		}
	}
	return "", false
}
