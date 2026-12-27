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

# VERSIONED_TABLE is the one table whose index change reaches Dolt history.
# bd lists wisps in dolt_ignore, so wisps is never versioned: DOLT_ADD skips
# it, HEAD has no wisps table, and its two indexes live only in the working
# set. migrate.sh therefore re-creates any missing wisps index on every run.
VERSIONED_TABLE=issues

# REFUSAL_TABLE is the table name the commit session stages instead of issues
# when issues has row changes. No such table exists, so DOLT_ADD fails and
# nothing is staged; the caller recognises the refusal by this name.
REFUSAL_TABLE=gc-metadata-index-refused-issues-has-row-changes

# STAGED_REFUSAL_TABLE is staged instead of issues when another session has
# staged some other table: DOLT_COMMIT takes everything staged, so the commit
# would carry that session's change under this migration's message.
STAGED_REFUSAL_TABLE=gc-metadata-index-refused-other-table-staged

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

# metadata_index_present prints 1 when index name exists on table in the
# working set, else 0. It dies when it cannot read the indexes, so call it as
# present=$(metadata_index_present ...) || exit 1: a die inside a bare
# "$(...)" comparison only ends the subshell and compares as a missing index.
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
# name over exactly the expected expression. An optional fourth argument names
# a revision (HEAD) to read the table as of instead of the working set.
verify_metadata_index_definition() {
    local table="$1" name="$2" key="$3" output want
    local rev="${4:-}" as_of=""
    [ -z "$rev" ] || as_of=" AS OF '$rev'"
    if ! output=$(dolt_sql_csv "USE \`$DOLT_DB\`; SHOW CREATE TABLE \`$table\`$as_of;" 2>&1); then
        die "cannot read the definition of $table${rev:+ at $rev}: $output"
    fi
    # shellcheck disable=SC2016 # the backticks are SQL identifier quotes
    want=$(printf 'KEY `%s` ((%s))' "$name" "$(metadata_index_expression "$key")" | normalize_index_sql "$table")
    if ! printf '%s\n' "$output" | normalize_index_sql "$table" | grep -F -- "$want" >/dev/null; then
        die "index $name on $table${rev:+ at $rev} is missing or does not match ($(metadata_index_expression "$key"))"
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

# versioned_table_has_row_changes prints 1 when issues has row changes in the
# working set that HEAD does not have, else 0. wisps is dolt_ignore'd, so it
# has no diff and is never staged. It dies when it cannot read
# dolt_diff_summary: call it as has=$(versioned_table_has_row_changes) ||
# exit 1, so a failed read stops the run instead of reading as "no changes".
versioned_table_has_row_changes() {
    local output
    if ! output=$(dolt_sql_csv "USE \`$DOLT_DB\`; SELECT to_table_name, data_change FROM dolt_diff_summary('HEAD', 'WORKING') WHERE to_table_name = '$VERSIONED_TABLE';" 2>&1); then
        die "cannot read dolt_diff_summary for $DOLT_DB: $output"
    fi
    printf '%s\n' "$output" | tail -n +2 | tr -d '\r' | awk -F, '$2 == "true" || $2 == "1" { found = 1 } END { print found ? 1 : 0 }'
}

# lookup_indexes_in_place prints 1 when every lookup index is in the working
# set and every issues one is in HEAD too, so there is nothing to do, else 0.
lookup_indexes_in_place() {
    local entry table name present in_head
    for entry in "${METADATA_INDEXES[@]}"; do
        IFS='|' read -r table name _ <<<"$entry"
        present=$(metadata_index_present "$table" "$name") || exit 1
        if [ "$present" != 1 ]; then
            printf '0\n'
            return 0
        fi
    done
    in_head=$(head_index_count) || exit 1
    if [ "$in_head" = "$(versioned_index_count)" ]; then printf '1\n'; else printf '0\n'; fi
}

# head_index_count prints how many of the issues lookup indexes HEAD's
# definition of issues has, by name. SHOW INDEX takes no AS OF on Dolt 2.7.2;
# SHOW CREATE TABLE does. It dies when it cannot read HEAD: call it as
# n=$(head_index_count) || exit 1.
head_index_count() {
    local output entry table name count=0
    if ! output=$(dolt_sql_csv "USE \`$DOLT_DB\`; SHOW CREATE TABLE \`$VERSIONED_TABLE\` AS OF 'HEAD';" 2>&1); then
        die "cannot read the definition of $VERSIONED_TABLE at HEAD: $output"
    fi
    output=$(printf '%s\n' "$output" | normalize_index_sql "$VERSIONED_TABLE")
    for entry in "${METADATA_INDEXES[@]}"; do
        IFS='|' read -r table name _ <<<"$entry"
        [ "$table" = "$VERSIONED_TABLE" ] || continue
        # shellcheck disable=SC2016 # the backticks are SQL identifier quotes
        if printf '%s\n' "$output" | grep -F -- "$(printf 'key`%s`(' "$name")" >/dev/null; then
            count=$((count + 1))
        fi
    done
    printf '%s\n' "$count"
}

# versioned_index_count prints how many lookup indexes METADATA_INDEXES lists
# on issues.
versioned_index_count() {
    local entry table count=0
    for entry in "${METADATA_INDEXES[@]}"; do
        IFS='|' read -r table _ <<<"$entry"
        [ "$table" = "$VERSIONED_TABLE" ] && count=$((count + 1))
    done
    printf '%s\n' "$count"
}

# commit_metadata_index_change commits the schema of issues, the one versioned
# table the migration changes.
#
# DOLT_ADD stages a whole table, uncommitted rows included, so the check for
# row changes, DOLT_ADD and DOLT_COMMIT run in one session and one SQL
# transaction: the check reads the same snapshot DOLT_ADD stages from, and a
# row another session writes meanwhile is not in it. The check picks the table
# to stage. With row changes it picks REFUSAL_TABLE, which does not exist, so
# DOLT_ADD fails and nothing is staged; if the check itself fails, the session
# stops before DOLT_ADD. Either way the commit fails closed. A table another
# session has staged is refused the same way, through STAGED_REFUSAL_TABLE.
#
# Whether a commit is needed is the caller's decision, from HEAD (see
# head_index_count), not from whether this run changed the working set: a run
# whose commit was refused leaves the change in the working set, and the rerun
# must still commit it.
commit_metadata_index_change() {
    local message="$1" output
    if ! output=$(dolt_sql -q "
        USE \`$DOLT_DB\`;
        START TRANSACTION;
        SET @gc_metadata_index_stage = (
            SELECT IF(COUNT(*) <> 0, '$REFUSAL_TABLE', IF(
                (SELECT COUNT(*) FROM dolt_status WHERE staged AND table_name <> '$VERSIONED_TABLE') <> 0,
                '$STAGED_REFUSAL_TABLE', '$VERSIONED_TABLE'))
            FROM dolt_diff_summary('HEAD', 'WORKING')
            WHERE to_table_name = '$VERSIONED_TABLE' AND data_change);
        CALL DOLT_ADD(@gc_metadata_index_stage);
        CALL DOLT_COMMIT('-m', '$message', '--author', '$COMMIT_AUTHOR');
        COMMIT;
    " 2>&1); then
        case "$output" in
            # Match DOLT_ADD's own error, not the echoed SET query, which
            # also names REFUSAL_TABLE when the check itself fails.
            *"$REFUSAL_TABLE do not exist"*|*"not found: $REFUSAL_TABLE"*)
                die "$VERSIONED_TABLE has uncommitted row changes; not committing them with the index change (the index change stays in the working set; rerun once those rows are committed)"
                ;;
            *"$STAGED_REFUSAL_TABLE do not exist"*|*"not found: $STAGED_REFUSAL_TABLE"*)
                die "another session has staged a table other than $VERSIONED_TABLE; not committing it with the index change (the index change stays in the working set; rerun once that table is committed)"
                ;;
            *"nothing to commit"*|*"Nothing to commit"*)
                # A concurrent writer's DOLT_COMMIT('-A') can take the
                # change into its own commit first; the rehearsal saw this
                # under a bd-like writer. The caller checks HEAD next.
                info "nothing left to commit (a concurrent commit may have taken the change); checking HEAD"
                return 0
                ;;
            *)
                die "Dolt commit failed for database $DOLT_DB: $output"
                ;;
        esac
    fi
}
