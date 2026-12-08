package beadmeta

import (
	"slices"
	"strings"
)

// ExcludeClaimantsMetadataKey (gc.exclude_claimants, declared in keys.go)
// names, comma-separated, the fully qualified identities that must not claim,
// adopt or be continuation-pinned to a bead even when it is routed to their
// pool. A pack writes it; `gc hook --claim` enforces it.

// ExcludedClaimants parses a gc.exclude_claimants value into its member
// identities: comma-separated, each trimmed, empty members dropped. A nil
// result means the bead excludes nobody.
func ExcludedClaimants(value string) []string {
	var out []string
	for _, member := range strings.Split(value, ",") {
		if member = strings.TrimSpace(member); member != "" {
			out = append(out, member)
		}
	}
	return out
}

// MergeExcludedClaimants adds the members of extra (a gc.exclude_claimants
// value) to metadata's own gc.exclude_claimants and returns metadata. The
// result keeps metadata's members first, then extra's new members once. An
// extra with no members returns metadata unchanged; otherwise a nil metadata
// is allocated.
//
// The claim path reads gc.exclude_claimants on the bead it is about to serve,
// never on the work bead a workflow step was launched for, so whatever creates
// steps for an excluded work bead (sling, retries, fan-out, drain items) merges
// the work bead's list into every step it creates (gc-snsf.97).
func MergeExcludedClaimants(metadata map[string]string, extra string) map[string]string {
	add := ExcludedClaimants(extra)
	if len(add) == 0 {
		return metadata
	}
	if metadata == nil {
		metadata = make(map[string]string, 1)
	}
	merged := ExcludedClaimants(metadata[ExcludeClaimantsMetadataKey])
	for _, member := range add {
		if !slices.Contains(merged, member) {
			merged = append(merged, member)
		}
	}
	metadata[ExcludeClaimantsMetadataKey] = strings.Join(merged, ",")
	return metadata
}

// ExcludesClaimant reports whether metadata's gc.exclude_claimants names any
// of identities. It is the one predicate every work-serving decision in
// `gc hook --claim` answers with: the fresh claim, the ready-assignment
// promotion, adoption of an in_progress bead, the canonical readback after a
// claim, and continuation-group pre-assignment. The default work query's jq
// clause (internal/config) mirrors it so an excluded head never hides allowed
// work from a bounded read.
//
// Matching is exact after trimming, and case-sensitive like route identities:
// config accepts case-differing agent names as distinct agents. Members are
// identities, not routes, so excluding one seat never excludes its pool. An
// empty identity never matches.
func ExcludesClaimant(metadata map[string]string, identities ...string) bool {
	excluded := ExcludedClaimants(metadata[ExcludeClaimantsMetadataKey])
	if len(excluded) == 0 {
		return false
	}
	for _, identity := range identities {
		identity = strings.TrimSpace(identity)
		if identity == "" {
			continue
		}
		for _, member := range excluded {
			if member == identity {
				return true
			}
		}
	}
	return false
}
