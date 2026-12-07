package hooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestPiLoopGuardNodeSuite executes pi_loop_guard.test.mjs under node so the
// pi gc-hooks.js tool-call loop guard is exercised as pi loads it, not just
// string-matched. The suite drives the exported guard directly and pins the
// contract ga-v1q4 needs: identical consecutive calls run until the streak
// cap, the repeated call is blocked with a change-approach reason, a different
// call or different arguments reset the streak, and the guard never throws on
// non-serializable input.
func TestPiLoopGuardNodeSuite(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The suite itself is platform-neutral, but keep it out of the Windows
		// gate until the pi pack overlay is exercised there end to end.
		t.Skip("the pi pack overlay suite runs on POSIX gates")
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; cannot execute the pi gc-hooks suite")
	}
	suite, err := filepath.Abs("pi_loop_guard.test.mjs")
	if err != nil {
		t.Fatalf("resolving suite path: %v", err)
	}

	cmd := exec.Command(nodeBin, "--test", suite)
	// Hermetic env: the guard reads no env, but keep the child clean so a
	// developer's shell cannot leak into the loaded extension.
	cmd.Env = []string{
		"HOME=" + t.TempDir(),
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + t.TempDir(),
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node --test %s: %v\noutput:\n%s", suite, err, out)
	}
}
