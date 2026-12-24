//go:build (integration || dolt_integration) && unix

package dolt_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type safetyCity struct {
	t                 *testing.T
	doltPath, root    string
	cityPath, dataDir string
	dbDir             string
	port              int
}

// startSafetyCity serves a throwaway beads database with five commits.
func startSafetyCity(t *testing.T) safetyCity {
	t.Helper()
	doltPath, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not found: %v", err)
	}
	cityPath := t.TempDir()
	dataDir := filepath.Join(cityPath, ".beads", "dolt")
	dbDir := filepath.Join(dataDir, "beads")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDoltForCompactTest(t, doltPath, dbDir, "init", "--name", "t", "--email", "t@example.invalid")
	commit := func(statement, message string) {
		runDoltForCompactTest(t, doltPath, dbDir, "sql", "-q", statement)
		runDoltForCompactTest(t, doltPath, dbDir, "add", ".")
		runDoltForCompactTest(t, doltPath, dbDir, "commit", "-m", message)
	}
	commit("CREATE TABLE a (id INT PRIMARY KEY)", "schema")
	for i := 1; i <= 3; i++ {
		commit(fmt.Sprintf("INSERT INTO a VALUES (%d)", i), fmt.Sprintf("row %d", i))
	}
	port, pid := startRealDoltServerForCompactTest(t, doltPath, dataDir)
	writeManagedRuntimeStateForScriptWithPID(t, cityPath, port, pid)
	waitForDoltServerQueryForCompactTest(t, doltPath, port)
	return safetyCity{t: t, doltPath: doltPath, root: repoRoot(t), cityPath: cityPath, dataDir: dataDir, dbDir: dbDir, port: port}
}

func (c safetyCity) query(q string) []string {
	c.t.Helper()
	return doltServerQueryForCompactTest(c.t, c.doltPath, c.port, q)
}

func (c safetyCity) compact(extraEnv ...string) (string, error) {
	c.t.Helper()
	// The watermark goes on root so the fixture's commits are flattenable.
	if err := os.WriteFile(filepath.Join(c.dbDir, ".compact-full-history"), nil, 0o644); err != nil {
		c.t.Fatal(err)
	}
	env := append([]string{"GC_DOLT_COMPACT_THRESHOLD_COMMITS=2"}, extraEnv...)
	return runCompactScriptForRealDoltTest(c.t, c.doltPath, c.root, c.cityPath, c.dataDir, c.port, nil, env...)
}

func TestCompactRealDoltBacksUpThenFlattens(t *testing.T) {
	city := startSafetyCity(t)
	before := doltServerHeadForCompactTest(t, city.doltPath, city.port)
	// No Dolt identity on the host: the restore check must not need one.
	out, err := city.compact("DOLT_ROOT_PATH=" + t.TempDir())
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if got := city.query("SELECT COUNT(*) FROM dolt_log"); len(got) != 1 || got[0] != "2" {
		t.Fatalf("commit count = %v, want the root and the flatten\n%s", got, out)
	}
	backups, err := filepath.Glob(filepath.Join(city.cityPath, ".gc", "dolt-compact-backups", "beads", "*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v, %v\n%s", backups, err, out)
	}
	scratch := t.TempDir()
	identity := t.TempDir()
	if err := os.MkdirAll(filepath.Join(identity, ".dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(identity, ".dolt", "config_global.json"), []byte(`{"user.name":"t","user.email":"t@example.invalid"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOLT_ROOT_PATH", identity)
	runDoltForCompactTest(t, city.doltPath, scratch, "backup", "restore", "file://"+backups[0], "restored")
	restored := runDoltForCompactTest(t, city.doltPath, filepath.Join(scratch, "restored"), "sql", "-r", "csv", "-q", "SELECT HASHOF('main')")
	if !strings.Contains(restored, before) {
		t.Fatalf("backup head = %q, want the pre-flatten head %s", restored, before)
	}
}

func TestCompactRealDoltInterruptedFlattenIsRestored(t *testing.T) {
	city := startSafetyCity(t)
	before := doltServerHeadForCompactTest(t, city.doltPath, city.port)
	// What a run killed between the reset and the commit leaves behind.
	root := city.query("SELECT commit_hash FROM dolt_commit_ancestors WHERE parent_hash IS NULL")[0]
	city.query("CALL DOLT_TAG('gc-compact-base', '" + root + "')")
	city.query("CALL DOLT_BRANCH('-f', '__gc_compact_preflight_beads', '" + before + "')")
	city.query("CALL DOLT_RESET('--soft', '" + root + "')")

	out, err := city.compact("GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if got := doltServerHeadForCompactTest(t, city.doltPath, city.port); got != before {
		t.Fatalf("HEAD = %s, want %s\n%s", got, before, out)
	}
	if got := city.query("SELECT COUNT(*) FROM dolt_status"); got[0] != "0" {
		t.Fatalf("working set differs after restore: %v rows\n%s", got, out)
	}
}

func TestCompactRealDoltCustomDataRefStaysGuarded(t *testing.T) {
	city := startSafetyCity(t)
	city.query("CALL DOLT_REMOTE('add', '--ref', 'refs/dolt/custom', 'origin', 'git+https://example.invalid/x.git')")
	before := doltServerHeadForCompactTest(t, city.doltPath, city.port)
	out, err := city.compact()
	if err != nil || !strings.Contains(out, "skipping flatten and remote push") {
		t.Fatalf("custom data ref was not guarded: %v\n%s", err, out)
	}
	if got := doltServerHeadForCompactTest(t, city.doltPath, city.port); got != before {
		t.Fatalf("guarded database was rewritten\n%s", out)
	}
}

// The live-session query itself, against a real server: a running write counts,
// an idle session and a running read do not.
func TestCompactRealDoltLiveSessionQuery(t *testing.T) {
	city := startSafetyCity(t)
	script, err := os.ReadFile(filepath.Join(city.root, "commands", "compact", "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(script), `-q "SELECT COUNT(*) FROM information_schema.processlist`)
	if !found {
		t.Fatal("live-session query not found in run.sh")
	}
	body, _, _ := strings.Cut(rest, `")`)
	query := "SELECT COUNT(*) FROM information_schema.processlist" + strings.ReplaceAll(body, "$probe_db", "beads")

	run := func(q string) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cmd := exec.CommandContext(ctx, city.doltPath, "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", city.port),
			"--user", "root", "--no-tls", "--use-db", "beads", "sql", "-q", q)
		cmd.Env = append(filteredEnv("DOLT_CLI_PASSWORD"), "DOLT_CLI_PASSWORD=")
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = cmd.Run()
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
	}
	count := func() string { return city.query(query)[0] }
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for got := count(); got != want; got = count() {
			if time.Now().After(deadline) {
				t.Fatalf("live sessions = %s, want %s", got, want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	waitFor("0")
	run("SELECT SLEEP(8)")
	time.Sleep(time.Second)
	waitFor("0")
	run("INSERT INTO a SELECT 100 + SLEEP(4)")
	waitFor("1")
	waitFor("0") // the writer goes quiet
}
