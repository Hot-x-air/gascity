#!/usr/bin/env bash
#
# Adds functional indexes for the gc.root_bead_id and gc.source_bead_id
# metadata lookups to the Dolt-backed beads wisps and issues tables
# (gc-snsf.248). Without them every `--metadata-field gc.root_bead_id=X` read
# JSON-parses every row of both tables (about 2 s each on a 33,000-row wisps
# table); with them the planner seeks the index.
#
# WARNING: these four indexes FAILED the timing gate (../timing-gate) and were
# taken out of the live store on 25 Dec 2026: the lookup got faster and every
# claim got slower. Do not add them again on hq or cty unless the gate passes.
# This script refuses to run unless GC_TIMING_GATE_PASSED=1 says that it did
# (README.md in this folder).
#
# Runs online against the live sql-server: CREATE INDEX is ordinary DDL, so no
# Dolt restart or config change is needed. Idempotent: an index already in
# place is checked, not recreated, and every index is checked against the
# planner afterwards.
#
# What reaches Dolt history: only the two issues indexes. bd lists wisps in
# dolt_ignore, so wisps is never versioned and its two indexes live only in
# the working set, like its rows: a reset or a sync that rebuilds the working
# set drops them. Each run re-creates any missing wisps index, so rerun this
# script after such an event. The issues commit is decided from HEAD, not
# from what this run changed: a rerun after a refused or failed commit still
# commits, and the run ends by checking HEAD has both issues indexes.
#
# Connection discovery is the wisps-composite-index migration's (see its
# migrate.sh): GC_DOLT_DATABASE, GC_DOLT_HOST, GC_DOLT_PORT, GC_DOLT_USER and
# GC_DOLT_PASSWORD, with the BEADS_* and file fallbacks documented there.
#
# Rollback: ./rollback.sh against the same connection settings.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$SCRIPT_DIR/common.sh"

if [ "${GC_TIMING_GATE_PASSED:-}" != 1 ]; then
    die "these indexes failed the timing gate on 25 Dec 2026 (ready check 454 ms without, 5954 ms with them); nothing changed. Run ../timing-gate/gate.sh for this version, then set GC_TIMING_GATE_PASSED=1"
fi

resolve_connection
ensure_connection
ensure_database_and_table
ensure_metadata_tables

info "using Dolt database $DOLT_DB on $DOLT_HOST:$DOLT_PORT as $DOLT_USER"

in_place=$(lookup_indexes_in_place) || exit 1
if [ "$in_place" = 1 ]; then
    for entry in "${METADATA_INDEXES[@]}"; do
        IFS='|' read -r table name key <<<"$entry"
        verify_metadata_index_definition "$table" "$name" "$key"
        verify_metadata_index_plan "$table" "$name" "$key"
        if [ "$table" = "$VERSIONED_TABLE" ]; then
            verify_metadata_index_definition "$table" "$name" "$key" HEAD
        fi
    done
    info "every lookup index is in place already; nothing to commit, nothing changed"
    exit 0
fi

has_rows=$(versioned_table_has_row_changes) || exit 1
if [ "$has_rows" = 1 ]; then
    die "$VERSIONED_TABLE has uncommitted row changes; refusing to start (nothing changed)"
fi

for entry in "${METADATA_INDEXES[@]}"; do
    IFS='|' read -r table name key <<<"$entry"
    present=$(metadata_index_present "$table" "$name") || exit 1
    if [ "$present" = 1 ]; then
        verify_metadata_index_definition "$table" "$name" "$key"
        info "index $name already exists on $table"
        continue
    fi
    started=$(date +%s)
    dolt_sql -q "
        USE \`$DOLT_DB\`;
        CREATE INDEX \`$name\` ON \`$table\` (($(metadata_index_expression "$key")));
    " >/dev/null
    info "created $name on $table in $(( $(date +%s) - started ))s"
    verify_metadata_index_definition "$table" "$name" "$key"
done

for entry in "${METADATA_INDEXES[@]}"; do
    IFS='|' read -r table name key <<<"$entry"
    verify_metadata_index_plan "$table" "$name" "$key"
done
info "planner uses every metadata lookup index"

in_head=$(head_index_count) || exit 1
if [ "$in_head" = "$(versioned_index_count)" ]; then
    info "HEAD already has the $VERSIONED_TABLE lookup indexes; nothing to commit"
else
    commit_metadata_index_change "schema: add gc.root_bead_id and gc.source_bead_id lookup indexes on $VERSIONED_TABLE (gc-snsf.248)"
fi

for entry in "${METADATA_INDEXES[@]}"; do
    IFS='|' read -r table name key <<<"$entry"
    [ "$table" = "$VERSIONED_TABLE" ] || continue
    verify_metadata_index_definition "$table" "$name" "$key" HEAD
done
info "HEAD has the $VERSIONED_TABLE lookup indexes; the wisps lookup indexes are in the working set only (wisps is dolt_ignore'd)"
