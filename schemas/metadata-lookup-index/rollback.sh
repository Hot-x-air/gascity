#!/usr/bin/env bash
#
# Drops the gc.root_bead_id and gc.source_bead_id lookup indexes that
# migrate.sh adds (gc-snsf.248) and commits the rollback to Dolt history.
# Online like migrate.sh: DROP INDEX needs no Dolt restart. Reads go back to
# the unindexed JSON scan; no row is touched. Uses the same connection
# discovery as migrate.sh.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$SCRIPT_DIR/common.sh"

resolve_connection
ensure_connection
ensure_database_and_table
ensure_metadata_tables

info "using Dolt database $DOLT_DB on $DOLT_HOST:$DOLT_PORT as $DOLT_USER"

if [ "$(metadata_tables_have_row_changes)" = 1 ]; then
    die "wisps or issues has uncommitted row changes; refusing to start (nothing changed)"
fi

changed=false
for entry in "${METADATA_INDEXES[@]}"; do
    IFS='|' read -r table name key <<<"$entry"
    if [ "$(metadata_index_present "$table" "$name")" = 0 ]; then
        info "index $name on $table is absent"
        continue
    fi
    verify_metadata_index_definition "$table" "$name" "$key"
    dolt_sql -q "
        USE \`$DOLT_DB\`;
        DROP INDEX \`$name\` ON \`$table\`;
    " >/dev/null
    info "dropped $name on $table"
    changed=true
done

if [ "$changed" = false ]; then
    info "no rollback changes needed"
    exit 0
fi

commit_metadata_index_change "schema: drop gc.root_bead_id and gc.source_bead_id lookup indexes (gc-snsf.248 rollback)"
info "dropped and committed the metadata lookup index rollback"
