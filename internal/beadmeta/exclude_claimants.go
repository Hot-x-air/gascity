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
// is allocated. Entries already marked member-only (gc.member_exclude_claimants)
// stay marked.
//
// The claim path reads gc.exclude_claimants on the bead it is about to serve,
// never on the work bead a workflow step was launched for, so the step creators
// gc sling, retry attempts, fan-out fragments and drain items merge the work
// bead's list into every step they create (gc-snsf.97). `gc formula cook
// --attach` does not yet.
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

// MemberExcludeClaimantsMetadataKey (gc.member_exclude_claimants, declared in
// keys.go) names, comma-separated, the gc.exclude_claimants entries a bead
// carries only because a member of its input convoy excludes them. The claim
// path ignores it: it reads gc.exclude_claimants, which keeps every entry. A
// per-member child (a drain item) inherits a parent's list without these
// entries and adds its own member's list, so one member's seats never stop
// work on another member (gc-je5sg). Absent means every entry is inheritable.

// MergeMemberExcludedClaimants adds extra, the gc.exclude_claimants value of a
// member of metadata's input convoy, to metadata's gc.exclude_claimants and
// records the entries that are only there because of a member in
// gc.member_exclude_claimants. It returns metadata, allocating a nil one only
// when extra has members.
func MergeMemberExcludedClaimants(metadata map[string]string, extra string) map[string]string {
	if len(ExcludedClaimants(extra)) == 0 {
		return metadata
	}
	inheritable := inheritableExcludedClaimants(metadata)
	metadata = MergeExcludedClaimants(metadata, extra)
	return setMemberExcludedClaimants(metadata, inheritable)
}

// InheritExcludedClaimants merges parent's claim restrictions into a child
// step's metadata and returns it: retries, fan-out fragments and sling's
// steps take every entry of parent's gc.exclude_claimants, and keep parent's
// member-only entries marked as member-only unless the child declares them
// itself. A parent without exclusions returns metadata unchanged.
func InheritExcludedClaimants(metadata, parent map[string]string) map[string]string {
	if len(ExcludedClaimants(parent[ExcludeClaimantsMetadataKey])) == 0 {
		return metadata
	}
	inheritable := appendNewClaimants(inheritableExcludedClaimants(metadata), inheritableExcludedClaimants(parent))
	metadata = MergeExcludedClaimants(metadata, parent[ExcludeClaimantsMetadataKey])
	return setMemberExcludedClaimants(metadata, inheritable)
}

// InheritableExcludedClaimants returns, as a gc.exclude_claimants value, the
// entries of metadata's gc.exclude_claimants that a per-member child inherits:
// every entry not marked in gc.member_exclude_claimants.
func InheritableExcludedClaimants(metadata map[string]string) string {
	return strings.Join(inheritableExcludedClaimants(metadata), ",")
}

func inheritableExcludedClaimants(metadata map[string]string) []string {
	memberOnly := ExcludedClaimants(metadata[MemberExcludeClaimantsMetadataKey])
	var out []string
	for _, member := range ExcludedClaimants(metadata[ExcludeClaimantsMetadataKey]) {
		if !slices.Contains(memberOnly, member) {
			out = append(out, member)
		}
	}
	return out
}

// setMemberExcludedClaimants marks every gc.exclude_claimants entry outside
// inheritable as member-only, and drops the key when none is.
func setMemberExcludedClaimants(metadata map[string]string, inheritable []string) map[string]string {
	var memberOnly []string
	for _, member := range ExcludedClaimants(metadata[ExcludeClaimantsMetadataKey]) {
		if !slices.Contains(inheritable, member) {
			memberOnly = append(memberOnly, member)
		}
	}
	if len(memberOnly) == 0 {
		delete(metadata, MemberExcludeClaimantsMetadataKey)
		return metadata
	}
	metadata[MemberExcludeClaimantsMetadataKey] = strings.Join(memberOnly, ",")
	return metadata
}

func appendNewClaimants(list, extra []string) []string {
	for _, member := range extra {
		if !slices.Contains(list, member) {
			list = append(list, member)
		}
	}
	return list
}
