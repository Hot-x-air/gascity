//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The metadata-lookup-index migration (schemas/metadata-lookup-index,
// gc-snsf.248) runs against the live city Dolt server, so these tests run
// its shell scripts against a scratch sql-server only. Each subtest gets its
// own database shaped like bd's: issues is versioned, wisps is listed in
// dolt_ignore and never reaches HEAD.

// metadataIndexDoltDouble is a DOLT_BIN test double. It passes every call to
// the real dolt, except that the first call whose arguments contain
// FAULT_MATCH, while the FAULT_ONCE file exists, gets one scripted fault:
//
//	fail    exit 1 before the call reaches Dolt
//	writer  run FAULT_SQL as another session first, then pass the call through
//	rewrite point the call's dolt_diff_summary at a branch that does not
//	        exist, so the real query fails inside Dolt
const metadataIndexDoltDouble = `#!/usr/bin/env bash
set -u
hit=
for arg in "$@"; do
    case "$arg" in *"${FAULT_MATCH:-}"*) hit=1 ;; esac
done
if [ -n "${FAULT_ONCE:-}" ] && [ -n "$hit" ] && [ -f "$FAULT_ONCE" ]; then
    rm -f "$FAULT_ONCE"
    case "$FAULT_KIND" in
        fail)
            echo "injected failure" >&2
            exit 1
            ;;
        writer)
            "$REAL_DOLT" --host "$GC_DOLT_HOST" --port "$GC_DOLT_PORT" --user "$GC_DOLT_USER" --no-tls sql -q "$FAULT_SQL" >/dev/null || exit 1
            ;;
        rewrite)
            from="dolt_diff_summary('HEAD'"
            to="dolt_diff_summary('gc-no-such-branch'"
            args=()
            for arg in "$@"; do
                args+=("${arg//"$from"/"$to"}")
            done
            exec "$REAL_DOLT" "${args[@]}"
            ;;
    esac
fi
exec "$REAL_DOLT" "$@"
`

type metadataIndexFault struct {
	kind  string // fail, writer or rewrite
	match string
	sql   string
}

type metadataIndexHarness struct {
	t      *testing.T
	dolt   string
	port   int
	db     string
	double string
	script string
}

func newMetadataIndexHarness(t *testing.T) func(t *testing.T, name string) *metadataIndexHarness {
	t.Helper()
	_, port, _, cleanup := startRealDoltServer(t, filepath.Join(t.TempDir(), "metadata_index_server"), "")
	t.Cleanup(cleanup)
	doltPath := os.Getenv("GC_DOLT_REAL_BINARY")
	if doltPath == "" {
		var err error
		if doltPath, err = exec.LookPath("dolt"); err != nil {
			t.Skip("dolt not installed")
		}
	}
	double := filepath.Join(t.TempDir(), "dolt-double")
	if err := os.WriteFile(double, []byte(metadataIndexDoltDouble), 0o755); err != nil {
		t.Fatal(err)
	}
	base := &metadataIndexHarness{
		t:      t,
		dolt:   doltPath,
		port:   port,
		double: double,
		script: filepath.Join(repoRootForLint(t), "schemas", "metadata-lookup-index"),
	}
	return func(t *testing.T, name string) *metadataIndexHarness {
		h := *base
		h.t = t
		h.db = name
		h.sql("CREATE DATABASE `" + name + "`; USE `" + name + "`;" +
			" CREATE TABLE issues (id varchar(64) PRIMARY KEY, status varchar(32), metadata json);" +
			" CREATE TABLE wisps (id varchar(64) PRIMARY KEY, status varchar(32), metadata json);" +
			" INSERT INTO dolt_ignore VALUES ('wisps', true);" +
			` INSERT INTO issues VALUES ('i1', 'open', '{"gc.root_bead_id":"r1"}');` +
			` INSERT INTO wisps VALUES ('w1', 'open', '{"gc.root_bead_id":"r1"}');` +
			" CALL DOLT_ADD('-A'); CALL DOLT_COMMIT('-m', 'base');")
		return &h
	}
}

// sql runs query against the scratch server and returns its CSV output.
func (h *metadataIndexHarness) sql(query string) string {
	h.t.Helper()
	cmd := exec.Command(h.dolt, "--host", "127.0.0.1", "--port", fmt.Sprintf("%d", h.port), "--user", "root", "--no-tls",
		"sql", "--result-format", "csv", "-q", query)
	cmd.Env = append(os.Environ(), "DOLT_CLI_PASSWORD=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("dolt sql %q: %v\n%s", query, err, out)
	}
	return string(out)
}

func (h *metadataIndexHarness) use(query string) string {
	h.t.Helper()
	return h.sql("USE `" + h.db + "`; " + query)
}

// run runs migrate.sh or rollback.sh against this database only. Every
// connection setting is explicit and the city discovery variables are
// dropped, so the script cannot reach any other server.
func (h *metadataIndexHarness) run(script string, fault *metadataIndexFault) (string, error) {
	h.t.Helper()
	env := make([]string, 0, len(os.Environ())+12)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GC_DOLT_") || strings.HasPrefix(name, "BEADS_") ||
			strings.HasPrefix(name, "GC_CITY") || name == "DOLT_BIN" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GC_DOLT_DATABASE="+h.db,
		"GC_DOLT_HOST=127.0.0.1",
		fmt.Sprintf("GC_DOLT_PORT=%d", h.port),
		"GC_DOLT_USER=root",
		"GC_DOLT_PASSWORD=",
		"GC_TIMING_GATE_PASSED=1", // a scratch server, never a live store
		"REAL_DOLT="+h.dolt,
		"DOLT_BIN="+h.double,
	)
	if fault != nil {
		once := filepath.Join(h.t.TempDir(), "fault-once")
		if err := os.WriteFile(once, nil, 0o644); err != nil {
			h.t.Fatal(err)
		}
		env = append(env, "FAULT_ONCE="+once, "FAULT_KIND="+fault.kind, "FAULT_MATCH="+fault.match, "FAULT_SQL="+fault.sql)
		h.t.Cleanup(func() {
			if _, err := os.Stat(once); err == nil {
				h.t.Errorf("fault %s on %q never fired", fault.kind, fault.match)
			}
		})
	} else {
		env = append(env, "FAULT_ONCE=")
	}
	cmd := exec.Command("bash", filepath.Join(h.script, script))
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h *metadataIndexHarness) mustRun(script string) string {
	h.t.Helper()
	out, err := h.run(script, nil)
	if err != nil {
		h.t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return out
}

// indexesIn reports which of names SHOW CREATE TABLE shows on table, as of
// rev when rev is not empty.
func (h *metadataIndexHarness) indexesIn(table, rev string, names ...string) map[string]bool {
	h.t.Helper()
	query := "SHOW CREATE TABLE `" + table + "`"
	if rev != "" {
		query += " AS OF '" + rev + "'"
	}
	out := h.use(query + ";")
	got := map[string]bool{}
	for _, name := range names {
		got[name] = strings.Contains(out, "KEY `"+name+"`")
	}
	return got
}

func (h *metadataIndexHarness) wantIndexes(table, rev string, want bool, names ...string) {
	h.t.Helper()
	for name, has := range h.indexesIn(table, rev, names...) {
		if has != want {
			where := rev
			if where == "" {
				where = "the working set"
			}
			h.t.Errorf("index %s on %s in %s: present=%v, want %v", name, table, where, has, want)
		}
	}
}

func (h *metadataIndexHarness) commitCount() string {
	h.t.Helper()
	return strings.TrimSpace(h.use("SELECT COUNT(*) FROM dolt_log;"))
}

func (h *metadataIndexHarness) wantNothingStaged() {
	h.t.Helper()
	out := h.use("SELECT table_name FROM dolt_status WHERE staged;")
	if strings.TrimSpace(out) != "table_name" {
		h.t.Errorf("staged tables after a refused commit:\n%s", out)
	}
}

var (
	issuesMetadataIndexes = []string{"idx_issues_gc_root_bead_id", "idx_issues_gc_source_bead_id"}
	wispsMetadataIndexes  = []string{"idx_wisps_gc_root_bead_id", "idx_wisps_gc_source_bead_id"}
)

func TestMetadataLookupIndexMigrationOnScratchDolt(t *testing.T) {
	newDB := newMetadataIndexHarness(t)

	// The indexes failed the timing gate: without its pass nothing runs.
	t.Run("refuses without a passed timing gate", func(t *testing.T) {
		cmd := exec.Command("bash", filepath.Join(repoRootForLint(t), "schemas", "metadata-lookup-index", "migrate.sh"))
		cmd.Env = append(os.Environ(), "GC_TIMING_GATE_PASSED=", "GC_DOLT_PORT=1")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "failed the timing gate") {
			t.Fatalf("migrate without the gate: err=%v, want the refusal\n%s", err, out)
		}
	})

	// P20-1: a commit refused because another writer's issues row landed
	// after the indexes were created, then the advised rerun once that row
	// is gone. The rerun must commit from HEAD's state, not report "no
	// changes" because every index is already in the working set.
	t.Run("rerun commits after a refused commit", func(t *testing.T) {
		h := newDB(t, "rerun_after_refusal")
		out, err := h.run("migrate.sh", &metadataIndexFault{
			kind:  "writer",
			match: "DOLT_ADD",
			sql:   "USE `rerun_after_refusal`; INSERT INTO issues VALUES ('writer-row', 'open', '{}');",
		})
		if err == nil || !strings.Contains(out, "issues has uncommitted row changes; not committing them") {
			t.Fatalf("migrate with another writer's row at commit time: err=%v, want the refusal\n%s", err, out)
		}
		h.wantNothingStaged()
		h.wantIndexes("issues", "", true, issuesMetadataIndexes...)
		h.wantIndexes("issues", "HEAD", false, issuesMetadataIndexes...)
		if rows := h.use("SELECT id FROM issues AS OF 'HEAD' WHERE id = 'writer-row';"); strings.Contains(rows, "writer-row") {
			t.Fatalf("the other writer's row reached HEAD:\n%s", rows)
		}

		h.use("DELETE FROM issues WHERE id = 'writer-row';")
		before := h.commitCount()
		out = h.mustRun("migrate.sh")
		if strings.Contains(out, "no changes needed") || strings.Contains(out, "nothing to commit") {
			t.Fatalf("rerun skipped the commit:\n%s", out)
		}
		h.wantIndexes("issues", "HEAD", true, issuesMetadataIndexes...)
		if after := h.commitCount(); after == before {
			t.Fatalf("rerun made no Dolt commit (dolt_log count %s)", after)
		}
	})

	// P20-1 for the rollback: a Dolt commit that fails outright, then the
	// rerun. HEAD must lose both issues indexes.
	t.Run("rollback rerun commits after a failed commit", func(t *testing.T) {
		h := newDB(t, "rollback_after_failure")
		h.mustRun("migrate.sh")
		out, err := h.run("rollback.sh", &metadataIndexFault{kind: "fail", match: "DOLT_ADD"})
		if err == nil || !strings.Contains(out, "Dolt commit failed") {
			t.Fatalf("rollback with a failing commit: err=%v, want the commit failure\n%s", err, out)
		}
		h.wantIndexes("issues", "", false, issuesMetadataIndexes...)
		h.wantIndexes("issues", "HEAD", true, issuesMetadataIndexes...)

		out = h.mustRun("rollback.sh")
		if strings.Contains(out, "no rollback changes needed") || strings.Contains(out, "nothing to commit") {
			t.Fatalf("rollback rerun skipped the commit:\n%s", out)
		}
		h.wantIndexes("issues", "HEAD", false, issuesMetadataIndexes...)
	})

	// P20-2: the row-change check fails closed. When the start check cannot
	// read dolt_diff_summary the run stops before any DDL.
	t.Run("start guard fails closed", func(t *testing.T) {
		h := newDB(t, "start_guard_fails_closed")
		out, err := h.run("migrate.sh", &metadataIndexFault{kind: "rewrite", match: "dolt_diff_summary"})
		if err == nil || !strings.Contains(out, "cannot read dolt_diff_summary") {
			t.Fatalf("migrate with an unreadable diff summary: err=%v, want it to stop\n%s", err, out)
		}
		h.wantIndexes("issues", "", false, issuesMetadataIndexes...)
		h.wantIndexes("wisps", "", false, wispsMetadataIndexes...)
	})

	// P20-2: the check inside the commit session. It runs in the same
	// session and transaction as DOLT_ADD, so when its query fails inside
	// Dolt the session stops before DOLT_ADD and nothing is staged.
	t.Run("commit guard fails closed", func(t *testing.T) {
		h := newDB(t, "commit_guard_fails_closed")
		out, err := h.run("migrate.sh", &metadataIndexFault{kind: "rewrite", match: "DOLT_ADD"})
		if err == nil || !strings.Contains(out, "Dolt commit failed") || !strings.Contains(out, "gc-no-such-branch") {
			t.Fatalf("migrate with a failing in-session check: err=%v, want the commit to fail\n%s", err, out)
		}
		h.wantNothingStaged()
		h.wantIndexes("issues", "HEAD", false, issuesMetadataIndexes...)

		h.mustRun("migrate.sh")
		h.wantIndexes("issues", "HEAD", true, issuesMetadataIndexes...)
	})

	// PR 59 review F7: DOLT_COMMIT takes everything staged, so a table another
	// session has staged stops the commit, in both scripts.
	t.Run("another session's staged table is refused", func(t *testing.T) {
		h := newDB(t, "other_table_staged")
		h.use("CREATE TABLE other (id int PRIMARY KEY); CALL DOLT_ADD('other');")
		out, err := h.run("migrate.sh", nil)
		if err == nil || !strings.Contains(out, "has staged a table other than issues") {
			t.Fatalf("migrate with another table staged: err=%v, want the refusal\n%s", err, out)
		}
		h.wantIndexes("issues", "HEAD", false, issuesMetadataIndexes...)
		h.use("CALL DOLT_COMMIT('-m', 'the other session');")
		h.mustRun("migrate.sh")
		h.wantIndexes("issues", "HEAD", true, issuesMetadataIndexes...)

		h.use("CREATE TABLE other2 (id int PRIMARY KEY); CALL DOLT_ADD('other2');")
		out, err = h.run("rollback.sh", nil)
		if err == nil || !strings.Contains(out, "has staged a table other than issues") {
			t.Fatalf("rollback with another table staged: err=%v, want the refusal\n%s", err, out)
		}
		h.wantIndexes("issues", "HEAD", true, issuesMetadataIndexes...)
	})

	// PR 59 review F8: with every index in place there is nothing to do, so
	// another writer's uncommitted row is no reason to fail.
	t.Run("a finished migration passes beside uncommitted rows", func(t *testing.T) {
		h := newDB(t, "finished_beside_rows")
		h.mustRun("migrate.sh")
		h.use("INSERT INTO issues VALUES ('writer-row', 'open', '{}');")
		before := h.commitCount()
		h.mustRun("migrate.sh")
		if after := h.commitCount(); after != before {
			t.Fatalf("rerun made a Dolt commit (dolt_log count %s, was %s)", after, before)
		}
	})

	// P20-3: wisps stays dolt_ignore'd. Its indexes are in the working set
	// only, never in HEAD, and a run re-creates any that are missing without
	// a new commit.
	t.Run("wisps indexes live in the working set and are re-applied", func(t *testing.T) {
		h := newDB(t, "wisps_working_set")
		h.mustRun("migrate.sh")
		h.wantIndexes("wisps", "", true, wispsMetadataIndexes...)
		tables := strings.Fields(h.use("SHOW TABLES AS OF 'HEAD';"))
		if !slices.Contains(tables, "issues") || slices.Contains(tables, "wisps") {
			t.Fatalf("HEAD tables %v, want issues and no wisps", tables)
		}
		if status := h.use("SELECT table_name FROM dolt_status;"); strings.TrimSpace(status) != "table_name" {
			t.Fatalf("migrate left uncommitted changes:\n%s", status)
		}

		h.use("DROP INDEX idx_wisps_gc_root_bead_id ON wisps; DROP INDEX idx_wisps_gc_source_bead_id ON wisps;")
		before := h.commitCount()
		out := h.mustRun("migrate.sh")
		if !strings.Contains(out, "created idx_wisps_gc_root_bead_id") || !strings.Contains(out, "nothing to commit") {
			t.Fatalf("rerun did not re-create the wisps indexes without a commit:\n%s", out)
		}
		h.wantIndexes("wisps", "", true, wispsMetadataIndexes...)
		if after := h.commitCount(); after != before {
			t.Fatalf("re-creating the wisps indexes made a Dolt commit (dolt_log count %s, was %s)", after, before)
		}
	})
}
