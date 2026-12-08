package hooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestProviderPluginNodeSuite executes opencode_plugin.test.mjs and
// pi_loop_guard.test.mjs in one node run, so the embedded OpenCode and MiMo
// Code plugins and the Pi extension's tool-call loop guard are exercised as the
// provider loads them, not just string-matched. The suite drives a fake gc through
// GC_BIN and pins the system-prompt shape the transform produces: the cached
// prime stays attached to system[0] ahead of the provider's own text, and the
// per-turn clock, nudge and mail lines trail every stable entry so the
// provider's prompt-cache prefix survives across turns, including when
// chat.message runs first and OpenCode's system-list fold is reproduced.
func TestProviderPluginNodeSuite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake gc used by the suite is a POSIX shell script")
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; cannot execute the provider plugins")
	}
	args := []string{"--test"}
	for _, name := range []string{"opencode_plugin.test.mjs", "pi_loop_guard.test.mjs"} {
		suite, err := filepath.Abs(name)
		if err != nil {
			t.Fatalf("resolving suite path: %v", err)
		}
		args = append(args, suite)
	}

	cmd := exec.Command(nodeBin, args...)
	// Hermetic env: the suite sets GC_BIN itself; nothing else from the
	// developer's shell may leak into the plugin's child processes.
	cmd.Env = []string{
		"HOME=" + t.TempDir(),
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + t.TempDir(),
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node %v: %v\noutput:\n%s", args, err, out)
	}
}
