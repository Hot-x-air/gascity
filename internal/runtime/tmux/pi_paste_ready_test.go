package tmux

import (
	"context"
	"strings"
	"testing"
	"time"
)

// pasteReadyExecutor answers as a tmux whose agent pane has GC_PROVIDER set to
// provider and prints flags, one per read, for the bracketed-paste flag; the
// last one repeats.
type pasteReadyExecutor struct {
	provider string
	flags    []string
	reads    int
}

func (e *pasteReadyExecutor) execute(args []string) (string, error) {
	if row, ok := fakeAgentPaneRow(args); ok {
		return row, nil
	}
	switch tmuxSubcommand(args) {
	case "show-environment":
		return "GC_PROVIDER=" + e.provider, nil
	case "display-message":
		if args[len(args)-1] == "#{bracket_paste_flag}" {
			flag := e.flags[min(e.reads, len(e.flags)-1)]
			e.reads++
			return flag, nil
		}
	}
	return "", nil
}

func (e *pasteReadyExecutor) executeCtx(_ context.Context, args []string) (string, error) {
	return e.execute(args)
}

// TestWaitForPasteReady pins that a pi pane gets its startup prompt only once
// it takes a paste: pasted earlier, every prompt line is a message of its own.
func TestWaitForPasteReady(t *testing.T) {
	for _, tc := range []struct {
		name, provider string
		flags          []string
		wantReads      int
		wantErr        bool
	}{
		{"pi waits for its TUI", "pi", []string{"0", "0", "1"}, 3, false},
		{"pi that never gets ready is an error", "pi", []string{"0"}, 0, true},
		{"tmux without the flag", "pi", []string{""}, 1, false},
		{"another provider is not held", "claude", []string{"0"}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := &pasteReadyExecutor{provider: tc.provider, flags: tc.flags}
			tm := NewTmux()
			tm.exec = exec
			timeout := 10 * time.Second
			if tc.wantErr {
				timeout = 0
			}
			err := tm.waitForPasteReady("w", timeout)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "does not accept a paste") {
					t.Fatalf("waitForPasteReady = %v, want a not-ready error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("waitForPasteReady: %v", err)
			}
			if exec.reads != tc.wantReads {
				t.Errorf("read the flag %d times, want %d", exec.reads, tc.wantReads)
			}
		})
	}
}
