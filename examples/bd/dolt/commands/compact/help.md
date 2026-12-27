# gc dolt compact

Flatten Dolt commit history on managed databases to reduce storage, then run a
full garbage collection to reclaim the orphaned chunks. Without flags, compact
runs in scheduled mode: it skips any database with fewer new commits than the
threshold (default 2000, `GC_DOLT_COMPACT_THRESHOLD_COMMITS`), flattens the
rest, verifies row preservation, and runs
`CALL DOLT_GC('--full', '--archive-level=0')`.

## Which databases compact touches

Compact works on one Dolt server, the one `GC_DOLT_HOST` and `GC_DOLT_PORT`
name for the city: its managed server, or a loopback server the city uses as
an external endpoint. It finds database names in the city's and each rig's
`.beads/metadata.json` and in that server's data directory.

- **A rig pinned to another Dolt endpoint is skipped.** Its database lives on
  that endpoint, not on this server, and gc does not compact a server it does
  not manage. This covers `gc rig set-endpoint <rig> --external`, a rig that
  runs its own Dolt (`--self`, or `[[rigs]] dolt_host`/`dolt_port`), a rig
  whose `.beads/config.yaml` names a Unix socket (`dolt.socket`), and a rig
  that bd binds to a remote host. Compact logs the rig, its endpoint, and
  `— skip`, and the run does not fail.
- **A same-named database on this server is not that rig's store.** It is
  usually the copy left behind when the rig moved. Compact leaves it alone,
  `--only-db` included, and warns, unless another rig on this server uses the
  same database name; then that rig's database is compacted as usual. Drop or
  archive a stale copy once you no longer need it. Check first when the rig's
  endpoint is a Unix socket, which may be this server's, or another port on
  this server's host, which may be stale: the database here may then still be
  the rig's live store, and compact's warning says so.
- **A rig whose `.beads/config.yaml` cannot be read is skipped too.** Compact
  cannot tell which endpoint the rig uses, so it warns with the file's path
  and treats the rig like a pinned one: its database, and a same-named copy
  on this server, wait until the file can be read. The run goes on.

Compact does not yet recognize every rig that uses another Dolt server. A rig
on a server that bd proxies, started itself, or binds through a Unix socket
without a gc pin, and a rig whose legacy `dolt.host` or bd binding names a
loopback address on another port, still have their databases looked up on
this server. The reverse also happens: a rig that bd binds to this server's
own host name on another port, which may be stale, or that names this
server's own Unix socket is skipped, though its database may still live here.

## History protection

Compact protects history that may be shared through a Dolt remote, and history
from before it first saw the database. The protection is by position, not by
author: every commit after the watermark is squashed, whichever city wrote it.

- **External endpoints are compacted only on a loopback host.** For an
  external endpoint on a non-loopback `GC_DOLT_HOST` (a remote or
  cloud-hosted server), compact exits 0 without connecting: no flatten, no
  GC, no watermark. Its history grows without bound. The city's own managed
  server is compacted however `GC_DOLT_HOST` addresses it. A bd-owned proxied
  store (the default for new cities) is not compacted.
- **A database several cities write to is squashed for all of them** when
  this city's managed server holds it or this city reaches it over loopback.
  Compact never filters by author, so every city's commits after the
  watermark go into the same flatten. To keep the shared database out, list
  the city's other databases in `GC_DOLT_COMPACT_ONLY_DBS` on the
  `mol-dog-compactor` order, or disable the order. See "Shared and non-local
  databases" in `docs/troubleshooting/dolt-bloat-recovery.md` (#7896).

- **Databases with a remote are never flattened** unless every configured
  remote is a git-backed Dolt remote with no `refs/dolt/data` ref and no custom
  data ref (`dolt remote add --ref`), and no deferred GC or push marker exists.
  Such a remote carries no Dolt history to share, so compact flattens locally
  and skips the remote fetch and push. One remote that holds data, or whose
  emptiness cannot be verified, keeps the guard: the database gets a bare
  `CALL DOLT_GC('--archive-level=0')` instead of flatten. `.no-sync`,
  `--skip-fetch`, and `--dry-run` do not bypass this.
  - A pending-GC marker left by an earlier flatten still gets its local
    `DOLT_GC('--full', '--archive-level=0')`. The deferred push is dropped, and
    the log says so.
    The log also records the marker's `compacted_from_head` (the pre-flatten
    HEAD) before the GC runs.
  - A pending-push marker is held untouched. It is not force-pushed. Compact
    reports it on stderr, emits a `dolt.compact.quarantine` event, and mails
    the compactor alert recipient (`GC_DOLT_COMPACT_ALERT_TO`, default
    `mayor`), with the same reminder cadence as quarantine alerts.
  - `GC_DOLT_COMPACT_ALLOW_FEDERATED=1` lifts the guard. Flattened history is
    then **force-pushed** to the remote. Set it only for a compaction window
    you have announced to every clone of that history.
- **The `gc-compact-base` tag marks where compactable history starts.** Compact
  creates this Dolt tag the first time it sees a database, at any commit count.
  `--dry-run` never creates it.
  - The tag goes on the root commit when the commit after root is a
    `compaction: flatten history` commit, meaning compact already manages the
    database. It also goes on root when
    `<data_dir>/<db>/.compact-full-history` exists.
  - Otherwise the tag goes on HEAD. Adopted, imported, or pre-existing history
    is then kept as it is.
  - The tag also goes on HEAD, overriding both rules above, when more than one
    parentless commit is reachable from HEAD (unrelated histories merged).
  - A flatten squashes only the commits after the tag, and the threshold
    counts only those commits.
  - If the tag is not an ancestor of HEAD (for example after a rollback or
    restore to an earlier point), compact refuses the flatten and fails with
    instructions. Delete the tag with `CALL DOLT_TAG('-d', 'gc-compact-base')`
    and the next run sets it again by the same first-sight rule: at HEAD, or
    at root when the commit after root is a flatten commit or
    `.compact-full-history` exists. Create that marker before deleting the tag
    only if no other city, clone, or client outside this city has ever written
    to this database, including before this city started using it.
  - `.compact-full-history` is read only the first time compact sees a
    database. After that the tag decides: commits after it are squashed when
    the threshold is reached, and deleting the file later does not keep them.
    That is intended: new commits since the first run may be flattened at the
    limit without the file. To keep a commit, put the tag on it, or on the one
    before it: `CALL DOLT_TAG('-d', 'gc-compact-base')` then
    `CALL DOLT_TAG('-m', '<message>', 'gc-compact-base', '<commit>')`.

## Flags

- `--gc-only` — Reclaim orphaned chunks via
  `CALL DOLT_GC('--full', '--archive-level=0')` on each
  database **regardless of commit count**, skipping the flatten path entirely.
  This is the sanctioned reclaim path for a database stranded *below* the
  flatten threshold with orphaned `oldgen` archives — for example after a prior
  flatten dropped its commit count below the threshold but its post-flatten full
  GC was deferred or never ran, so scheduled compaction skips it forever and the
  disk space is never reclaimed. Unlike a bare working-set GC, `--full` rewrites
  `oldgen`, so the orphaned history is actually freed. Refuses any database that
  carries an integrity-quarantine marker and prints the marker evidence plus the
  safe clear/retry requirements.

- `--only-db <name>` — Restrict the run to the named database. Repeatable, and
  augments `GC_DOLT_COMPACT_ONLY_DBS`. Use this to reclaim a single stranded
  database without touching the rest of the store.

- `--dry-run` — Print the intended actions without issuing any
  `DOLT_RESET` / `DOLT_COMMIT` / `DOLT_GC`.

- `--force` — Run `CALL DOLT_GC` even on a database with connected sessions, or
  when the live-session probe fails. For deliberate operator use only; every
  forced run logs why it went ahead. See [Live-session gate](#live-session-gate).

- `--skip-fetch` — Bypass `CALL DOLT_FETCH` for every database (sets
  `GC_DOLT_COMPACT_SKIP_FETCH=1`). Against an uncredentialed git+https remote
  the fetch crashes the managed Dolt sql-server and cascades to every remaining
  database, so this opt-out lets compaction proceed from the local source of
  truth; the post-compaction remote push is deferred via a pending-push marker.
  To skip only specific known-uncredentialed databases while others fetch and
  push normally, set `GC_DOLT_COMPACT_SKIP_FETCH_DBS=<db>[,<db>...]` instead.

## Examples

```bash
# Recover a single database that scheduled compaction skips because it fell
# below the commit threshold but still holds orphaned oldgen chunks.
gc dolt compact --gc-only --only-db hq

# Preview what a full reclaim pass would touch, without mutating Dolt.
gc dolt compact --gc-only --dry-run
```

## Archive level

Every GC the compactor issues passes `--archive-level=0`, which writes classic
table files. Dolt 2.3.3 through 2.5.1 default to a SimpleArchive that
duplicates its zstd dictionaries once an archive holds more than 256 of them,
and each duplicate pins about 137 KB of C memory for the whole GC, so a large
store runs out of memory mid-reclaim. To check a store, run
`dolt admin storage` in its directory: it prints a "Dictionary Count" per
archive, and a count past 256 is the bad state.

## The full GC and the listener read timeout

`CALL DOLT_GC('--full', '--archive-level=0')` runs as one statement over the
sql-server, and the
listener's `read_timeout_millis` caps any statement that produces no rows for
that long. The GC produces none until it finishes, so a reclaim that needs
longer than the ceiling fails with `context canceled`, `connection was closed`,
or `row read wait bigger than connection timeout` however healthy the store is.
The compactor names the setting and the live value when the GC ran as long as
the ceiling, and says the timeout did not end it when the GC was canceled
sooner. Only the full GC gets that line; a failed bare
`CALL DOLT_GC('--archive-level=0')` prints the server error without it.

A GC that fails after a flatten leaves a pending-GC marker that retries
`DOLT_GC('--full', '--archive-level=0')` on every later run; `--gc-only` leaves
no marker. When the
compactor blamed the ceiling, every retry hits the same ceiling until it moves;
when it said the timeout did not end the GC, raising `read_timeout_millis` is
not the remedy.

To raise the managed server's ceiling, set it in `city.toml` under `[dolt]
read_timeout_millis` and run `gc dolt restart` before retrying. Keep it under
half of `write_timeout_millis` (default `300000`): past `150000`, raise both, or
raise it only for the reclaim and put it back afterward. The compactor also caps
each call at `GC_DOLT_COMPACT_CALL_TIMEOUT_SECS` (default `1800`); a GC that
outruns that fails with `rc=124` and no server error. A reclaim that needs
longer belongs offline: follow the Recovery Procedure in
`docs/troubleshooting/dolt-bloat-recovery.md` with
`dolt gc --full --archive-level=0` as step 3.

## Live-session gate

`DOLT_GC` also collects `dolt_ignore`d tables (mail, wisps) that no retention
policy protects, so a GC that runs while a session is writing can lose that
data. Before every `CALL DOLT_GC`, the full GC after a flatten, `--gc-only`,
pending-GC retries, and bare GC, compact asks the server how many sessions
connected to the database are actively executing a write or other non-read
statement
(`SELECT COUNT(*) FROM information_schema.processlist WHERE db = '<db>' AND command <> 'Sleep' AND NOT (LOWER(COALESCE(info, '')) REGEXP '^[[:space:]]*(select|show|describe|desc|explain)([[:space:]]|$)')`;
the probe's own connection is not counted) and acts on the answer:

- No active writers: the GC runs. Idle connections and read-only
  SELECT/SHOW/DESCRIBE/EXPLAIN queries are tolerated, so a server with the
  controller's persistent sessions can still compact.
- One or more active writers: compact retries the probe
  `GC_DOLT_COMPACT_QUIESCE_ATTEMPTS` times (default `5`), waiting
  `GC_DOLT_COMPACT_QUIESCE_DELAY_SECS` seconds (default `1`) between tries for
  a short quiet window. If writers stay active, the GC is skipped and the log
  says so. A bare GC skip is routine and exits 0. A skipped full GC counts as
  a failed database (exit non-zero), and after a flatten it leaves the
  pending-GC marker, so the next run retries. The pending-GC marker it leaves
  keeps its usual reason (`flatten succeeded but full GC failed`); the
  compactor log line naming the live sessions says the GC was skipped, not
  failed.
- The probe fails, times out, or returns a non-number: the GC is skipped,
  because a database that cannot be confirmed quiet is treated as busy.

`--force` overrides both skips. Empty `GC_DOLT_COMPACT_QUIESCE_*` values mean
their defaults; an invalid value exits 2 before compact takes its lock.

The check is a point in time, not a lock: a session can start writing between
the probe and the GC that follows. Nothing closes that window. The retry poll
lowers the odds; it does not eliminate the gap.

A session inside an open transaction shows `Sleep` between statements, so it
counts as idle. That is safe under Dolt's default session-aware GC, which this
gate depends on; do not run the server in the `kill_connections` GC mode. One
quiet sample is enough to proceed: the check does not wait for a quiet period.

## Restore on failure

Compact takes no backup and does not ask for one. Before it moves HEAD it puts
the branch `__gc_compact_preflight_<database>` on the old HEAD; if that fails,
the database is not flattened. Until the run proves that HEAD still has the
old state, that branch may be the only copy of the history a flatten squashes,
so nothing moves or drops it.

- A flatten commit that fails or is interrupted moves HEAD back to where it was
  with `DOLT_RESET('--soft', ...)`, which leaves the working set alone. A commit
  that landed between the check and that reset goes back onto the branch too,
  from the reflog, so a restore never drops a commit; when it cannot be put
  back, the run fails and names it.
- A flatten that does not pass verification leaves HEAD where it is, so nothing
  a writer committed on top of the flatten commit falls off the branch. It
  quarantines the database for review and keeps the branch.
- At the start of every run, while the branch exists, compact compares it with
  HEAD before anything else can clear a marker or flatten: HEAD must contain the
  branch's commit, or have the same database value (`DOLT_HASHOF_DB`, data and
  schema) as that commit or as the later commit the flatten squashed. Anything
  else quarantines the database as `preflight branch not proven equal to HEAD`
  and keeps the branch. To accept HEAD, compare the two with
  `DOLT_DIFF_STAT('<branch>', HEAD)` and `DOLT_DIFF`, then delete the branch and
  the marker.
- A flatten that passes its check drops the branch just before its full GC. So
  does a deferral that follows a passed per-table check (absorbed working-set
  state, or a commit that landed after the check). A deferral that only infers a
  writer race keeps the branch for the next run's comparison.

### Ignored tables that started committed

A table that `dolt_ignore` covers but HEAD still holds (`wisps` after a forced
`DOLT_ADD`) gets no history check: what counts is the table the database serves.
Which tables are covered is decided by Dolt's own rules: `%`, `*` and `?`,
entries that say not ignored, the more specific entry first. A committed table
with conflicting entries, or an entry with a character this script cannot judge,
stops that database before the flatten.

Before the flatten compact saves each covered table's hash, schema and, per row,
its primary key and a SHA-256 of its columns (owner-readable only, deleted once
proven). Right after the flatten, and again before anything drops the branch or
runs the full GC, each such table must still be served, with the same schema and
every saved row. Clients write these tables at any time, so added rows and rows
changed to something new are not a loss. A changed row that is back to its
committed value (at HEAD before the flatten, or at the commit the flatten reset
to) is one.

**How it knows no row vanished without a client's delete:** it only accepts a
comparison in which no row vanished at all. Dolt records no author for an
uncommitted delete, so a client's delete that lands between the saved keys and
the comparison after the flatten (the soft reset and one commit) cannot be told
from a lost row. It is treated as unproven: the log names the table and the
first missing primary keys (hex), the branch stays, only compaction of that
database stops, and every later run compares again. Deletes after the first
successful comparison do not matter. To accept a named delete yourself, check
those keys with the client that owns the table, then delete the branch and
`compact-ignored-proof/<database>` under the dolt pack's runtime state. A row
reported as back to an older committed value is read and accepted the same way.

## Live-database gate

A flatten or GC can leave the server answering SQL while the database it
rewrote is gone from disk. Compact checks every database it rewrites. Before
the first rewrite it records whether `<data_dir>/<db>/.dolt` exists. After the
flatten and after each GC, whether that rewrite succeeded or failed, it checks
the entry again and asks the server
`SELECT CONCAT(DATABASE(), ':', HASHOF('HEAD'))` on that database. The answer
must name the database (in any case) and a resolvable HEAD; the HEAD may
differ from the one before the rewrite. The probe is tried up to
`GC_DOLT_COMPACT_LIVE_PROBE_ATTEMPTS` times (default `3`), waiting
`GC_DOLT_COMPACT_LIVE_PROBE_DELAY_SECS` seconds (default `2`) between tries,
and each try gets at most 30 seconds. An empty setting means its default. Any
other value must be a whole number of at most nine digits, read as decimal
(`08` is 8), and the attempts must be at least 1; otherwise compact exits 2
before it takes its lock or queries Dolt. A server that answers within those
tries is live, and the rewrite's own result decides whether the database
succeeded.
When the entry existed before and is gone after, or every try fails, compact:

- writes a quarantine marker with reason
  `live database unavailable after compaction`, the steps that ran, the step
  that failed, the probe's failure, the data-dir entry before and after, and
  the pre-compaction HEAD;
- emits the `dolt.compact.quarantine` event and mails the compactor alert
  recipient, as for any quarantine;
- writes no pending-GC marker for that database; and
- stops the run with exit 1. It touches no other database, and its last line
  names the step that failed and the selected databases it never reached
  (`none` when that database was the last one).

The gate covers every rewrite: the flatten and its full GC, `--gc-only`, bare
GC, and pending-GC retries, on databases with a remote too, and it runs before
a pending marker is cleared or a push starts. A pass whose first rewrite is a
GC first probes the database for its HEAD. If that probe fails, the GC does not
start and the database fails without a quarantine.

Any other failure on a database that is still live is counted as before, and
the run goes on to the next database.

Compact never clears this marker on its own. Restore the database first; see
"Compact Quarantine Reasons" in
`docs/troubleshooting/dolt-bloat-recovery.md`.

See `docs/troubleshooting/dolt-bloat-recovery.md` for the full bloat-recovery
runbook, including quarantine marker evidence, the safe marker-clear procedure,
and when to stop writers and take a safety backup first.
