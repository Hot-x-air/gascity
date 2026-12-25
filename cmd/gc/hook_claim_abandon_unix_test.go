//go:build unix

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestClaimHookWorkWithRunnerStopsTheWorkQueryItAbandons is review finding N1
// of gc-x7tgu (gc-snsf.267): a real work query, a shell whose child loops
// forever in the query's process group, still running at the read deadline is
// killed, child and all, before the claim prints its deadline answer, instead
// of outliving `gc hook`.
func TestClaimHookWorkWithRunnerStopsTheWorkQueryItAbandons(t *testing.T) {
	scaleHookClaimBudgets(t)
	childPIDFile := filepath.Join(t.TempDir(), "child.pid")
	query := `sh -c 'echo $$ > "$GC_TEST_CHILD_PID"; while :; do sleep 1; done' & wait`
	env := append(os.Environ(), "GC_TEST_CHILD_PID="+childPIDFile)

	// As claimHookWorkProvisioning wires it: the query runs under the claim's
	// read context, and AbandonReads ends that context.
	readCtx, abandonReads := context.WithCancel(context.Background())
	t.Cleanup(abandonReads)
	var started, returned atomic.Int32
	run := func(command, dir string, _ []string) (string, error) {
		started.Add(1)
		defer returned.Add(1)
		return shellWorkQueryWithEnvContext(readCtx, command, dir, env)
	}
	ops := hookClaimOps{InvokedAt: time.Now(), AbandonReads: abandonReads}
	stores := []hookStore{{dir: t.TempDir()}}

	var stdout, stderr bytes.Buffer
	code := claimHookWorkWithRunner(query, stores[0].dir, nil, stores, slowStoreClaimOptions, ops, run, func(string, error) {}, &stdout, &stderr)
	answeredAfter := time.Since(ops.InvokedAt)
	// Read before anything else: this is the state at the moment of the answer.
	startedAtAnswer, returnedAtAnswer := started.Load(), returned.Load()

	pid := waitForProviderTestChildPID(t, childPIDFile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	result := hookClaimResultOf(t, &stdout, &stderr)
	if code != 1 || result.Action != "drain" || result.Reason != hookClaimReasonDeadline {
		t.Fatalf("code=%d result=%+v, want exit 1 and the deadline answer (stderr=%q)", code, result, stderr.String())
	}
	if answeredAfter >= hookClaimAnswerBudget() {
		t.Fatalf("JSON arrived %s after the invocation began, want under %s", answeredAfter, hookClaimAnswerBudget())
	}
	// exec runs the query's Cancel, the process-group kill, before its Wait
	// returns, so a query that had returned when the answer printed was
	// stopped before it.
	if startedAtAnswer != 1 || returnedAtAnswer != 1 {
		t.Fatalf("work queries started=%d returned=%d when the claim answered, want the one query stopped before the answer", startedAtAnswer, returnedAtAnswer)
	}
	waitForProviderTestPIDExit(t, pid, "abandoned work query")
}

// TestReadBeforeDeadlineMutesBeforeItStopsTheRead pins the order the
// production door relies on: the abandoned read's stderr is cut off before the
// read is stopped, so the failure the stop causes cannot print over the
// deadline answer.
func TestReadBeforeDeadlineMutesBeforeItStopsTheRead(t *testing.T) {
	scaleHookClaimBudgets(t)
	var order []string
	release := make(chan struct{})
	ops := hookClaimOps{
		InvokedAt: time.Now(),
		AbandonReads: func() {
			order = append(order, "stop")
			close(release)
		},
	}
	answered := ops.readBeforeDeadline(func() { <-release }, func() { order = append(order, "mute") })
	if answered {
		t.Fatal("readBeforeDeadline = true, want false for a read blocked past the deadline")
	}
	if len(order) != 2 || order[0] != "mute" || order[1] != "stop" {
		t.Fatalf("order = %v, want [mute stop]", order)
	}
}
