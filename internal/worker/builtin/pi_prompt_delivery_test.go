package builtin

import "testing"

// TestPiProfileDeliversStartupPromptWithoutArgv pins the ga-v1q4 fix: the pi
// profile must not carry the startup prompt as an argv suffix. pi launches
// interactively, so an argv prompt only ever rode the shell command line gc
// quotes around `pi -e ...`, which printed the entire role prompt (~50 KB for a
// dog) to every `ps -eo args`, exposed it through /proc, and pushed a long role
// toward ARG_MAX. PromptMode "none" routes the prompt through the post-start
// nudge instead — the same delivery resume launches already use at any size.
//
// The routing itself (none mode => nudge, no suffix, no flag, delivered marker
// set) is pinned by TestPlanStartupPromptTruthTable in cmd/gc; this test pins
// that the pi profile actually selects that mode, so the two can never drift
// apart.
func TestPiProfileDeliversStartupPromptWithoutArgv(t *testing.T) {
	spec, ok := BuiltinProviders()["pi"]
	if !ok {
		t.Fatal("no builtin pi provider profile")
	}
	if spec.PromptMode != "none" {
		t.Errorf("pi PromptMode = %q, want \"none\" so the startup prompt never rides argv", spec.PromptMode)
	}
	if spec.PromptFlag != "" {
		t.Errorf("pi PromptFlag = %q, want empty under PromptMode none", spec.PromptFlag)
	}
}
