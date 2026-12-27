#!/usr/bin/env bash
#
# Drops the gc.root_bead_id and gc.source_bead_id lookup indexes that
# migrate.sh adds (gc-snsf.248) and commits the issues rollback to Dolt
# history. Online like migrate.sh: DROP INDEX needs no Dolt restart. Reads go
# back to the unindexed JSON scan; no row is touched. Uses the same connection
# discovery as migrate.sh.
#
# The two wisps indexes are dropped from the working set only: wisps is
# dolt_ignore'd, so they were never in history. The issues commit is decided
# from HEAD, as in migrate.sh: a rerun after a refused or failed commit still
# commits, and the run ends by checking HEAD has neither issues index.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$SCRIPT_DIR/common.sh"

resolve_connection
ensure_connection
ensure_database_and_table
ensure_metadata_tables

info "using Dolt database $DOLT_DB on $DOLT_HOST:$DOLT_PORT as $DOLT_USER"

has_rows=$(versioned_table_has_row_changes) || exit 1
if [ "$has_rows" = 1 ]; then
    die "$VERSIONED_TABLE has uncommitted row changes; refusing to start (nothing changed)"
fi

for entry in "${METADATA_INDEXES[@]}"; do
    IFS='|' read -r table name key <<<"$entry"
    present=$(metadata_index_present "$table" "$name") || exit 1
    if [ "$present" = 0 ]; then
        info "index $name on $table is absent"
        continue
    fi
    verify_metadata_index_definition "$table" "$name" "$key"
    dolt_sql -q "
        USE \`$DOLT_DB\`;
        DROP INDEX \`$name\` ON \`$table\`;
    " >/dev/null
    info "dropped $name on $table"
done

in_head=$(head_index_count) || exit 1
if [ "$in_head" = 0 ]; then
    info "HEAD has none of the $VERSIONED_TABLE lookup indexes; nothing to commit"
else
    commit_metadata_index_change "schema: drop gc.root_bead_id and gc.source_bead_id lookup indexes on $VERSIONED_TABLE (gc-snsf.248 rollback)"
fi

in_head=$(head_index_count) || exit 1
if [ "$in_head" != 0 ]; then
    die "HEAD still has $in_head $VERSIONED_TABLE lookup index(es) after the rollback commit"
fi
info "HEAD has none of the $VERSIONED_TABLE lookup indexes; the wisps lookup indexes are gone from the working set"
