//go:build (integration || dolt_integration) && unix

package dolt_test

import (
	"fmt"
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
