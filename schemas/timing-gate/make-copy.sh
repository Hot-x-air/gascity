#!/usr/bin/env bash
#
# Makes the throwaway copy that gate.sh times a change on: its own dolt server on its own port, the tables of the live
# store (read only, no secrets, big event tables empty), and a small city whose claims read and write that copy only.
#
#   LIVE_CITY=/path/to/city GATE_DIR=/path/to/new/folder GATE_PORT=30877 ./make-copy.sh
#
# GATE_DB (hq), GC, BD and DOLT (from PATH) can be set too. A copy that fails stops its server. Stop the server of a
# ready one with pkill -f "sql-server --config $GATE_DIR/server[.]yaml" and delete the folder.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
die() {
    printf 'timing gate copy: %s\n' "$*" >&2
    exit 1
}
: "${LIVE_CITY:?the directory of the live city}" "${GATE_DIR:?a new scratch folder for the copy}" "${GATE_PORT:?a free port for the copy}"
GATE_DB=${GATE_DB:-hq}
GC=${GC:-$(command -v gc)} || die "no gc"
BD=${BD:-$(command -v bd)} || die "no bd"
DOLT=${DOLT:-$(command -v dolt)} || die "no dolt"

# Every port the live city names, and the one of them that answers is read from.
live_ports=$({
    cat "$LIVE_CITY/.beads/dolt-server.port" 2>/dev/null || true
    jq -r '.dolt_server_port // empty' "$LIVE_CITY/.beads/metadata.json" 2>/dev/null || true
    awk '/^listener:/{l=1;next} /^[^ #]/{l=0} l && $1=="port:"{print $2}' "$LIVE_CITY/.gc/runtime/packs/dolt/dolt-config.yaml" 2>/dev/null || true
    echo "${LIVE_PORT:-}"
} | grep -Eo '^[0-9]+' | sort -u | tr '\n' ' ') || true # no port found: the message below
[ -n "$live_ports" ] || die "cannot tell the port of the live server from $LIVE_CITY; set LIVE_PORT"
[[ " $live_ports" != *" $GATE_PORT "* ]] || die "port $GATE_PORT is the live server's"
listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
! listening "$GATE_PORT" || die "port $GATE_PORT is in use"
live=${LIVE_PORT:-}
for port in $live_ports; do
    [ -n "$live" ] || { listening "$port" && live=$port; }
done
[ -n "$live" ] || die "no live server answers on: $live_ports"

mkdir -p "$GATE_DIR"
GATE_DIR="$(cd "$GATE_DIR" && pwd)"
[ -z "$(ls -A "$GATE_DIR")" ] || die "$GATE_DIR is not empty"
city="$GATE_DIR/claimcity"
mkdir -p "$GATE_DIR/data" "$GATE_DIR/bin" "$GATE_DIR/home/.dolt" "$GATE_DIR/run" "$city/.beads" "$city/agents/pi"
chmod 700 "$city/.beads"
printf '{"user.name":"timing-gate","user.email":"timing-gate@localhost","metrics.disabled":"true"}\n' >"$GATE_DIR/home/.dolt/config_global.json"
printf 'log_level: warning\nlistener: {host: 127.0.0.1, port: %s, max_connections: 64}\ndata_dir: "%s"\n' "$GATE_PORT" "$GATE_DIR/data" >"$GATE_DIR/server.yaml"
# As the live server is configured (cmd/gc/cmd_dolt_config.go): with statistics the planner of the copy could choose
# other plans than live does.
printf 'system_variables:\n  dolt_stats_enabled: "OFF"\n  dolt_stats_gc_enabled: "OFF"\n  dolt_stats_memory_only: "ON"\n  dolt_stats_paused: "ON"\n' >>"$GATE_DIR/server.yaml"

# The claim city, and stand-ins so that nothing in it can start an agent or touch a unit of this machine.
cp "$HERE/claimcity/city.toml" "$HERE/claimcity/pack.toml" "$city/"
cp "$HERE/claimcity/agent.toml" "$city/agents/pi/agent.toml"
echo 'Timing gate stand-in. Starts no agent.' >"$city/agents/pi/prompt.template.md"
# shellcheck disable=SC2016 # the stand-in reads its own argument
printf '#!/bin/sh\ncase "$1" in --version|-v) echo 0.0.0 ;; *) exit 1 ;; esac\n' >"$GATE_DIR/bin/pi"
for unit_tool in systemctl systemd-run; do
    printf '#!/bin/sh\necho "timing gate: %s is blocked" >&2\nexit 1\n' "$unit_tool" >"$GATE_DIR/bin/$unit_tool"
done
chmod +x "$GATE_DIR"/bin/*
# Copies, not links: a build installed on the machine during a run does not change the builds the gate times.
cp -p "$(readlink -f "$GC")" "$GATE_DIR/bin/gc"
cp -p "$(readlink -f "$BD")" "$GATE_DIR/bin/bd"
ln -s "$(readlink -f "$DOLT")" "$GATE_DIR/bin/dolt"

jq -n --arg db "$GATE_DB" --argjson port "$GATE_PORT" --arg project "$(jq -r '.project_id' "$LIVE_CITY/.beads/metadata.json")" \
    '{database:"dolt",backend:"dolt",dolt_mode:"server",dolt_server_host:"127.0.0.1",dolt_server_port:$port,dolt_database:$db,project_id:$project}' >"$city/.beads/metadata.json"
prefix=$(awk '$1=="issue_prefix:"{print $2}' "$LIVE_CITY/.beads/config.yaml")
{
    printf 'issue_prefix: %s\nissue-prefix: %s\ndolt.auto-start: false\nexport.auto: false\nbackup.enabled: false\n' "${prefix:-gc}" "${prefix:-gc}"
    printf 'gc.endpoint_origin: city_canonical\ngc.endpoint_status: verified\ndolt.host: 127.0.0.1\ndolt.port: %s\ndolt.user: root\ndolt.mode: server\n' "$GATE_PORT"
    grep '^types.custom:' "$LIVE_CITY/.beads/config.yaml" || true
} >"$city/.beads/config.yaml"

# A clean environment from here on: nothing of the caller's city reaches the copy.
own=(env -i HOME="$GATE_DIR/home" GC_HOME="$GATE_DIR/home/.gc" XDG_RUNTIME_DIR="$GATE_DIR/run" TMUX_TMPDIR="$GATE_DIR/run"
    PATH="$GATE_DIR/bin:/usr/local/bin:/usr/bin:/bin" GC_DISABLE_USAGE_METRICS=1)
# A copy that does not get ready leaves no server behind.
server='' ready=''
trap '[ -n "$ready" ] || [ -z "$server" ] || kill "$server" 2>/dev/null || true' EXIT
trap 'exit 130' INT TERM HUP
(cd "$GATE_DIR" && exec "${own[@]}" setsid nohup dolt sql-server --config "$GATE_DIR/server.yaml") >"$GATE_DIR/server.log" 2>&1 </dev/null &
server=$!
for _ in $(seq 60); do
    listening "$GATE_PORT" && break
    sleep 0.5
done
listening "$GATE_PORT" || die "the copy's server did not start, see $GATE_DIR/server.log"
copy_sql() { "${own[@]}" dolt --host 127.0.0.1 --port "$GATE_PORT" --user root --password "" --no-tls sql -q "$1" >/dev/null; }
copy_sql "CREATE DATABASE \`$GATE_DB\`"
"${own[@]}" DOLT="$GATE_DIR/bin/dolt" python3 "$HERE/fill.py" "$live" "$GATE_PORT" "$GATE_DB"

(cd "$city" && "${own[@]}" GC_CITY="$city" gc import install)
# Work for the timed claims, behind everything the copy already holds for them.
for n in 1 2 3; do
    (cd "$city" && "${own[@]}" BEADS_DOLT_SERVER_PORT="$GATE_PORT" bd create "timing gate seed $n" --priority 4 --metadata '{"gc.routed_to":"pi"}' >/dev/null)
done

{
    printf 'COPY_PORT=%s\nCOPY_DB=%s\n' "$GATE_PORT" "$GATE_DB"
    printf 'LIVE_PORTS=%q\n' "${live_ports% }"
} >"$GATE_DIR/gate.env"
# What gate.sh compares with, before a change and after it is taken away.
"$HERE/state.sh" "$GATE_DIR" "$GATE_PORT" "$GATE_DB" >"$GATE_DIR/state"
ready=1
echo "timing gate copy: ready in $GATE_DIR on port $GATE_PORT"
