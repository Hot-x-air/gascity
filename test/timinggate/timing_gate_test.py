"""Tests schemas/timing-gate: make-copy.sh, fill.py and gate.sh against stand-ins for dolt, gc and bd.

The stand-ins are one Python script under three names. It keeps the "live" rows, the indexes of the copy and what it
saw in files beside itself, and it is slow when a test says so. Nothing here starts a real dolt server.
"""

import json
import os
import shutil
import signal
import socket
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

# Not resolved: under Bazel the file is a link, and the scripts sit beside it in the runfiles.
ROOT = Path(__file__).absolute().parents[2]
GATE = ROOT / "schemas" / "timing-gate"

STAND_IN = r'''#!/usr/bin/env python3
import json, os, re, socket, sys, time
HERE = os.environ.get('STAND_DIR') or __import__('pathlib').Path(__file__).resolve().parent.parent.parent / 'stand'
NAME = os.path.basename(sys.argv[0])
REAL = os.path.basename(os.path.realpath(sys.argv[0]))
ARGS = sys.argv[1:]

def load(name, default):
    try:
        with open(os.path.join(HERE, name)) as f:
            return json.load(f)
    except FileNotFoundError:
        return default

def save(name, value):
    with open(os.path.join(HERE, name), 'w') as f:
        json.dump(value, f)

def slow(path):
    """Sleeps when the change under test is in place (an index) or was asked to be slow once."""
    indexes, once = load('indexes.json', []), load('once.json', [])
    if 'slow_' + path in indexes or REAL == 'bd-slow' and path == 'bdready':
        time.sleep(1.5)
    if path in once:
        once.remove(path)
        save('once.json', once)
        time.sleep(1.5)

if NAME == 'gc':
    if ARGS[:2] == ['hook', 'pi']:
        slow('claim')
        print('{"action":"work","reason":"claimed"}')
    sys.exit(0)

if NAME == 'bd':
    if ARGS[:1] == ['create']:
        sys.exit(0)
    path = 'bdready' if 'ready' in ARGS else 'bdlist'
    slow(path)
    if load('bd_error.json', False):
        print('error: no such table', file=sys.stderr)
        sys.exit(1)
    # Ticket text that reads like an error must not count as one.
    print('[{"title":"kernel panic on the NAS"}]\nerror in the description of a ticket')
    sys.exit(0)

if 'sql-server' in ARGS:
    text = open(ARGS[ARGS.index('--config') + 1]).read()
    with open(os.path.join(HERE, 'server.yaml'), 'w') as f:
        f.write(text)
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(('127.0.0.1', int(re.search(r'port: (\d+)', text).group(1))))
    s.listen(64)
    while True:
        s.accept()[0].close()

port = int(ARGS[ARGS.index('--port') + 1])
query = ARGS[ARGS.index('-q') + 1] if '-q' in ARGS else None
as_json = 'json' in ARGS
tables = load('tables.json', {})
is_live = port == load('live_port.json', 0)

def answer(rows):
    if as_json:
        print(json.dumps({'rows': rows}))
    elif rows:
        print(','.join(rows[0]))
        for row in rows:
            print(','.join(str(v) for v in row.values()))

if query == 'SELECT * FROM dolt_ignore':
    answer([])
    sys.exit(0)
if query is None:
    with open(os.path.join(HERE, 'filled.sql'), 'w') as f:
        f.write(sys.stdin.read())
    sys.exit(0)

statements = [s for s in query.split(';') if s.strip()]
show_create = re.findall(r'SHOW CREATE TABLE `(\w+)`', query)
if query == 'SHOW FULL TABLES':
    answer([{'Tables_in_hq': name, 'Table_type': 'BASE TABLE'} for name in tables])
elif show_create:
    indexes = '' if is_live else ' '.join(load('indexes.json', []))
    answer([{'Table': t, 'Create Table': f'CREATE TABLE `{t}` () {indexes} AUTO_INCREMENT={time.time_ns()}'}
            for t in show_create])
elif query.startswith('SHOW COLUMNS FROM'):
    table = query.split('`')[1]
    answer(tables[table]['columns'])
elif query.startswith('SELECT * FROM `'):
    table = query.split('`')[1]
    rows = tables[table]['rows']
    if not is_live:
        # The copy holds the columns that were inserted, and of the rows those whose first value was.
        sql = open(os.path.join(HERE, 'filled.sql')).read()
        found = re.search(r'INSERT INTO `%s` \(([^)]*)\)' % table, sql)
        names = re.findall(r'`(\w+)`', found.group(1)) if found else []
        rows = [{n: row[n] for n in names if n in row} for row in rows
                if "('%s'," % next(iter(row.values())) in sql]
        if load('damage.json', False):
            rows = [dict(row, metadata='{}') if 'metadata' in row else row for row in rows]
    answer(rows)
elif query.startswith(('CREATE INDEX', 'DROP INDEX')):
    if is_live:
        sys.exit('stand-in: a change reached the live server')
    name = query.split()[2]
    indexes = load('indexes.json', [])
    indexes = indexes + [name] if query.startswith('CREATE') else [i for i in indexes if i != name]
    save('indexes.json', indexes)
elif query.startswith('FAIL'):
    sys.exit('error: the change failed')
else:
    if 'gc.root_bead_id' in query and query.startswith('SELECT id'):
        slow('rootlookup')
    answer([{'a': 1}] * len(statements[:1]) if query.startswith('SELECT') else [])
'''

TABLES = {
    "issues": {
        "columns": [
            {"Field": "id", "Extra": ""},
            {"Field": "metadata", "Extra": "DEFAULT_GENERATED"},
            {"Field": "created_at", "Extra": "DEFAULT_GENERATED on update CURRENT_TIMESTAMP"},
            {"Field": "doubled", "Extra": "STORED GENERATED"},
            {"Field": "shadow", "Extra": "VIRTUAL GENERATED"},
        ],
        "rows": [{"id": "gc-1", "metadata": {"gc.root_bead_id": "gc-0"}, "created_at": "2026-12-01 10:00:00",
                  "doubled": 2, "shadow": 2}],
    },
    "config": {
        "columns": [{"Field": "key", "Extra": ""}, {"Field": "value", "Extra": ""}],
        "rows": [{"key": "issue_prefix", "value": "gc"}, {"key": "github.token", "value": "s3cret"},
                 {"key": "api_KEY", "value": "s3cret"}, {"key": "db.password", "value": "s3cret"},
                 {"key": "client_secret", "value": "s3cret"}],
    },
    "events": {"columns": [{"Field": "id", "Extra": ""}], "rows": [{"id": "event-row"}]},
}


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def listening(port):
    with socket.socket() as s:
        return s.connect_ex(("127.0.0.1", port)) == 0


class TimingGateTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.stand = self.tmp / "stand"
        self.stand.mkdir()
        for name in ("dolt", "gc", "bd", "bd-slow"):
            path = self.stand / name
            text = STAND_IN.replace("os.environ.get('STAND_DIR') or __import__('pathlib').Path(__file__).resolve().parent.parent.parent / 'stand'", repr(str(self.stand)))
            path.write_text(text + ("# the new build\n" if name == "bd-slow" else ""))
            path.chmod(0o755)
        self.live = socket.socket()
        self.live.bind(("127.0.0.1", 0))
        self.live.listen(64)
        self.live_port = self.live.getsockname()[1]
        self.port = free_port()
        self.put("live_port.json", self.live_port)
        self.put("tables.json", TABLES)
        self.city = self.tmp / "city"
        (self.city / ".beads").mkdir(parents=True)
        (self.city / ".beads" / "metadata.json").write_text(
            json.dumps({"project_id": "p", "dolt_server_port": self.live_port}))
        (self.city / ".beads" / "config.yaml").write_text("issue_prefix: gc\n")
        self.copy = self.tmp / "copy"

    def tearDown(self):
        self.stop_server()
        self.live.close()
        shutil.rmtree(self.tmp, ignore_errors=True)

    def put(self, name, value):
        (self.stand / name).write_text(json.dumps(value))

    def server_pids(self):
        wanted = str(self.copy / "server.yaml").encode()
        pids = []
        for entry in Path("/proc").glob("[0-9]*"):
            try:
                if wanted in (entry / "cmdline").read_bytes().split(b"\0"):
                    pids.append(int(entry.name))
            except OSError:
                pass
        return pids

    def stop_server(self):
        for pid in self.server_pids():
            os.kill(pid, signal.SIGKILL)

    def env(self, **extra):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("GC_", "BEADS_", "GATE_", "LIVE_"))}
        env.update(GC=str(self.stand / "gc"), BD=str(self.stand / "bd"), DOLT=str(self.stand / "dolt"),
                   PYTHONDONTWRITEBYTECODE="1")
        env.update(extra)
        return env

    def run_script(self, args, **extra):
        done = subprocess.run(args, env=self.env(**extra), capture_output=True, text=True, timeout=120)
        return done.returncode, done.stdout + done.stderr

    def make_copy(self, **extra):
        settings = {"LIVE_CITY": str(self.city), "GATE_DIR": str(self.copy), "GATE_PORT": str(self.port)}
        settings.update(extra)
        return self.run_script(["bash", str(GATE / "make-copy.sh")], **settings)

    def made_copy(self):
        rc, out = self.make_copy()
        self.assertEqual(rc, 0, out)

    def gate(self, up="true", down="true", **extra):
        settings = {"GATE_DIR": str(self.copy), "N": "1", "SLACK": "800"}
        settings.update(extra)
        return self.run_script(["bash", str(GATE / "gate.sh"), up, down], **settings)

    def verdict(self, want_rc, want, rc_out):
        rc, out = rc_out
        self.assertEqual(rc, want_rc, out)
        self.assertIn(want, out)
        return out

    # make-copy.sh and fill.py

    def test_copy_keeps_expression_default_columns_and_leaves_out_secrets_and_events(self):
        self.made_copy()
        sql = (self.stand / "filled.sql").read_text()
        self.assertIn("INSERT INTO `issues` (`id`,`metadata`,`created_at`) VALUES", sql)
        self.assertIn("gc.root_bead_id", sql)
        self.assertIn("('issue_prefix','gc')", sql)
        self.assertNotIn("s3cret", sql)
        self.assertNotIn("event-row", sql)
        server = (self.stand / "server.yaml").read_text()
        for setting in ('dolt_stats_enabled: "OFF"', 'dolt_stats_gc_enabled: "OFF"',
                        'dolt_stats_memory_only: "ON"', 'dolt_stats_paused: "ON"'):
            self.assertIn(setting, server)
        self.assertFalse((self.copy / "server.pid").exists())
        self.assertTrue(listening(self.port))

    def test_copy_that_differs_from_live_fails_and_stops_its_server(self):
        self.put("damage.json", True)
        rc, out = self.make_copy()
        self.assertNotEqual(rc, 0, out)
        self.assertIn("fill: issues: the copy does not hold what was read", out)
        for _ in range(50):
            if not self.server_pids():
                break
            time.sleep(0.1)
        self.assertEqual(self.server_pids(), [], out)

    def test_copy_says_when_it_finds_no_live_port(self):
        (self.city / ".beads" / "metadata.json").write_text('{"project_id":"p"}')
        self.verdict(1, "cannot tell the port of the live server", self.make_copy())

    # gate.sh: the four proofs

    def test_slow_change_fails_and_no_change_passes(self):
        self.made_copy()
        out = self.verdict(1, "GATE FAIL bdready", self.gate(
            'q "CREATE INDEX slow_bdready ON issues (id)"', 'q "DROP INDEX slow_bdready ON issues"',
            GC="/bin/false", BD="/bin/false"))
        self.assertIn("second round for: bdready", out)
        self.verdict(0, "GATE PASS", self.gate())

    def test_slow_claim_and_lookup_fail(self):
        self.made_copy()
        self.verdict(1, "GATE FAIL rootlookup claim", self.gate(
            'q "CREATE INDEX slow_claim ON issues (id)"; q "CREATE INDEX slow_rootlookup ON issues (id)"',
            'q "DROP INDEX slow_claim ON issues"; q "DROP INDEX slow_rootlookup ON issues"'))

    def test_change_that_fails_gives_no_result_and_the_copy_is_then_refused(self):
        self.made_copy()
        self.verdict(2, "the change itself failed", self.gate('q "FAIL"'))
        self.verdict(2, "failed or was cut off", self.gate())

    def test_live_port_and_other_ports_are_refused(self):
        self.made_copy()
        self.verdict(2, "is the live server's", self.gate(GATE_PORT=str(self.live_port)))
        self.verdict(2, "is not the copy's", self.gate(GATE_PORT=str(free_port())))

    # gate.sh: what must not pass

    def test_path_slow_only_once_passes_after_the_second_round(self):
        self.made_copy()
        # The first UP makes the unmeasured warm-up and the measured call of bdlist slow, the second UP nothing.
        up = f"""test -e {self.stand}/asked || echo '["bdlist","bdlist"]' >{self.stand}/once.json; : >{self.stand}/asked"""
        out = self.verdict(0, "GATE PASS", self.gate(up))
        self.assertIn("second round for: bdlist", out)

    def test_change_present_before_or_left_after_gives_no_result(self):
        self.made_copy()
        self.put("indexes.json", ["slow_bdready"])
        self.verdict(2, "not as make-copy.sh left them", self.gate())
        self.put("indexes.json", [])
        self.verdict(2, "DOWN did not put the copy back", self.gate('q "CREATE INDEX slow_bdlist ON issues (id)"'))
        self.put("indexes.json", [])
        self.verdict(2, "failed or was cut off", self.gate())

    def test_new_build_is_timed_and_must_be_linked_back(self):
        self.made_copy()
        old, new = self.stand / "bd", self.stand / "bd-slow"
        link = 'ln -sfn {} "$GATE_DIR/bin/bd"'
        self.verdict(1, "GATE FAIL bdready", self.gate(link.format(new), link.format(old), BD=str(old)))
        self.verdict(2, "DOWN did not put the copy back", self.gate(link.format(new)))

    def test_up_and_down_see_only_the_copy(self):
        self.made_copy()
        seen = self.tmp / "seen"
        record = f'{{ pwd; command -v bd gc dolt; env; }} >>{seen}'
        self.verdict(0, "GATE PASS", self.gate(record, record, BEADS_DIR="/live/.beads",
                                               BEADS_DOLT_SERVER_PORT=str(self.live_port), GC_CITY="/live",
                                               GC_TIMING_GATE_PASSED="1"))
        lines = seen.read_text().splitlines()
        self.assertEqual(lines[:4], [str(self.copy / "claimcity"), str(self.copy / "bin" / "bd"),
                                     str(self.copy / "bin" / "gc"), str(self.copy / "bin" / "dolt")])
        env = dict(line.split("=", 1) for line in lines if "=" in line)
        self.assertEqual(env["BEADS_DOLT_SERVER_PORT"], str(self.port))
        self.assertEqual(env["GC_DOLT_PORT"], str(self.port))
        self.assertEqual(env["BEADS_DIR"], str(self.copy / "claimcity" / ".beads"))
        self.assertEqual(env["GC_CITY"], str(self.copy / "claimcity"))
        self.assertEqual(env["HOME"], str(self.copy / "home"))
        self.assertNotIn("GC_TIMING_GATE_PASSED", env)

    def test_error_of_a_path_fails(self):
        self.made_copy()
        self.put("bd_error.json", True)
        out = self.verdict(1, "GATE FAIL", self.gate())
        self.assertIn("before:bdready-error", out)

    def test_run_that_measured_nothing_or_only_part_gives_no_result(self):
        self.made_copy()
        for settings, want in (({"N": "0"}, "N must be"), ({"N": "x"}, "N must be"),
                               ({"PATHS": "  "}, "PATHS names no path"), ({"PATHS": "bogus"}, "no path named"),
                               ({"PATHS": "join probe"}, "only some paths were timed")):
            with self.subTest(settings=settings):
                out = self.verdict(2, want, self.gate(**settings))
                self.assertNotIn("GATE PASS", out)

    # schemas/metadata-lookup-index

    def test_migrate_refuses_without_a_passed_gate(self):
        script = ROOT / "schemas" / "metadata-lookup-index" / "migrate.sh"
        self.verdict(1, "failed the timing gate",
                     self.run_script(["bash", str(script)], GC_TIMING_GATE_PASSED="", GC_DOLT_PORT="1"))


if __name__ == "__main__":
    unittest.main()
