package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

func TestBdSessionBeadDestroyRefusalReadOutcomes(t *testing.T) {
	session := beads.Bead{ID: "demo-wisp-sess", Type: "session", Title: "gastown.deacon"}
	cases := []struct {
		name       string
		args       []string
		read       func(string) (beads.Bead, error)
		wantRefuse string
		wantNotice bool
	}{
		{name: "update is not a destroy verb", args: []string{"update", "demo-wisp-sess", "--status", "closed"},
			read: func(string) (beads.Bead, error) { t.Fatal("update must not be read"); return beads.Bead{}, nil }},
		{name: "mol wisp is not a destroy verb", args: []string{"mol", "wisp", "mol-deacon-patrol"},
			read: func(string) (beads.Bead, error) { t.Fatal("mol wisp must not be read"); return beads.Bead{}, nil }},
		{name: "a missing bead passes to bd", args: []string{"mol", "burn", "demo-gone", "--force"},
			read: func(string) (beads.Bead, error) { return beads.Bead{}, beads.ErrNotFound }},
		{name: "a substring collision refuses", args: []string{"mol", "burn", "demo-wisp-se", "--force"},
			read:       func(string) (beads.Bead, error) { return beads.Bead{}, beads.ErrIDCollision },
			wantRefuse: "substring collision"},
		{name: "an unreadable store passes with a notice", args: []string{"mol", "burn", "demo-wisp-mol", "--force"},
			read:       func(string) (beads.Bead, error) { return beads.Bead{}, errors.New("dolt unreachable") },
			wantNotice: true},
		{name: "an unknown flag fails closed", args: []string{"mol", "burn", "--mystery", "demo-wisp-sess"},
			read:       func(string) (beads.Bead, error) { return session, nil },
			wantRefuse: "cannot tell which beads"},
		{name: "a session after -- is still read", args: []string{"delete", "--force", "--", "demo-wisp-sess"},
			read:       func(string) (beads.Bead, error) { return session, nil },
			wantRefuse: "is a session bead"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var notices []string
			got := bdSessionBeadDestroyRefusal(tc.args, tc.read, func(msg string) { notices = append(notices, msg) })
			if tc.wantRefuse == "" && got != "" {
				t.Fatalf("refusal = %q, want none", got)
			}
			if tc.wantRefuse != "" && !strings.Contains(got, tc.wantRefuse) {
				t.Fatalf("refusal = %q, want it to contain %q", got, tc.wantRefuse)
			}
			if tc.wantNotice != (len(notices) > 0) {
				t.Fatalf("notices = %q, want notice=%v", notices, tc.wantNotice)
			}
		})
	}
}
