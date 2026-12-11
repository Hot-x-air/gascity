#!/usr/bin/env bash
#
# Shared definitions for the metadata-lookup-index migration (gc-snsf.248).
# Connection discovery is the wisps-composite-index migration's: this file
# sources that common.sh and then replaces its messages and index checks.

METADATA_INDEX_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../wisps-composite-index/common.sh
. "$METADATA_INDEX_DIR/../wisps-composite-index/common.sh"

die() {
    printf 'metadata-lookup-index migration: %s\n' "$*" >&2
    exit 1
}

info() {
    printf 'metadata-lookup-index migration: %s\n' "$*"
}

# Each entry is "table|index name|metadata key". The index is a functional
# index on exactly the expression bd renders for `--metadata-field key=value`
# and `bd query metadata.key=value`:
#
#   JSON_UNQUOTE(JSON_EXTRACT(metadata, '$."<key>"'))
#
# Dolt (checked on 2.7.2) answers that predicate from a functional index on
# the identical expression, so bd's SQL needs no change. A generated column
# does not help: the planner does not rewrite the expression to the column.
# shellcheck disable=SC2034 # read by migrate.sh and rollback.sh
METADATA_INDEXES=(
    "wisps|idx_wisps_gc_root_bead_id|gc.root_bead_id"
    "wisps|idx_wisps_gc_source_bead_id|gc.source_bead_id"
    "issues|idx_issues_gc_root_bead_id|gc.root_bead_id"
    "issues|idx_issues_gc_source_bead_id|gc.source_bead_id"
)

metadata_index_expression() {
    local key="$1"
    printf "JSON_UNQUOTE(JSON_EXTRACT(metadata, '\$.\"%s\"'))" "$key"
}

ensure_metadata_tables() {
    local output table
    for table in wisps issues; do
        if ! output=$(dolt_sql_csv "USE \`$DOLT_DB\`; SHOW TABLES LIKE '$table';" 2>&1); then
            die "cannot inspect table $table in database $DOLT_DB: $output"
        fi
        if ! printf '%s\n' "$output" | tail -n +2 | tr -d '\r' | grep -Fx "$table" >/dev/null; then
            die "database $DOLT_DB does not contain a $table table"
        fi
    done
}

# metadata_index_present prints 1 when index name exists on table, else 0.
metadata_index_present() {
    local table="$1" name="$2" output
    if ! output=$(dolt_sql_csv "USE \`$DOLT_DB\`; SHOW INDEX FROM \`$table\`;" 2>&1); then
        die "cannot list indexes of $table in database $DOLT_DB: $output"
    fi
    printf '%s\n' "$output" | awk -F, -v idx="$name" 'NR > 1 && $3 == idx { found = 1 } END { print found ? 1 : 0 }'
}

# normalize_index_sql lowercases SQL text, drops whitespace and the CSV
# doubling of double quotes, and drops a "<table>." column qualifier: after
# another index on the table is dropped, Dolt renders the same expression
# as json_extract(<table>.metadata, ...).
normalize_index_sql() {
    local table="$1"
    tr '[:upper:]' '[:lower:]' | tr -d ' \t\r' | sed -e 's/""/"/g' -e "s/\`$table\`\.//g" -e "s/\([(,]\)$table\./\1/g"
}

# verify_metadata_index_definition dies unless SHOW CREATE TABLE shows index
# name over exactly the expected expression.
verify_metadata_index_definition() {
    local table="$1" name="$2" key="$3" output want
    if ! output=$(dolt_sql_csv "USE \`$DOLT_DB\`; SHOW CREATE TABLE \`$table\`;" 2>&1); then
        die "cannot read the definition of $table: $output"
    fi
    # shellcheck disable=SC2016 # the backticks are SQL identifier quotes
    want=$(printf 'KEY `%s` ((%s))' "$name" "$(metadata_index_expression "$key")" | normalize_index_sql "$table")
    if ! printf '%s\n' "$output" | normalize_index_sql "$table" | grep -F -- "$want" >/dev/null; then
        die "index $name on $table does not match ($(metadata_index_expression "$key"))"
    fi
}

# verify_metadata_index_plan dies unless the planner answers bd's predicate
# for key on table from index name.
verify_metadata_index_plan() {
    local table="$1" name="$2" key="$3" output
    if ! output=$(dolt_sql -q "USE \`$DOLT_DB\`; EXPLAIN PLAN SELECT i.id FROM \`$table\` i WHERE $(metadata_index_expression "$key") = 'gc-snsf-248-probe';" 2>&1); then
        die "cannot explain the $key lookup on $table: $output"
    fi
    if ! printf '%s\n' "$output" | grep -F "$name" >/dev/null; then
        die "planner does not use $name for the $key lookup on $table: $output"
    fi
}

# metadata_tables_have_row_changes prints 1 when wisps or issues has row
# changes in the working set that HEAD does not have, else 0.
metadata_tables_have_row_changes() {
    local output
    if ! output=$(dolt_sql_csv "USE \`$DOLT_DB\`; SELECT to_table_name, data_change FROM dolt_diff_summary('HEAD', 'WORKING') WHERE to_table_name IN ('wisps','issues');" 2>&1); then
        die "cannot read dolt_diff_summary for $DOLT_DB: $output"
    fi
    printf '%s\n' "$output" | tail -n +2 | tr -d '\r' | awk -F, '$2 == "true" || $2 == "1" { found = 1 } END { print found ? 1 : 0 }'
}

# commit_metadata_index_change commits the schema of wisps and issues.
# DOLT_ADD of the two tables would also stage uncommitted row changes in them,
# so it refuses when either table has a working-set data diff.
commit_metadata_index_change() {
    local message="$1" output
    if [ "$(metadata_tables_have_row_changes)" = 1 ]; then
        die "wisps or issues has uncommitted row changes; not committing them with the index change (the index change is in the working set; rerun to commit)"
    fi
    if ! output=$(dolt_sql -q "
        USE \`$DOLT_DB\`;
        CALL DOLT_ADD('wisps', 'issues');
        CALL DOLT_COMMIT('-m', '$message', '--author', '$COMMIT_AUTHOR');
    " 2>&1); then
        case "$output" in
            *"nothing to commit"*|*"Nothing to commit"*)
                # A concurrent writer's DOLT_COMMIT('-A') can take the
                # change into its own commit first; the rehearsal saw this
                # under a bd-like writer. HEAD has it either way.
                info "nothing left to commit: the schema change is already in HEAD (a concurrent commit took it)"
                return 0
                ;;
            *)
                die "Dolt commit failed for database $DOLT_DB: $output"
                ;;
        esac
    fi
}
