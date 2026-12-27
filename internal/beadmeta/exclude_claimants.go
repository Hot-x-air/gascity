package beadmeta

import (
	"slices"
	"strings"
)

// ExcludeClaimantsMetadataKey (gc.exclude_claimants, declared in keys.go)
// names, comma-separated, the fully qualified identities that must not claim,
// adopt or be continuation-pinned to a bead even when it is routed to their
// pool. A pack writes it; `gc hook --claim` enforces it on the bead it claims.
//
// A pool claims the poured step, not the work bead, so a pour copies the list
// onto the beads it creates. These paths do, and no other:
//
//   - gc sling with a formula (single and convoy targets) and
//     gc formula cook --attach: from the target bead, and from the open members
//     when the target is a convoy.
//   - A batch sling: from each child and from the convoy itself.
//   - A retry or Ralph attempt, and any other molecule.Attach: from the bead
//     the attempt is attached to.
//   - A fan-out fragment: from the fan-out control bead.
//   - A drain item: from the drain control bead and from the item's own member.
//     No pour puts the convoy members' lists on a drain control, so one
//     member's list does not reach another's item.
//
// A bead that got names from convoy members alone also lists them in
// gc.member_exclude_claimants, so a later pour from it can still leave them off
// a drain control.
//
// Control beads are stamped like any other step, so a later pour takes the list
// from the bead it expands and never re-reads the work bead. An exclusion added
// to the work bead after its formula was poured therefore reaches only pours
// made from beads stamped after that. A graph workflow root with steps under it
// is not claimable and is left alone. A root-only workflow's root is the unit of
// work and is stamped, as is the sub-DAG root of molecule.Attach, which can be
// the claimable attempt itself. Order and convergence pours have no work bead and
// copy nothing.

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

// MergeExcludedClaimants adds identities to a gc.exclude_claimants value: each
// trimmed, duplicates and empty members dropped, the existing order kept. The
// result is empty when neither side names anyone.
func MergeExcludedClaimants(existing string, add ...string) string {
	var members []string
	for _, member := range append(ExcludedClaimants(existing), add...) {
		if member = strings.TrimSpace(member); member != "" && !slices.Contains(members, member) {
			members = append(members, member)
		}
	}
	return strings.Join(members, ",")
}

// SplitExcludedClaimants parts the gc.exclude_claimants of a bead a later pour
// expands: members are those gc.member_exclude_claimants says only convoy
// members put there, own are all the others. A name in the second key that the
// first does not list excludes nobody and is not returned.
func SplitExcludedClaimants(metadata map[string]string) (own, members []string) {
	fromMembers := ExcludedClaimants(metadata[MemberExcludeClaimantsMetadataKey])
	for _, name := range ExcludedClaimants(metadata[ExcludeClaimantsMetadataKey]) {
		if slices.Contains(fromMembers, name) {
			members = append(members, name)
		} else {
			own = append(own, name)
		}
	}
	return own, members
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
