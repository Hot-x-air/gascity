package main

import (
	"testing"
	"time"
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
