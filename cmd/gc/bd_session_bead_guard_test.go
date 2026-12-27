package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// sessionGuardShowArms answers bd show for one live session bead, one
// session bead whose type a crash left empty (label only), and one patrol
// wisp, the shapes a burn or delete can name.
const sessionGuardShowArms = `    "show --json demo-wisp-sess")
      printf '[{"id":"demo-wisp-sess","title":"gastown.deacon","issue_type":"session","labels":["gc:session","agent:gastown.deacon"],"status":"open"}]\n' ;;
    "show --json demo-wisp-bare")
      printf '[{"id":"demo-wisp-bare","title":"gastown.deacon","issue_type":"","labels":["gc:session"],"status":"open"}]\n' ;;
    "show --json demo-wisp-mol")
      printf '[{"id":"demo-wisp-mol","title":"mol-deacon-patrol","issue_type":"molecule","status":"open"}]\n' ;;
    "show --json demo-wisp-mol demo-wisp-sess")
      printf '[{"id":"demo-wisp-mol","title":"mol-deacon-patrol","issue_type":"molecule","status":"open"},{"id":"demo-wisp-sess","title":"gastown.deacon","issue_type":"session","labels":["gc:session"],"status":"open"}]\n' ;;`

func runSessionGuardBd(t *testing.T, args ...string) (code int, stderr, calls string) {
	t.Helper()
	_, cityDir := bdSQLRefusalCityDir(t, "")
	setCwd(t, cityDir)
	logPath := writeBatchGuardBdStub(t, sessionGuardShowArms)
	var stdout, errBuf bytes.Buffer
	code = doBd(args, &stdout, &errBuf)
	data, err := os.ReadFile(logPath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return code, errBuf.String(), string(data)
}

// The 2026-12-10 deacon outage: a patrol agent ran `gc bd mol burn
// <its own session id> --force`, and bd deleted the live session row.
func TestGcBdMolBurnRefusesASessionBead(t *testing.T) {
	code, stderr, calls := runSessionGuardBd(t, "mol", "burn", "demo-wisp-sess", "--force")
	if code != 1 {
		t.Fatalf("doBd mol burn of a session bead = %d, want 1; stderr=%q", code, stderr)
	}
	if !strings.Contains(stderr, "demo-wisp-sess is a session bead") || !strings.Contains(stderr, "gc session close demo-wisp-sess") {
		t.Fatalf("stderr = %q, want the session-bead refusal naming gc session close", stderr)
	}
	if strings.Contains(calls, "mol burn") {
		t.Fatalf("bd mol burn ran despite the refusal:\n%s", calls)
	}
}

func TestGcBdDeleteRefusesASessionBeadKnownOnlyByItsLabel(t *testing.T) {
	code, stderr, calls := runSessionGuardBd(t, "delete", "demo-wisp-bare", "--force")
	if code != 1 {
		t.Fatalf("doBd delete of a label-only session bead = %d, want 1; stderr=%q", code, stderr)
	}
	if !strings.Contains(stderr, "demo-wisp-bare is a session bead") {
		t.Fatalf("stderr = %q, want the session-bead refusal", stderr)
	}
	if strings.Contains(calls, "delete demo-wisp-bare") {
		t.Fatalf("bd delete ran despite the refusal:\n%s", calls)
	}
}

// One session id among several refuses the whole write: bd deletes all or
// nothing it is handed.
func TestGcBdDeleteRefusesWhenAnyNamedBeadIsASession(t *testing.T) {
	code, stderr, calls := runSessionGuardBd(t, "delete", "demo-wisp-mol", "demo-wisp-sess", "--force")
	if code != 1 {
		t.Fatalf("doBd delete = %d, want 1; stderr=%q", code, stderr)
	}
	if strings.Contains(calls, "delete demo-wisp-mol") {
		t.Fatalf("bd delete ran despite the refusal:\n%s", calls)
	}
}

// The patrol formula's own burn of its wisp is unchanged.
func TestGcBdMolBurnForwardsAPatrolWisp(t *testing.T) {
	code, stderr, calls := runSessionGuardBd(t, "mol", "burn", "demo-wisp-mol", "--force")
	if code != 0 {
		t.Fatalf("doBd mol burn of a molecule = %d, want 0; stderr=%q", code, stderr)
	}
	if !strings.Contains(calls, "mol burn demo-wisp-mol --force") {
		t.Fatalf("the burn was not forwarded to bd:\n%s", calls)
	}
}

// A dry run deletes nothing, so it is not read or refused.
func TestGcBdMolBurnDryRunIsNotGuarded(t *testing.T) {
	code, stderr, calls := runSessionGuardBd(t, "mol", "burn", "demo-wisp-sess", "--dry-run")
	if code != 0 {
		t.Fatalf("doBd mol burn --dry-run = %d, want 0; stderr=%q", code, stderr)
	}
	if !strings.Contains(calls, "mol burn demo-wisp-sess --dry-run") {
		t.Fatalf("the dry run was not forwarded to bd:\n%s", calls)
	}
}
