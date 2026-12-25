# Timing gate

Times a change of the city store on a throwaway copy, before it goes live.

**Rule: a change of a schema, an index or a query of the ready path goes live only after a PASS for that exact version, with the output on its ticket.** A new version of the change needs a new run.

Why: on 25 December 2026 four indexes (`../metadata-lookup-index`) were rehearsed for safety and went live. The lookup they were made for got 10 times faster, and every claim got slower: claims that got work fell from 86 of 104 to 84 of 233. Nobody had timed the ready check that every claim runs.

## Run it

It needs `dolt`, `gc`, `bd`, `jq` and `python3`, and the network once per copy for the pack imports.

1. Make the copy, about two minutes. It starts its own dolt server, reads the live store with `SHOW` and `SELECT` only, leaves out settings that look like secrets and leaves the big event tables empty.

   ```bash
   LIVE_CITY=/path/to/city GATE_DIR=/path/to/new/folder GATE_PORT=30877 ./make-copy.sh
   ```

   Put the folder on disk, not on a RAM disk. `GATE_DB`, `GC`, `BD` and `DOLT` can be set here; `gc` and `bd` should be the builds that will run the change. They are copied into the copy, and `gate.sh` itself always runs the copy's own `bin/gc` and `bin/bd`, so a build installed during a run does not change them.

   The copy's server has the statistics settings of the live one. It is read back after the fill: a row that differs from what was read stops `make-copy.sh`, which then stops its server.

2. Time the change. `UP` makes it on the copy, `DOWN` takes it away; both are shell commands. They run in the claim city of the copy with a clean environment: `q "SQL"` works, `GC_DOLT_*` and `BEADS_DOLT_SERVER_*` point at the copy, and its `gc`, `bd` and `dolt` come first on `PATH`, so a migration script of this repository runs as it is. Name files by their absolute path.

   ```bash
   GATE_DIR=/path/to/new/folder ./gate.sh 'q "CREATE INDEX i ON issues (title)"' 'q "DROP INDEX i ON issues"'
   ```

   A change of a query in `gc` or `bd` is timed by two builds: `UP` points `$GATE_DIR/bin/gc` or `bin/bd` at the new one (`ln -sfn`), `DOWN` back.

   The four indexes that failed (`migrate.sh` refuses without its variable, which the gate's clean environment does not carry over). Set it inside `UP` only, and never export it: an exported one would let a later run through on the live store.

   ```bash
   GATE_DIR=/path/to/new/folder ./gate.sh \
       "GC_TIMING_GATE_PASSED=1 $PWD/../metadata-lookup-index/migrate.sh" "$PWD/../metadata-lookup-index/rollback.sh"
   ```

3. Stop the server and delete the copy:

   ```bash
   pkill -f "sql-server --config /path/to/new/folder/server[.]yaml"; rm -rf /path/to/new/folder
   ```

A full run takes 5 to 25 minutes: every path is timed `N` times (7) before the change, with it and after it is gone, and the slow paths a second time.

## What the verdict means

| Verdict | Exit | Meaning |
|---|---|---|
| `GATE PASS` | 0 | No path got slower beyond the limit, and none gave an error. This version may go live. |
| `GATE FAIL <paths>` | 1 | A path was slower than `FACTOR` (1.25) times the slower of the two runs without the change, plus `SLACK` (100 ms), in two rounds, or gave an error. It does not go live. |
| `GATE NO RESULT` | 2 | No verdict: the gate refused to run, the change or its removal failed, the copy was not as it should be, or not every path was timed. It is not a pass. |

A busy machine can slow one path by chance, so a path fails only when it is slower in a second round too. A `FAIL` on a single path that the change cannot touch is worth one more run.

The paths: the SQL of the ready check (`join`, `blocked`, `probe`), a lookup by `gc.root_bead_id` (`rootlookup`), 200 full rows (`fullrows`), `bd ready`, `bd list`, and one whole `gc hook --claim` by a new session (`claim`). `PATHS="probe claim"` times only those, which is for looking into a result: it ends in `NO RESULT`. So does an `N` that is not a whole number of at least 1. An error is told from the exit code and the error output of a path, never from the rows, which hold ticket text.

## What it refuses

The gate writes to the store it times. It refuses the port of the live server (read from the city when the copy was made; `LIVE_PORT` adds one), any other port than the copy's, and a server whose database has no `timing_gate_copy` table, which only `make-copy.sh` makes.

It also gives `NO RESULT` on a copy whose schema, `gc` or `bd` are not as `make-copy.sh` left them, before `UP` or after `DOWN`: a change that was already there, or one that stayed, would pass as no change. After a run that failed or was cut off during its change the copy is refused (`$GATE_DIR/unclean`); make a new one.

## Tests

`../../test/timinggate` runs `make-copy.sh`, `fill.py` and `gate.sh` against stand-ins for `dolt`, `gc` and `bd`: `python3 test/timinggate/timing_gate_test.py`, about two minutes.
