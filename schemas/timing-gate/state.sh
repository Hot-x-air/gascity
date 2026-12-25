#!/usr/bin/env bash
#
# Prints what a change must leave as it found it: the schema of the copy (tables, views, triggers) and the gc and bd
# that gate.sh runs. make-copy.sh writes it down and gate.sh compares. usage: state.sh GATE_DIR PORT DATABASE
set -euo pipefail
dir=$1 port=$2 db=$3
q() { env -i HOME="$dir/home" "$dir/bin/dolt" --host 127.0.0.1 --port "$port" --user root --password "" --no-tls --use-db "$db" sql -r csv -q "$1" </dev/null; }
names=$(q "SHOW FULL TABLES" | tail -n +2 | cut -d, -f1 | sort)
[ -n "$names" ]
# shellcheck disable=SC2016 # the backticks quote the table names
creates=$(for name in $names; do printf 'SHOW CREATE TABLE `%s`;' "$name"; done)
# The next id of a table moves with its rows, which the claims add.
q "$creates" | sed -E 's/ AUTO_INCREMENT=[0-9]+//'
q "SHOW TRIGGERS"
for tool in gc bd; do
    path=$(readlink -f "$dir/bin/$tool")
    printf '%s %s %s\n' "$tool" "$path" "$(sha256sum <"$path")"
done
