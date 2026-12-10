package beadmeta

import (
	"slices"
	"testing"
)

func TestMergeExcludedClaimants(t *testing.T) {
	meta := map[string]string{ExcludeClaimantsMetadataKey: " formula-author , author-one", "other": "kept"}
	merged := MergeExcludedClaimants(meta, " author-one, author-two, ,author-two ")
	if merged[ExcludeClaimantsMetadataKey] != "formula-author,author-one,author-two" || merged["other"] != "kept" {
		t.Fatalf("merged metadata = %v", merged)
	}
	if got := MergeExcludedClaimants(nil, " , "); got != nil {
		t.Fatalf("empty merge allocated %v", got)
	}
	if got := MergeExcludedClaimants(nil, "author-one"); got[ExcludeClaimantsMetadataKey] != "author-one" {
		t.Fatalf("nil map merge = %v", got)
	}
}

func TestExcludeClaimantsMetadataKeyPinned(t *testing.T) {
	if ExcludeClaimantsMetadataKey != "gc.exclude_claimants" {
		t.Fatalf("ExcludeClaimantsMetadataKey = %q, want %q", ExcludeClaimantsMetadataKey, "gc.exclude_claimants")
	}
	if !slices.Contains(KnownMetadataKeys, ExcludeClaimantsMetadataKey) {
		t.Fatalf("ExcludeClaimantsMetadataKey is not registered in KnownMetadataKeys")
	}
}

func TestExcludedClaimants(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  []string
	}{
		{"empty", "", nil},
		{"only separators and space", " , ,, ", nil},
		{"one", "myrig/review.one", []string{"myrig/review.one"}},
		{"trimmed list", " myrig/review.one , myrig/review.two,", []string{"myrig/review.one", "myrig/review.two"}},
		{"tabs and newlines trimmed", "\tmyrig/review.one\n,myrig/review.two ", []string{"myrig/review.one", "myrig/review.two"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExcludedClaimants(tc.value); !slices.Equal(got, tc.want) {
				t.Fatalf("ExcludedClaimants(%q) = %#v, want %#v", tc.value, got, tc.want)
			}
		})
	}
}

func TestExcludesClaimant(t *testing.T) {
	md := map[string]string{ExcludeClaimantsMetadataKey: "myrig/review.one, myrig/review.two"}
	cases := []struct {
		name       string
		metadata   map[string]string
		identities []string
		want       bool
	}{
		{"nil metadata", nil, []string{"myrig/review.one"}, false},
		{"no key", map[string]string{"gc.routed_to": "myrig/review"}, []string{"myrig/review.one"}, false},
		{"no identities", md, nil, false},
		{"empty identity never matches", map[string]string{ExcludeClaimantsMetadataKey: ","}, []string{"", " "}, false},
		{"listed identity", md, []string{"sess-1", "myrig/review.two"}, true},
		{"identity is trimmed", md, []string{" myrig/review.one "}, true},
		{"unlisted identity", md, []string{"myrig/review.three"}, false},
		{"pool name is not a member", md, []string{"myrig/review"}, false},
		{"case-sensitive like route identities", md, []string{"MyRig/Review.One"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExcludesClaimant(tc.metadata, tc.identities...); got != tc.want {
				t.Fatalf("ExcludesClaimant(%v, %v) = %v, want %v", tc.metadata, tc.identities, got, tc.want)
			}
		})
	}
}

// A convoy launch excludes every member's seats on the steps that work the
// whole input, but records which entries came only from members so a
// per-member child (a drain item) does not inherit another member's seats.
func TestMemberExcludedClaimantsStayScoped(t *testing.T) {
	launch := MergeExcludedClaimants(nil, "convoy-owner")
	launch = MergeMemberExcludedClaimants(launch, "author-a")
	launch = MergeMemberExcludedClaimants(launch, "author-b, convoy-owner")
	if got := launch[ExcludeClaimantsMetadataKey]; got != "convoy-owner,author-a,author-b" {
		t.Fatalf("launch exclusions = %q", got)
	}
	if got := launch[MemberExcludeClaimantsMetadataKey]; got != "author-a,author-b" {
		t.Fatalf("member-only exclusions = %q", got)
	}
	if got := InheritableExcludedClaimants(launch); got != "convoy-owner" {
		t.Fatalf("inheritable exclusions = %q, want the convoy's own list only", got)
	}

	// A step that declares its own exclusion keeps it inheritable even when a
	// member also names that seat, and still excludes every member's seats.
	step := InheritExcludedClaimants(MergeExcludedClaimants(nil, "author-a"), launch)
	if got := step[ExcludeClaimantsMetadataKey]; got != "author-a,convoy-owner,author-b" {
		t.Fatalf("step exclusions = %q", got)
	}
	if got := InheritableExcludedClaimants(step); got != "author-a,convoy-owner" {
		t.Fatalf("step inheritable exclusions = %q", got)
	}
	if got := step[MemberExcludeClaimantsMetadataKey]; got != "author-b" {
		t.Fatalf("step member-only exclusions = %q", got)
	}

	// A retry or fan-out child of that step carries the same split.
	child := InheritExcludedClaimants(nil, step)
	if child[ExcludeClaimantsMetadataKey] != step[ExcludeClaimantsMetadataKey] || child[MemberExcludeClaimantsMetadataKey] != "author-b" {
		t.Fatalf("child = %v, want the parent's split", child)
	}

	// Without member entries nothing extra is stamped, and a bead without the
	// member key passes its whole list on.
	plain := InheritExcludedClaimants(nil, MergeExcludedClaimants(nil, "author-one"))
	if _, ok := plain[MemberExcludeClaimantsMetadataKey]; ok || plain[ExcludeClaimantsMetadataKey] != "author-one" {
		t.Fatalf("plain inherit = %v", plain)
	}
	if got := InheritableExcludedClaimants(plain); got != "author-one" {
		t.Fatalf("plain inheritable = %q", got)
	}
	if got := InheritExcludedClaimants(nil, map[string]string{"other": "x"}); got != nil {
		t.Fatalf("inheriting nothing allocated %v", got)
	}
}

func TestMemberExcludeClaimantsMetadataKeyPinned(t *testing.T) {
	if MemberExcludeClaimantsMetadataKey != "gc.member_exclude_claimants" {
		t.Fatalf("MemberExcludeClaimantsMetadataKey = %q", MemberExcludeClaimantsMetadataKey)
	}
	if !slices.Contains(KnownMetadataKeys, MemberExcludeClaimantsMetadataKey) {
		t.Fatalf("MemberExcludeClaimantsMetadataKey is not registered in KnownMetadataKeys")
	}
}
