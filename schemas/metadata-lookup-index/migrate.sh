#!/usr/bin/env bash
#
# Adds functional indexes for the gc.root_bead_id and gc.source_bead_id
# metadata lookups to the Dolt-backed beads wisps and issues tables
# (gc-snsf.248). Without them every `--metadata-field gc.root_bead_id=X` read
# JSON-parses every row of both tables (about 2 s each on a 33,000-row wisps
# table); with them the planner seeks the index.
#
# Runs online against the live sql-server: CREATE INDEX is ordinary DDL, so no
# Dolt restart or config change is needed. Idempotent: an index already in
# place is checked, not recreated. Every index is checked against the planner
# afterwards, and the change is committed to Dolt history so it survives
# reset and sync.
#
# Connection discovery is the wisps-composite-index migration's (see its
# migrate.sh): GC_DOLT_DATABASE, GC_DOLT_HOST, GC_DOLT_PORT, GC_DOLT_USER and
# GC_DOLT_PASSWORD, with the BEADS_* and file fallbacks documented there.
#
# Rollback: ./rollback.sh against the same connection settings.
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
    if [ "$(metadata_index_present "$table" "$name")" = 1 ]; then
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
    changed=true
done

for entry in "${METADATA_INDEXES[@]}"; do
    IFS='|' read -r table name key <<<"$entry"
    verify_metadata_index_plan "$table" "$name" "$key"
done
info "planner uses every metadata lookup index"

if [ "$changed" = false ]; then
    info "all metadata lookup indexes already exist; no changes needed"
    exit 0
fi

commit_metadata_index_change "schema: add gc.root_bead_id and gc.source_bead_id lookup indexes (gc-snsf.248)"
info "created and committed the metadata lookup indexes"
