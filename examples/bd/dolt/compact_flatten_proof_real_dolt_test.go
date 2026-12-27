//go:build (integration || dolt_integration) && unix

package dolt_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The two rules of the flatten, against a real server: a commit is never
// dropped, and history is never deleted unless HEAD is proven to keep it.

const (
	preflightBranch = "__gc_compact_preflight_beads"
	// One commit that adds, removes and keeps rows: ids 1 2 3 become 1 3 500.
	flattenWriter = "INSERT INTO a VALUES (500); DELETE FROM a WHERE id = 2; CALL DOLT_COMMIT('-Am', 'writer commit')"
	// Kills the compactor: the topmost ancestor that is running run.sh.
	killCompactor = `p=$PPID
while :; do
  up=$(ps -o ppid= -p "$p" | tr -d ' ')
  case "$(ps -o args= -p "$up")" in *compact/run.sh*) p=$up ;; *) break ;; esac
done
kill -9 "$p"
exit 1`
)

// withFault returns the city behind a dolt wrapper that numbers the compactor's
// SQL calls and runs body in place of call "at". body sees the query in $query,
// the real binary in $real, and can write as another client with "writer".
// calls reports how many calls the last run made.
func (c safetyCity) withFault(at int, body string) (faulty safetyCity, calls func() int) {
	c.t.Helper()
	dir := c.t.TempDir()
	counter := filepath.Join(dir, "n")
	writeExecutable(c.t, filepath.Join(dir, "dolt"), fmt.Sprintf(`#!/bin/sh
real=%q
case " $* " in *" -q "*) ;; *) exec "$real" "$@" ;; esac
for query; do :; done
n=$(cat %q 2>/dev/null)
n=$((${n:-0} + 1))
echo "$n" > %q
writer() {
  DOLT_CLI_PASSWORD= "$real" --host 127.0.0.1 --port %d --user root --no-tls --use-db beads sql -q "$1" >/dev/null 2>&1
}
if [ "$n" = %d ]; then
%s
fi
exec "$real" "$@"
`, c.doltPath, counter, counter, c.port, at, body))
	faulty = c
	faulty.doltPath = filepath.Join(dir, "dolt")
	return faulty, func() int {
		data, err := os.ReadFile(counter)
		if err != nil {
			c.t.Fatal(err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			c.t.Fatal(err)
		}
		return n
	}
}

// withFlattenHook runs the real reset+commit, then injects SQL or a probe
// error in a separate client. A state file identifies the post-flatten window.
func (c safetyCity) withFlattenHook(hook string) safetyCity {
	c.t.Helper()
	wrapped, _ := c.withFault(0, ":")
	data, err := os.ReadFile(wrapped.doltPath)
	if err != nil {
		c.t.Fatal(err)
	}
	marker := filepath.Join(c.t.TempDir(), "flattened")
	body := fmt.Sprintf("flattened=%q\n", marker) + hook
	script := strings.TrimSuffix(string(data), "exec \"$real\" \"$@\"\n") + body + "\nexec \"$real\" \"$@\"\n"
	writeExecutable(c.t, wrapped.doltPath, script)
	return wrapped
}

// ignoredWispsCity returns a city whose wisps table was committed and then
// covered by dolt_ignore: row 1 is in HEAD, row 2 only in the working set.
func ignoredWispsCity(t *testing.T) safetyCity {
	city := startSafetyCity(t)
	city.query("CREATE TABLE wisps (id INT PRIMARY KEY, v INT); INSERT INTO wisps VALUES (1, 0); CALL DOLT_ADD('wisps'); CALL DOLT_COMMIT('-m', 'track wisps')")
	city.query("INSERT INTO dolt_ignore VALUES ('wisps', true); CALL DOLT_COMMIT('-Am', 'ignore wisps'); INSERT INTO wisps VALUES (2, 0)")
	return city
}

func (c safetyCity) pins() string {
	return c.query("SELECT COUNT(*) FROM dolt_branches WHERE name = '" + preflightBranch + "'")[0]
}

func TestCompactRealDoltProvesIgnoredWorkingTablesBeforeDroppingHistory(t *testing.T) {
	// Dolt may keep wisps in the flatten commit or leave it staged out of it.
	for _, leaves := range []bool{false, true} {
		for _, tc := range []struct {
			name, before, change, undo, why string
		}{
			{name: "unchanged"},
			{name: "client writes", change: "INSERT INTO wisps VALUES (3, 0); UPDATE wisps SET v = 9 WHERE id = 2"},
			{name: "client changes a committed row", before: "UPDATE wisps SET v = 7 WHERE id = 1", change: "UPDATE wisps SET v = 8 WHERE id = 1"},
			{name: "row put back", before: "UPDATE wisps SET v = 7 WHERE id = 1", change: "UPDATE wisps SET v = 0 WHERE id = 1", undo: "UPDATE wisps SET v = 7 WHERE id = 1", why: "row(s) back to an older committed value"},
			{name: "row put back after a column was added", before: "ALTER TABLE wisps ADD COLUMN note INT; UPDATE wisps SET v = 7 WHERE id = 1", change: "UPDATE wisps SET v = 0 WHERE id = 1", undo: "UPDATE wisps SET v = 7 WHERE id = 1", why: "row(s) back to an older committed value"},
			{name: "lost row", change: "DELETE FROM wisps WHERE id = 2", undo: "INSERT INTO wisps VALUES (2, 0)"},
			{name: "schema", change: "ALTER TABLE wisps ADD COLUMN note INT", undo: "ALTER TABLE wisps DROP COLUMN note"},
			{name: "missing", change: "DROP TABLE wisps", undo: "CREATE TABLE wisps (id INT PRIMARY KEY, v INT); INSERT INTO wisps VALUES (1, 0), (2, 0)"},
		} {
			t.Run(fmt.Sprintf("leaves commit %v/%s", leaves, tc.name), func(t *testing.T) {
				city := ignoredWispsCity(t)
				if tc.before != "" {
					city.query(tc.before)
				}
				// Unstaging wisps in the flatten's own SQL batch drops it from
				// the commit without touching its working rows.
				unstage := ""
				if leaves {
					unstage = `    n=$#
    while [ "$n" -gt 0 ]; do
      arg=$1; shift
      case "$arg" in
        *"CALL DOLT_COMMIT"*) arg="${arg%%CALL DOLT_COMMIT*}CALL DOLT_RESET('wisps'); CALL DOLT_COMMIT${arg#*CALL DOLT_COMMIT}" ;;
      esac
      set -- "$@" "$arg"; n=$((n - 1))
    done
`
				}
				after := ""
				if tc.change != "" {
					after = fmt.Sprintf("    writer %q || exit $?\n", tc.change)
				}
				tested := city.withFlattenHook(`case "$query" in
  *DOLT_RESET*"compaction: flatten history"*)
` + unstage + `    "$real" "$@" || exit $?
` + after + `    exit 0 ;;
esac`)
				out, err := tested.compact()
				if err != nil {
					t.Fatalf("flatten failed: %v\n%s", err, out)
				}
				if got := city.query("SHOW TABLES AS OF HEAD LIKE 'wisps'"); (len(got) == 0) != leaves {
					t.Fatalf("fixture: wisps in HEAD = %v\n%s", got, out)
				}
				if tc.undo != "" {
					if city.pins() != "1" || !strings.Contains(out, "keeping the preflight branch") || !strings.Contains(out, tc.why) {
						t.Fatalf("unproven state did not retain the pin: %s", out)
					}
					city.savedRowsAreOwnerOnly()
					if out, err = city.compact(); err != nil || city.pins() != "1" {
						t.Fatalf("retry forgot original working-set snapshot: %v\n%s", err, out)
					}
					city.query(tc.undo)
					if out, err = city.compact(); err != nil {
						t.Fatalf("retry after proof failed: %v\n%s", err, out)
					}
				}
				if city.pins() != "0" {
					t.Fatalf("proof did not release history:\n%s", out)
				}
				if _, err := os.Stat(city.savedRows()); !os.IsNotExist(err) {
					t.Fatalf("saved rows outlived the proof: %v\n%s", err, out)
				}
			})
		}
	}
}

func (c safetyCity) savedRows() string {
	return filepath.Join(c.cityPath, ".gc", "runtime", "packs", "dolt", "compact-ignored-rows", "beads")
}

func (c safetyCity) savedRowsAreOwnerOnly() {
	c.t.Helper()
	files := 0
	err := filepath.WalkDir(c.savedRows(), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			files++
		}
		if info.Mode().Perm()&0o077 != 0 {
			c.t.Errorf("%s is readable by others: %v", path, info.Mode())
		}
		return nil
	})
	if err != nil || files == 0 {
		c.t.Fatalf("no saved rows: %v", err)
	}
}

// trackedThenIgnored commits each table with one row and then writes the
// dolt_ignore entries, so the tables are in HEAD whatever the entries say.
func trackedThenIgnored(t *testing.T, entries string, tables ...string) safetyCity {
	city := startSafetyCity(t)
	for _, table := range tables {
		city.query("CREATE TABLE " + table + " (id INT PRIMARY KEY, v INT); INSERT INTO " + table + " VALUES (1, 0); CALL DOLT_ADD('" + table + "'); CALL DOLT_COMMIT('-m', 'track " + table + "')")
	}
	city.query("INSERT INTO dolt_ignore VALUES " + entries + "; CALL DOLT_COMMIT('-Am', 'ignore')")
	return city
}

// Which committed tables dolt_ignore covers is decided as Dolt decides it.
func TestCompactRealDoltReadsDoltIgnoreAsDoltDoes(t *testing.T) {
	city := trackedThenIgnored(t,
		"('wisp_%', true), ('wisp_keep', false), ('q?', true), ('n*', false), ('nx*', true)",
		"wisp_labels", "wisp_keep", "wispy", "qa", "qab", "nope", "nxt")
	// A client writes a covered table during the flatten.
	written := city.withFlattenHook(`case "$query" in
  *DOLT_RESET*"compaction: flatten history"*)
    "$real" "$@" || exit $?
    writer "INSERT INTO wisp_labels VALUES (2, 0)" || exit $?
    exit 0 ;;
esac`)
	out, err := written.compact()
	if err != nil {
		t.Fatalf("flatten failed: %v\n%s", err, out)
	}
	const notice = "-Am cannot stage them):"
	_, covered, found := strings.Cut(out, notice)
	covered, _, _ = strings.Cut(covered, "\n")
	if !found || covered != " nxt qa wisp_labels" {
		t.Fatalf("covered tables = %q\n%s", covered, out)
	}
	if city.pins() != "0" {
		t.Fatalf("a client's insert kept the branch:\n%s", out)
	}
}

func TestCompactRealDoltStopsOnConflictingDoltIgnoreEntries(t *testing.T) {
	city := trackedThenIgnored(t, "('unused', true)", "zap")
	// Left uncommitted: Dolt itself refuses to commit everything under them.
	city.query("INSERT INTO dolt_ignore VALUES ('z*p', true), ('z%p', false)")
	out, err := city.compact()
	if err == nil || !strings.Contains(out, "cannot tell whether dolt_ignore covers committed table=zap") {
		t.Fatalf("want the database stopped: %v\n%s", err, out)
	}
	if got := city.query("SELECT COUNT(*) FROM dolt_log WHERE message = 'track zap'")[0]; got != "1" {
		t.Fatalf("history was rewritten\n%s", out)
	}
}

// The run is killed after the flatten and before any comparison: the recovery
// path compares the served table before it drops the branch.
func TestCompactRealDoltRecoveryProvesIgnoredWorkingTables(t *testing.T) {
	for _, tc := range []struct {
		name, change, undo string
	}{
		{name: "client writes", change: "INSERT INTO wisps VALUES (3, 0)"},
		{name: "lost row", change: "DELETE FROM wisps WHERE id = 2", undo: "INSERT INTO wisps VALUES (2, 0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city := ignoredWispsCity(t)
			killed := city.withFlattenHook(fmt.Sprintf(`case "$query" in
  *DOLT_RESET*"compaction: flatten history"*)
    "$real" "$@" || exit $?
    writer %q || exit $?
%s ;;
esac`, tc.change, killCompactor))
			if out, err := killed.compact(); err == nil || city.pins() != "1" {
				t.Fatalf("fixture: want the run killed with the branch in place: %v\n%s", err, out)
			}
			out, err := city.compact()
			if err != nil {
				t.Fatalf("recovery failed: %v\n%s", err, out)
			}
			if tc.undo != "" {
				if city.pins() != "1" || !strings.Contains(out, "row(s) missing") {
					t.Fatalf("lost row did not retain the pin: %s", out)
				}
				city.query(tc.undo)
				if out, err = city.compact(); err != nil {
					t.Fatalf("retry after proof failed: %v\n%s", err, out)
				}
			}
			if city.pins() != "0" {
				t.Fatalf("proof did not release history:\n%s", out)
			}
		})
	}
}

func TestCompactRealDoltRecoversProbeOnlyQuarantine(t *testing.T) {
	for _, tc := range []struct {
		name, pattern, change, reason string
	}{
		{name: "head", pattern: `"SELECT HASHOF('HEAD')"`, reason: "post-flatten HEAD probe failed"},
		{name: "row count", pattern: `*"COUNT(*) FROM "` + "`a`" + `*`, reason: "post-flatten row count probe failed"},
		{name: "table hash", pattern: `*"DOLT_HASHOF_TABLE('a')"*`, reason: "post-flatten table value hash probe failed"},
		{name: "table list", pattern: `*"information_schema.tables"*`, reason: "post-flatten table list probe failed"},
		{name: "db hash", pattern: `*"DOLT_HASHOF_DB('HEAD')"*`, reason: "post-flatten value hash probe failed"},
		{name: "different head", pattern: `*"DOLT_HASHOF_DB('HEAD')"*`, change: "INSERT INTO a VALUES (8); CALL DOLT_COMMIT('-Am', 'new data')", reason: "post-flatten value hash probe failed"},
		{name: "mixed failure", pattern: `*"information_schema.tables"*`, change: "DELETE FROM a WHERE id = 3", reason: "post-flatten row count decreased"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city := startSafetyCity(t)
			var afterFlatten, beforeProbe string
			if tc.name == "mixed failure" {
				afterFlatten = fmt.Sprintf("    writer %q || exit $?\n", tc.change)
			}
			if tc.name == "different head" {
				beforeProbe = fmt.Sprintf("      writer %q || exit $?\n", tc.change)
			}
			faulty := city.withFlattenHook(`case "$query" in
  *DOLT_RESET*"compaction: flatten history"*)
    "$real" "$@" || exit $?
` + afterFlatten + `    touch "$flattened"; exit ;;
  ` + tc.pattern + `)
    if [ -f "$flattened" ]; then
      rm "$flattened"
` + beforeProbe + `      echo "injected probe failure" >&2
      exit 1
    fi ;;
esac`)
			out, err := faulty.compact()
			marker := filepath.Join(city.cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine", "beads")
			if err == nil || compactMarkerValue(t, marker, "reason") != tc.reason {
				t.Fatalf("want marker reason %q, err=%v\n%s", tc.reason, err, out)
			}
			after, err := city.compact("GC_DOLT_COMPACT_THRESHOLD_COMMITS=500")
			_, statErr := os.Stat(marker)
			pins := city.query("SELECT COUNT(*) FROM dolt_branches WHERE name = '" + preflightBranch + "'")[0]
			if tc.change != "" {
				if err == nil || statErr != nil || pins != "1" {
					t.Fatalf("unproven HEAD or known difference cleared the mark or pin: %v\n%s", err, after)
				}
			} else if err != nil || !os.IsNotExist(statErr) || pins != "0" || !strings.Contains(after, "quarantine marker auto-cleared") {
				t.Fatalf("proof did not clear probe-only quarantine: %v (%v), pins=%s\n%s", err, statErr, pins, after)
			}
		})
	}
}

func (c safetyCity) rows(asOf string) string {
	c.t.Helper()
	return c.query("SELECT GROUP_CONCAT(id ORDER BY id SEPARATOR ' ') FROM a AS OF '" + asOf + "'")[0]
}

// compactorSteps counts the SQL calls of an undisturbed run and finds the flatten.
func compactorSteps(t *testing.T) (total, flatten int) {
	t.Helper()
	city := startSafetyCity(t)
	log := filepath.Join(t.TempDir(), "flatten")
	// A call number that never matches leaves the run alone.
	observed, calls := city.withFault(0, ":")
	script, err := os.ReadFile(observed.doltPath)
	if err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, observed.doltPath, strings.Replace(string(script), "\nwriter() {",
		"\ncase \"$query\" in *\"compaction: flatten history\"*DOLT_GC*) ;; *DOLT_RESET*\"compaction: flatten history\"*) echo \"$n\" > \""+log+"\" ;; esac\nwriter() {", 1))
	if out, err := observed.compact(); err != nil {
		t.Fatalf("undisturbed run failed: %v\n%s", err, out)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("flatten call not seen: %v", err)
	}
	flatten, err = strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return calls(), flatten
}

// eachStep runs check once for every SQL call from first to last.
func eachStep(t *testing.T, first, last int, check func(t *testing.T, step int)) {
	t.Helper()
	slots := make(chan struct{}, 4)
	for step := first; step <= last; step++ {
		t.Run(fmt.Sprintf("call%02d", step), func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			check(t, step)
		})
	}
}

func TestCompactRealDoltWriterAtEveryStepIsNeverDropped(t *testing.T) {
	total, _ := compactorSteps(t)
	eachStep(t, 1, total, func(t *testing.T, step int) {
		city := startSafetyCity(t)
		faulty, _ := city.withFault(step, `writer "`+flattenWriter+`"`)
		first, _ := faulty.compact()
		second, _ := city.compact()
		if got := city.rows("HEAD"); got != "1 3 500" {
			t.Fatalf("rows in HEAD = %q, want the writer's 1 3 500\n%s\n%s", got, first, second)
		}
	})
}

func TestCompactRealDoltKillAtEveryStepKeepsEveryRow(t *testing.T) {
	total, _ := compactorSteps(t)
	eachStep(t, 1, total, func(t *testing.T, step int) {
		city := startSafetyCity(t)
		faulty, _ := city.withFault(step, `"$real" "$@"`+"\n"+killCompactor)
		first, _ := faulty.compact()
		second, err := city.compact()
		if err != nil {
			t.Fatalf("run after the kill failed: %v\n%s\n%s", err, first, second)
		}
		if got := city.rows("HEAD"); got != "1 2 3" {
			t.Fatalf("rows in HEAD = %q\n%s\n%s", got, first, second)
		}
	})
}

// A flatten that loses a row, in a run killed at any later step: the old
// history stays on its branch and no later run deletes it.
func TestCompactRealDoltKilledBeforeTheComparisonNeverDeletesUnprovenHistory(t *testing.T) {
	total, flatten := compactorSteps(t)
	// The flatten call runs reset, the loss, then the commit.
	lose := `case "$query" in
*DOLT_RESET*"compaction: flatten history"*)
  n=$#
  while [ "$n" -gt 0 ]; do arg=$1; shift; set -- "$@" "${arg%%CALL DOLT_COMMIT*}"; n=$((n - 1)); done
  "$real" "$@"
  writer "DELETE FROM a WHERE id = 3; CALL DOLT_COMMIT('-Am', 'compaction: flatten history')"
  ;;
*) "$real" "$@" ;;
esac
`
	eachStep(t, flatten, total, func(t *testing.T, step int) {
		city := startSafetyCity(t)
		lossy, _ := city.withFault(flatten, lose+"exit 0")
		if step == flatten {
			lossy, _ = city.withFault(flatten, lose+killCompactor)
		} else {
			// Lose the row at the flatten, then die at the later step.
			killing, _ := lossy.withFault(step, `"$real" "$@"`+"\n"+killCompactor)
			lossy = killing
		}
		first, _ := lossy.compact()
		kept := func(out string) {
			t.Helper()
			if got := city.rows(preflightBranch); got != "1 2 3" {
				t.Fatalf("old history lost: branch rows = %q\n%s\n%s", got, first, out)
			}
		}
		if city.rows("HEAD") == "1 2 3" {
			return // the run died before the row was lost from HEAD
		}
		second, err := city.compact()
		if err == nil {
			t.Fatalf("run after an unchecked flatten succeeded\n%s\n%s", first, second)
		}
		kept(second)
		if !strings.Contains(second, "integrity quarantine marker exists") {
			t.Fatalf("the quarantine is not reported\n%s", second)
		}
		// An operator who only clears the marker gets the same answer.
		if err := os.RemoveAll(filepath.Join(city.cityPath, ".gc", "runtime", "packs", "dolt", "compact-quarantine")); err != nil {
			t.Fatal(err)
		}
		third, err := city.compact()
		if err == nil || !strings.Contains(third, "not proven equal") {
			t.Fatalf("want the branch compared again, err=%v\n%s", err, third)
		}
		kept(third)
	})
}

// The flatten's commit fails, and a writer commits after the compactor looked
// at HEAD and before it moves HEAD back.
func TestCompactRealDoltRestoreNeverDropsACommit(t *testing.T) {
	city := startSafetyCity(t)
	dir := t.TempDir()
	shim := filepath.Join(dir, "dolt")
	writeExecutable(t, shim, fmt.Sprintf(`#!/bin/sh
real=%q
case "$*" in
  *DOLT_RESET*"compaction: flatten history"*)
    n=$#
    while [ "$n" -gt 0 ]; do arg=$1; shift; set -- "$@" "${arg%%%%CALL DOLT_COMMIT*}"; n=$((n - 1)); done
    "$real" "$@"
    echo "commit failed" >&2
    exit 1
    ;;
  *DOLT_RESET*)
    if [ ! -e %q ]; then
      : > %q
      DOLT_CLI_PASSWORD= "$real" --host 127.0.0.1 --port %d --user root --no-tls --use-db beads sql -q "%s" >/dev/null 2>&1
    fi
    ;;
esac
exec "$real" "$@"
`, city.doltPath, filepath.Join(dir, "wrote"), filepath.Join(dir, "wrote"), city.port, flattenWriter))
	broken := city
	broken.doltPath = shim
	out, err := broken.compact()
	if err == nil || !strings.Contains(out, "a commit landed while restoring") {
		t.Fatalf("want the restore to notice the commit, err=%v\n%s", err, out)
	}
	if got := city.query("SELECT COUNT(*) FROM dolt_log WHERE message = 'writer commit'")[0]; got != "1" {
		t.Fatalf("writer commit dropped from the log\n%s", out)
	}
	if got := city.rows("HEAD"); got != "1 3 500" {
		t.Fatalf("rows in HEAD = %q\n%s", got, out)
	}
}

// A writer commits before the flatten, which also loses a row. The run may
// take the drift for the writer's, so the old history must outlive that
// inference and every later run.
func TestCompactRealDoltWriterRaceDoesNotExcuseALossyFlatten(t *testing.T) {
	_, flatten := compactorSteps(t)
	city := startSafetyCity(t)
	lossy, _ := city.withFault(flatten, `n=$#
while [ "$n" -gt 0 ]; do arg=$1; shift; set -- "$@" "${arg%%CALL DOLT_COMMIT*}"; n=$((n - 1)); done
"$real" "$@"
writer "DELETE FROM a WHERE id = 3; CALL DOLT_COMMIT('-Am', 'compaction: flatten history')"
exit 0`)
	// This writer goes straight to Dolt, so the inner wrapper does not count it.
	raced, _ := lossy.withFault(flatten-1, fmt.Sprintf(`(real=%q; writer "INSERT INTO a VALUES (500), (501); CALL DOLT_COMMIT('-Am', 'writer commit')")`, city.doltPath))
	first, _ := raced.compact()
	second, _ := city.compact()
	third, _ := city.compact()
	if got := city.rows("HEAD"); got != "1 2 500 501" {
		t.Fatalf("fixture: HEAD rows = %q, want the flatten to have lost row 3\n%s", got, first)
	}
	if got := city.query("SELECT COUNT(*) FROM dolt_log")[0]; got != "2" {
		t.Fatalf("fixture: %s commits, want the loss inside the flatten commit\n%s", got, first)
	}
	if got := city.query("SELECT COUNT(*) FROM dolt_branches WHERE name = '" + preflightBranch + "'")[0]; got != "1" {
		t.Fatalf("old history deleted\n%s\n%s\n%s", first, second, third)
	}
	if got := city.rows(preflightBranch); got != "1 2 3" {
		t.Fatalf("branch rows = %q\n%s\n%s", got, first, second)
	}
}
