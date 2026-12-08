package workrecord

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// shippedBeadWithPR builds a gated task bead with a shipped outcome and the
// given pr_url, the exact population PRMergedOnClose judges.
func shippedBeadWithPR(prURL string) beads.Bead {
	return beads.Bead{
		Type: "task",
		Metadata: map[string]string{
			beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped,
			PRURLMetadataKey:                prURL,
		},
	}
}

// TestPRMergedOnClose pins the mayor's close-proof rule (gc-snsf.55): a shipped
// bead that names a pr_url must point at a MERGED pull request, and a probe that
// cannot answer fails closed naming the error. The probe is injected, so no
// network or gh process is spent on these rows.
func TestPRMergedOnClose(t *testing.T) {
	mergedProbe := func(string) (bool, error) { return true, nil }
	openProbe := func(string) (bool, error) { return false, nil }
	failingProbe := func(string) (bool, error) { return false, errors.New("gh: rate limited") }

	tests := []struct {
		name    string
		bead    beads.Bead
		probe   PRMergeProbe
		want    int    // number of violations
		wantSub string // a substring every returned violation must contain ("", none)
	}{
		{
			name:  "shipped + merged PR satisfies the rule",
			bead:  shippedBeadWithPR("https://github.com/Hot-x-air/gascity/pull/8"),
			probe: mergedProbe,
			want:  0,
		},
		{
			name:    "shipped + open PR is a violation",
			bead:    shippedBeadWithPR("https://github.com/Hot-x-air/gascity/pull/8"),
			probe:   openProbe,
			want:    1,
			wantSub: "is not merged",
		},
		{
			name:    "shipped + unanswered probe fails closed naming the error",
			bead:    shippedBeadWithPR("https://github.com/Hot-x-air/gascity/pull/8"),
			probe:   failingProbe,
			want:    1,
			wantSub: "fail closed",
		},
		{
			name:    "shipped + nil probe degrades to a violation rather than passing",
			bead:    shippedBeadWithPR("https://github.com/Hot-x-air/gascity/pull/8"),
			probe:   nil,
			want:    1,
			wantSub: "probe is unavailable",
		},
		{
			name:  "no pr_url is not this clause's job",
			bead:  beads.Bead{Type: "task", Metadata: map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped}},
			probe: openProbe,
			want:  0,
		},
		{
			name: "non-shipped outcome with an open PR is not a violation",
			bead: beads.Bead{Type: "task", Metadata: map[string]string{
				beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeNoOp,
				PRURLMetadataKey:                "https://github.com/Hot-x-air/gascity/pull/8",
			}},
			probe: openProbe,
			want:  0,
		},
		{
			name: "a workflow root is not gated and so not judged",
			bead: beads.Bead{Type: "task", Metadata: map[string]string{
				beadmeta.KindMetadataKey:        beadmeta.KindWorkflow,
				beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped,
				PRURLMetadataKey:                "https://github.com/Hot-x-air/gascity/pull/8",
			}},
			probe: openProbe,
			want:  0,
		},
		{
			name: "a convoy is not gated and so not judged",
			bead: beads.Bead{Type: "convoy", Metadata: map[string]string{
				beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped,
				PRURLMetadataKey:                "https://github.com/Hot-x-air/gascity/pull/8",
			}},
			probe: openProbe,
			want:  0,
		},
		{
			name: "a blank pr_url is treated as absent",
			bead: beads.Bead{Type: "task", Metadata: map[string]string{
				beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped,
				PRURLMetadataKey:                "   ",
			}},
			probe: openProbe,
			want:  0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := PRMergedOnClose(tc.bead, tc.probe)
			if len(got) != tc.want {
				t.Fatalf("PRMergedOnClose returned %d violations (%v), want %d", len(got), got, tc.want)
			}
			if tc.wantSub != "" {
				for _, v := range got {
					if !strings.Contains(v, tc.wantSub) {
						t.Fatalf("violation %q does not contain %q", v, tc.wantSub)
					}
				}
			}
		})
	}
}

// TestPRMergedContextFlagGuard pins the injection guard: a pr_url that looks
// like a flag is rejected before it can reach gh as an option. This is the
// fail-closed mirror of CommitReachableOnBranchContext's flag guard.
func TestPRMergedContextFlagGuard(t *testing.T) {
	if _, err := PRMergedContext(context.Background(), "--exec"); err == nil {
		t.Fatalf("PRMergedContext(--exec) returned no error, want a flag-guard rejection")
	}
	if _, err := PRMergedContext(context.Background(), ""); err == nil {
		t.Fatalf("PRMergedContext(\"\") returned no error, want an empty-url rejection")
	}
}
