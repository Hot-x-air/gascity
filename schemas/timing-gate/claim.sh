#!/usr/bin/env bash
#
# One whole claim by a new session on the claim city of the copy; prints the answer. gate.sh calls it. It writes to the
# copy only, with its own
# $GATE_DIR/bin/gc: GATE_DIR (from make-copy.sh), GATE_PORT, GATE_DB, and CLAIM_TIMEOUT in seconds (110).
set -u
: "${GATE_DIR:?}" "${GATE_PORT:?}" "${GATE_DB:?}"
city=$GATE_DIR/claimcity
cd "$city" || exit 1
jq -e --argjson port "$GATE_PORT" '.dolt_server_port==$port' .beads/metadata.json >/dev/null || {
    echo "error: the claim city does not use port $GATE_PORT"
    exit 1
}
n=gate-$(date +%s%N)
out=$(env -i HOME="$GATE_DIR/home" GC_HOME="$GATE_DIR/home/.gc" XDG_RUNTIME_DIR="$GATE_DIR/run" TMUX_TMPDIR="$GATE_DIR/run" \
    PATH="$GATE_DIR/bin:/usr/local/bin:/usr/bin:/bin" GC_DISABLE_USAGE_METRICS=1 GC_HOOK_CLAIM_READ_BUDGET=60s \
    GC_DOLT_HOST=127.0.0.1 GC_DOLT_PORT="$GATE_PORT" GC_DOLT_USER=root GC_DOLT_DATABASE="$GATE_DB" \
    GC_CITY="$city" GC_AGENT=pi GC_SESSION_NAME="$n" GC_SESSION_ID="$n" GC_ALIAS="$n" GC_TEMPLATE=pi GC_SESSION_ORIGIN=ephemeral \
    timeout "${CLAIM_TIMEOUT:-110}" "$GATE_DIR/bin/gc" hook pi --claim --json </dev/null 2>"$GATE_DIR/claim.err")
rc=$?
echo "$out"
[ "$rc" = 0 ] && [ "$(jq -r '.action+"/"+.reason' <<<"$out")" = work/claimed ] || {
    echo "error: no new claim, rc=$rc"
    exit 1
}
