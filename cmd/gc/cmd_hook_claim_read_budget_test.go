package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// TestResolveHookClaimReadBudget pins the GC_HOOK_CLAIM_READ_BUDGET override:
// a city whose work query is slower than the 10 s default can raise the claim
// read budget, and a bad value never disables the deadline.
func TestResolveHookClaimReadBudget(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want time.Duration
	}{
		{"unset keeps the default", "", hookClaimReadBudgetDefault},
		{"blank keeps the default", "   ", hookClaimReadBudgetDefault},
		{"a duration raises the budget", "45s", 45 * time.Second},
		{"a duration may lower it", "5s", 5 * time.Second},
		{"garbage keeps the default", "soon", hookClaimReadBudgetDefault},
		{"zero keeps the default", "0s", hookClaimReadBudgetDefault},
		{"negative keeps the default", "-3s", hookClaimReadBudgetDefault},
		{"above the work query timeout is held to it", "1h", hookWorkQueryTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_HOOK_CLAIM_READ_BUDGET", tc.env)
			if got := resolveHookClaimReadBudget(); got != tc.want {
				t.Fatalf("resolveHookClaimReadBudget() with %q = %s, want %s", tc.env, got, tc.want)
			}
		})
	}
}

// TestHookClaimReadBudgetDefaultUnchanged guards the default the 15 s
// provider-callback caller depends on (gc-snsf.238): the read budget plus one
// write cap must still fit inside it when no override is set.
func TestHookClaimReadBudgetDefaultUnchanged(t *testing.T) {
	if hookClaimReadBudgetDefault != 10*time.Second {
		t.Fatalf("hookClaimReadBudgetDefault = %s, want 10s", hookClaimReadBudgetDefault)
	}
	if hookClaimReadBudgetDefault+hookClaimWriteCap > 15*time.Second {
		t.Fatalf("default read budget %s + write cap %s exceeds the 15s callback budget", hookClaimReadBudgetDefault, hookClaimWriteCap)
	}
}

// TestResolveHookClaimWriteCap pins the GC_HOOK_CLAIM_WRITE_CAP override: a city
// whose store is slow to take the claim write can raise the cap, never remove it.
func TestResolveHookClaimWriteCap(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want time.Duration
	}{
		{"unset keeps the default", "", hookClaimWriteCapDefault},
		{"blank keeps the default", "   ", hookClaimWriteCapDefault},
		{"a duration raises the cap", "20s", 20 * time.Second},
		{"garbage keeps the default", "soon", hookClaimWriteCapDefault},
		{"zero keeps the default", "0s", hookClaimWriteCapDefault},
		{"negative keeps the default", "-3s", hookClaimWriteCapDefault},
		{"above the maximum is held to it", "1h", hookClaimWriteCapMax},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_HOOK_CLAIM_WRITE_CAP", tc.env)
			if got := resolveHookClaimWriteCap(); got != tc.want {
				t.Fatalf("resolveHookClaimWriteCap() with %q = %s, want %s", tc.env, got, tc.want)
			}
		})
	}
}

// TestClaimWriteOutOfTimeAnswersDeadlineNotDrain is the 2026-12-24 specimen: the
// work query found routed tickets, the store took longer than the write cap, and
// the seat acknowledged a drain with the tickets still waiting. The seat must be
// told to run the claim again, and later candidates must not be tried on the
// spent context.
func TestClaimWriteOutOfTimeAnswersDeadlineNotDrain(t *testing.T) {
	old := hookClaimWriteCap
	hookClaimWriteCap = 20 * time.Millisecond
	t.Cleanup(func() { hookClaimWriteCap = old })
	var attempts []string
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) {
			return `[
				{"id":"hw-a","status":"open","metadata":{"gc.routed_to":"worker"}},
				{"id":"hw-b","status":"open","metadata":{"gc.routed_to":"worker"}}
			]`, nil
		},
		Claim: func(ctx context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, bool, error) {
			attempts = append(attempts, beadID)
			<-ctx.Done()
			return beads.Bead{}, false, ctx.Err()
		},
		DrainAck: func(io.Writer) error {
			t.Error("a claim write that ran out of time acknowledged a drain")
			return nil
		},
	}
	opts := hookClaimOptions{
		Assignee: "worker-1", IdentityCandidates: []string{"worker-1"}, RouteTargets: []string{"worker"},
		DrainAck: true, JSON: true,
	}
	var stdout, stderr bytes.Buffer
	code := doHookClaim("bd ready --json", "/tmp/work", opts, ops, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("doHookClaim = %d, want 1 (run the claim again); stderr=%s", code, stderr.String())
	}
	if got := strings.Join(attempts, ","); got != "hw-a" {
		t.Fatalf("claim attempts = %q, want hw-a only", got)
	}
	var result hookClaimJSONResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("stdout is not JSON: %v\nraw: %s", err, stdout.String())
	}
	if result.Action != "drain" || result.Reason != hookClaimReasonDeadline {
		t.Fatalf("claim result = %+v, want drain/deadline", result)
	}
}
