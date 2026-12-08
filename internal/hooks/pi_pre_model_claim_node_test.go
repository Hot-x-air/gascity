package hooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestPiPreModelClaimNodeSuite executes pi_pre_model_claim.test.mjs under
// node so the pi gc-hooks.js pre-model claim step is exercised as pi loads
// it, not just string-matched (gc-snsf.4: weak and slow models cannot
// reliably execute the claim procedure, so the session runs
// `gc hook --claim --drain-ack --json` before the first model turn and hands
// the model the claimed ticket). The suite pins the block builder's result
// shapes and the GC_PRE_MODEL_CLAIM gate: the claim runs only when the
// session environment opts in, and no prompt additions happen otherwise.
func TestPiPreModelClaimNodeSuite(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The fake gc used by the suite is a POSIX shell script.
		t.Skip("the pi pre-model claim suite runs on POSIX gates")
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; cannot execute the pi pre-model claim suite")
	}
	suite, err := filepath.Abs("pi_pre_model_claim.test.mjs")
	if err != nil {
		t.Fatalf("resolving suite path: %v", err)
	}

	cmd := exec.Command(nodeBin, "--test", suite)
	// Hermetic env: the suite sets GC_BIN and GC_PRE_MODEL_CLAIM itself;
	// nothing else from the developer's shell may leak into the extension.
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
