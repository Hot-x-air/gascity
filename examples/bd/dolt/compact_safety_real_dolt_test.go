//go:build (integration || dolt_integration) && unix

package dolt_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql" // long-running sessions for the live-session query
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

func TestCompactRealDoltFlattensWithoutABackup(t *testing.T) {
	city := startSafetyCity(t)
	out, err := city.compact()
	if err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	if got := city.query("SELECT COUNT(*) FROM dolt_log"); len(got) != 1 || got[0] != "2" {
		t.Fatalf("commit count = %v, want the root and the flatten\n%s", got, out)
	}
	if got := city.query("SELECT GROUP_CONCAT(id ORDER BY id SEPARATOR ' ') FROM a"); got[0] != "1 2 3" {
		t.Fatalf("rows = %v\n%s", got, out)
	}
	if got := city.query("SELECT COUNT(*) FROM dolt_branches"); got[0] != "1" {
		t.Fatalf("scratch branch was not dropped: %v branches\n%s", got, out)
	}
	if _, err := os.Stat(filepath.Join(city.cityPath, ".gc", "dolt-compact-backups")); !os.IsNotExist(err) {
		t.Fatalf("compact left a backup directory: %v", err)
	}
}

// The server runs the flatten's reset, then the commit fails.
func TestCompactRealDoltFailureHalfWayLeavesTheDatabaseAsItWas(t *testing.T) {
	city := startSafetyCity(t)
	city.query("INSERT INTO a VALUES (99)") // uncommitted, must survive
	state := func() string {
		return strings.Join([]string{
			doltServerHeadForCompactTest(t, city.doltPath, city.port),
			city.query("SELECT DOLT_HASHOF_DB('WORKING')")[0],
			city.query("SELECT COUNT(*) FROM dolt_log")[0],
		}, " ")
	}
	before := state()

	shim := filepath.Join(t.TempDir(), "dolt")
	writeExecutable(t, shim, `#!/bin/sh
case "$*" in
  *DOLT_RESET*"compaction: flatten history"*) ;;
  *) exec "`+city.doltPath+`" "$@" ;;
esac
n=$#
while [ "$n" -gt 0 ]; do
  arg=$1
  shift
  set -- "$@" "${arg%%CALL DOLT_COMMIT*}"
  n=$((n - 1))
done
"`+city.doltPath+`" "$@"
echo "commit failed" >&2
exit 1
`)
	broken := city
	broken.doltPath = shim
	out, err := broken.compact()
	if err == nil || !strings.Contains(out, "restored pre-flatten HEAD") {
		t.Fatalf("want a failed flatten that is undone, err=%v\n%s", err, out)
	}
	if after := state(); after != before {
		t.Fatalf("database changed: %s, want %s\n%s", after, before, out)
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

	db, err := sql.Open("mysql", fmt.Sprintf("root@tcp(127.0.0.1:%d)/beads", city.port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// run leaves statement running on its own session.
	run := func(statement string) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = db.ExecContext(ctx, statement)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
	}
	waitFor := func(countQuery, want string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for got := city.query(countQuery)[0]; got != want; got = city.query(countQuery)[0] {
			select {
			case <-deadline:
				t.Fatalf("%s = %s, want %s", countQuery, got, want)
			case <-tick.C:
			}
		}
	}

	waitFor(query, "0")
	const read = "SELECT SLEEP(8)"
	run(read)
	waitFor("SELECT COUNT(*) FROM information_schema.processlist WHERE info = '"+read+"'", "1")
	waitFor(query, "0") // the read is running and does not count
	run("INSERT INTO a SELECT 100 + SLEEP(4)")
	waitFor(query, "1")
	waitFor(query, "0") // the writer goes quiet
}
