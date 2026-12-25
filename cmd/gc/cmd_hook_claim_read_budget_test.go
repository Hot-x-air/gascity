package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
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

// timedOutClaim runs one claim of a seat whose claim writes never finish, and
// returns its answer. status and assignee are the served bead's; streak is what
// the seat's runtime metadata lives in.
type timedOutClaim struct {
	code     int
	raw      string
	result   hookClaimJSONResult
	attempts []string
	failures []string // the bead.claim_failed texts
	acked    bool
}

func runTimedOutClaim(t *testing.T, sp runtime.Provider, status, assignee string) timedOutClaim {
	t.Helper()
	old := hookClaimWriteCap
	hookClaimWriteCap = 20 * time.Millisecond
	defer func() { hookClaimWriteCap = old }()
	var got timedOutClaim
	ops := hookClaimOps{
		Runner: func(string, string) (string, error) {
			return fmt.Sprintf(`[
				{"id":"hw-a","status":%[1]q,"assignee":%[2]q,"metadata":{"gc.routed_to":"worker"}},
				{"id":"hw-b","status":%[1]q,"assignee":%[2]q,"metadata":{"gc.routed_to":"worker"}}
			]`, status, assignee), nil
		},
		Claim: func(ctx context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, bool, error) {
			got.attempts = append(got.attempts, beadID)
			<-ctx.Done()
			return beads.Bead{}, false, fmt.Errorf("attempt %d: %w", time.Now().UnixNano(), ctx.Err())
		},
		EmitClaimFailed: func(_ string, _ hookClaimOptions, err error) { got.failures = append(got.failures, err.Error()) },
		CountWriteTimeout: func(hookClaimOptions) (int, error) {
			return countClaimWriteTimeout(sp, "worker-1", "token-1", time.Now())
		},
		DrainAck: func(io.Writer) error { got.acked = true; return nil },
	}
	opts := hookClaimOptions{
		Assignee: "worker-1", IdentityCandidates: []string{"worker-1"}, RouteTargets: []string{"worker"},
		DrainAck: true, JSON: true,
	}
	var stdout, stderr bytes.Buffer
	got.code = doHookClaim("bd ready --json", "/tmp/work", opts, ops, &stdout, &stderr)
	got.raw = stdout.String()
	if got.raw != "" {
		if err := json.Unmarshal(stdout.Bytes(), &got.result); err != nil {
			t.Fatalf("stdout is not JSON: %v\nraw: %s", err, got.raw)
		}
	}
	return got
}

func startedFakeSeat(t *testing.T) *runtime.Fake {
	t.Helper()
	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker-1", runtime.Config{Command: "cmd"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return sp
}

// TestClaimWriteOutOfTimeAnswersDeadlineThenGivesUp is the 2026-12-24 specimen:
// the work query found routed tickets, the store took longer than the write cap,
// and the seat acknowledged a drain with the tickets still waiting. The seat is
// told to run the claim again, and later candidates are not tried on the spent
// context. One that keeps timing out leaves after hookClaimWriteTimeoutRetries
// tries, reporting one text each time, so the claim-loop guard sees the
// failure repeat across the seats that replace it.
func TestClaimWriteOutOfTimeAnswersDeadlineThenGivesUp(t *testing.T) {
	sp := startedFakeSeat(t)
	for try := 1; try <= hookClaimWriteTimeoutRetries+1; try++ {
		got := runTimedOutClaim(t, sp, "open", "")
		if a := strings.Join(got.attempts, ","); a != "hw-a" {
			t.Fatalf("try %d: claim attempts = %q, want hw-a only", try, a)
		}
		if len(got.failures) != 1 || got.failures[0] != errHookClaimWriteTimeout.Error() {
			t.Fatalf("try %d: claim failures = %q, want the one fixed text", try, got.failures)
		}
		reason, acked, code := hookClaimReasonDeadline, false, 1
		if try > hookClaimWriteTimeoutRetries {
			reason, acked, code = hookClaimReasonClaimsErrored, true, 0
		}
		if got.result.Action != "drain" || got.result.Reason != reason || got.acked != acked || got.code != code {
			t.Fatalf("try %d: result = %+v acked=%v code=%d, want drain/%s acked=%v code=%d", try, got.result, got.acked, got.code, reason, acked, code)
		}
	}
}

// TestAssignedClaimWriteOutOfTimeAnswersDeadline: a write that runs out of time
// on a ticket already assigned to the seat gets the same answer. Past the
// retries it fails closed as before: the seat owns that ticket and acknowledges
// nothing.
func TestAssignedClaimWriteOutOfTimeAnswersDeadline(t *testing.T) {
	sp := startedFakeSeat(t)
	for try := 1; try <= hookClaimWriteTimeoutRetries+1; try++ {
		got := runTimedOutClaim(t, sp, "open", "worker-1")
		wantJSON := try <= hookClaimWriteTimeoutRetries
		if got.code != 1 || got.acked || (got.raw != "") != wantJSON || (wantJSON && got.result.Reason != hookClaimReasonDeadline) {
			t.Fatalf("try %d: code=%d acked=%v stdout=%q, want exit 1, no ack, deadline answer = %v", try, got.code, got.acked, got.raw, wantJSON)
		}
	}
}

// TestCountClaimWriteTimeout pins what ends a streak.
func TestCountClaimWriteTimeout(t *testing.T) {
	sp := startedFakeSeat(t)
	at := time.Unix(1_800_000_000, 0)
	for _, step := range []struct {
		name, token string
		after       time.Duration
		want        int
	}{
		{"first", "token-1", 0, 1},
		{"retried at once", "token-1", time.Minute, 2},
		{"another incarnation", "token-2", time.Minute, 1},
		{"after a long gap", "token-2", hookClaimWriteTimeoutStreak + time.Second, 1},
	} {
		at = at.Add(step.after)
		got, err := countClaimWriteTimeout(sp, "worker-1", step.token, at)
		if err != nil || got != step.want {
			t.Fatalf("%s: count = %d, %v; want %d", step.name, got, err, step.want)
		}
	}
}
