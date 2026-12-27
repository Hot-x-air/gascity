package tmux

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// piReadyExecutor answers as a tmux whose agent pane has GC_PROVIDER set to
// provider and shows titles, one per read, as its pane title; the last one
// repeats. The first failures reads of GC_PROVIDER fail.
type piReadyExecutor struct {
	provider string
	titles   []string
	failures int
	onTitle  func()
	reads    int
}

func (e *piReadyExecutor) execute(args []string) (string, error) {
	if row, ok := fakeAgentPaneRow(args); ok {
		return row, nil
	}
	switch tmuxSubcommand(args) {
	case "show-environment":
		if e.failures > 0 {
			e.failures--
			return "", errors.New("server is busy")
		}
		if e.provider == "" {
			return "", errors.New("unknown variable: GC_PROVIDER")
		}
		return "GC_PROVIDER=" + e.provider, nil
	case "display-message":
		if args[len(args)-1] == "#{pane_title}" {
			title := e.titles[min(e.reads, len(e.titles)-1)]
			e.reads++
			if e.onTitle != nil {
				e.onTitle()
			}
			return title, nil
		}
	}
	return "", nil
}

func (e *piReadyExecutor) executeCtx(_ context.Context, args []string) (string, error) {
	return e.execute(args)
}

// TestWaitForPiSubmitReady pins that a pi pane gets its startup prompt only
// once pi has set its title, which it does after it takes a submit: a pane that
// already takes a paste but not yet the Enter would keep the prompt unsent.
func TestWaitForPiSubmitReady(t *testing.T) {
	const ready = piTitlePrefix + "seat"
	for _, tc := range []struct {
		name      string
		exec      *piReadyExecutor
		wantReads int
		wantErr   bool
	}{
		{"pi waits past the pane's first titles", &piReadyExecutor{provider: "pi", titles: []string{"host", "", ready}}, 3, false},
		{"pi that never gets ready is an error", &piReadyExecutor{provider: "pi", titles: []string{"host"}}, 1, true},
		{"a failed provider read is tried again", &piReadyExecutor{provider: "pi", titles: []string{ready}, failures: 2}, 1, false},
		{"a provider that stays unreadable is an error", &piReadyExecutor{provider: "pi", titles: []string{ready}, failures: 1 << 20}, 0, true},
		{"another provider is not held", &piReadyExecutor{provider: "claude"}, 0, false},
		{"omp is not held", &piReadyExecutor{provider: "omp"}, 0, false},
		{"a pane without a provider is not held", &piReadyExecutor{}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm := NewTmux()
			tm.exec = tc.exec
			timeout := 10 * time.Second
			if tc.wantErr {
				timeout = 0
			}
			err := tm.waitForPiSubmitReady(context.Background(), "w", timeout)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "does not take a prompt") {
					t.Fatalf("waitForPiSubmitReady = %v, want a not-ready error", err)
				}
			} else if err != nil {
				t.Fatalf("waitForPiSubmitReady: %v", err)
			}
			if tc.exec.reads != tc.wantReads {
				t.Errorf("read the title %d times, want %d", tc.exec.reads, tc.wantReads)
			}
		})
	}
}

func TestWaitForPiSubmitReadyEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exec := &piReadyExecutor{provider: "pi", titles: []string{"host"}, onTitle: cancel}
	tm := NewTmux()
	tm.exec = exec

	err := tm.nudgeStartupSession(ctx, "w", "prompt")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("nudgeStartupSession = %v, want %v", err, context.Canceled)
	}
	if exec.reads != 1 {
		t.Errorf("read the title %d times, want 1", exec.reads)
	}
}

// tmux keeps a pane's title across a respawn, so an earlier pi's title would
// read as the new one being ready.
func TestRespawnAgentClearsThePaneTitle(t *testing.T) {
	exec := &fakeExecutor{out: "agent\t@1.%0"}
	tm := NewTmux()
	tm.exec = exec

	if err := (&tmuxStartOps{tm: tm}).respawnAgent("w", "", "pi", map[string]string{"GC_PROVIDER": "pi"}); err != nil {
		t.Fatalf("respawnAgent: %v", err)
	}
	respawned := false
	for _, call := range exec.calls {
		switch tmuxSubcommand(call) {
		case "respawn-pane":
			respawned = true
		case "select-pane":
			if i := slices.Index(call, "-T"); respawned && i >= 0 && i+1 < len(call) && call[i+1] == "" {
				return
			}
		}
	}
	t.Fatalf("no title clear after respawn-pane in %q", exec.calls)
}
