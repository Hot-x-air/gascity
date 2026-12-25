#!/usr/bin/env bash
#
# Timing gate for a change of the schema, an index or a ready-path query of the city store. THROWAWAY COPY ONLY
# (make-copy.sh).
#
#   GATE_DIR=/folder/of/the/copy ./gate.sh UP DOWN
#
# UP is the shell command that makes the change on the copy, DOWN the one that takes it away. Both run in the claim city
# of the copy with a clean environment: they can call q "SQL", GC_DOLT_* and BEADS_DOLT_SERVER_* point at the copy, its
# gc, bd and dolt come first on PATH, and file names in them are absolute. Every path below is timed before UP, with it
# and after DOWN, N times each. FAIL when a path is slower with the change than FACTOR times the slower of the two runs without it,
# plus SLACK ms, in two rounds, or when a path gives an error.
# Exit 0 PASS, 1 FAIL, 2 NO RESULT (refused, not every path timed, the change itself did not work, or the copy's schema,
# gc or bd were not as make-copy.sh left them, before the change or after DOWN).
#
# GATE_PORT and GATE_DB (those of the copy), N, FACTOR, SLACK, PATHS and CLAIM_TIMEOUT can be set. gc and bd are always
# the copy's own $GATE_DIR/bin/gc and bin/bd.
set -u

no_result() {
    echo "GATE NO RESULT: $*"
    exit 2
}
[ $# = 2 ] || no_result "usage: GATE_DIR=... gate.sh UP DOWN"
UP=$1 DOWN=$2
: "${GATE_DIR:?the folder make-copy.sh made}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GATE_DIR="$(cd "$GATE_DIR" 2>/dev/null && pwd)" || no_result "no such folder"
[ -f "$GATE_DIR/gate.env" ] || no_result "$GATE_DIR holds no copy (no gate.env)"
# shellcheck source=/dev/null
. "$GATE_DIR/gate.env"
PORT=${GATE_PORT:-$COPY_PORT} DB=${GATE_DB:-$COPY_DB}
N=${N:-7} FACTOR=${FACTOR:-1.25} SLACK=${SLACK:-100}
BD=$GATE_DIR/bin/bd DOLT=$GATE_DIR/bin/dolt

[[ $N =~ ^[1-9][0-9]*$ ]] || no_result "N must be a whole number of at least 1, not '$N'"
ALL=(join blocked probe rootlookup fullrows bdready bdlist claim)
O=("${ALL[@]}")
PART=
if [ -n "${PATHS:-}" ]; then
    read -ra O <<<"$PATHS"
    [ ${#O[@]} -gt 0 ] || no_result "PATHS names no path"
    for p in "${O[@]}"; do
        [[ " ${ALL[*]} " == *" $p "* ]] || no_result "no path named '$p'"
    done
    for p in "${ALL[@]}"; do
        [[ " ${O[*]} " == *" $p "* ]] || PART=1
    done
fi

# The live server first: whatever else is wrong, nothing here may reach it.
for live in $LIVE_PORTS ${LIVE_PORT:-}; do
    [ "$PORT" != "$live" ] || no_result "refused, port $PORT is the live server's"
done
[ "$PORT" = "$COPY_PORT" ] || no_result "refused, port $PORT is not the copy's ($COPY_PORT)"

# Nothing of the caller's city reaches the copy: everything below starts from an empty environment.
own=(env -i HOME="$GATE_DIR/home" GC_HOME="$GATE_DIR/home/.gc" XDG_RUNTIME_DIR="$GATE_DIR/run" TMUX_TMPDIR="$GATE_DIR/run"
    PATH="$GATE_DIR/bin:/usr/local/bin:/usr/bin:/bin" GC_DISABLE_USAGE_METRICS=1)
q() { "${own[@]}" "$DOLT" --host 127.0.0.1 --port "$PORT" --user root --password "" --no-tls --use-db "$DB" sql -r csv -q "$1" </dev/null; }
b() { (cd "$GATE_DIR/claimcity" && "${own[@]}" BEADS_DOLT_SERVER_PORT="$PORT" timeout 90 "$BD" "$@" </dev/null); }
claim() { GATE_DIR=$GATE_DIR GATE_PORT=$PORT GATE_DB=$DB "$HERE/claim.sh"; }

q "SELECT COUNT(*) FROM timing_gate_copy" >/dev/null 2>&1 || no_result "refused, the server on port $PORT holds no copy made by make-copy.sh"

# UP and DOWN run in the claim city, pointed at the copy, with a q of their own.
# shellcheck disable=SC2016 # expanded by the shell that runs the change
QDEF='q() { dolt --host 127.0.0.1 --port "$GC_DOLT_PORT" --user root --password "" --no-tls --use-db "$GC_DOLT_DATABASE" sql -r csv -q "$1" </dev/null; }'
change() {
    (cd "$GATE_DIR/claimcity" && "${own[@]}" GATE_DIR="$GATE_DIR" GC_CITY="$GATE_DIR/claimcity" \
        GC_DOLT_HOST=127.0.0.1 GC_DOLT_PORT="$PORT" GC_DOLT_USER=root GC_DOLT_PASSWORD='' GC_DOLT_DATABASE="$DB" \
        BEADS_DIR="$GATE_DIR/claimcity/.beads" BEADS_DOLT_SERVER_HOST=127.0.0.1 BEADS_DOLT_SERVER_PORT="$PORT" \
        BEADS_DOLT_SERVER_USER=root BEADS_DOLT_SERVER_DATABASE="$DB" bash -c "$QDEF"$'\n'"$1" </dev/null)
}

# The copy is as make-copy.sh left it: same schema, same gc and bd.
as_made() {
    local now
    now=$("$HERE/state.sh" "$GATE_DIR" "$PORT" "$DB") || return 1
    diff "$GATE_DIR/state" - <<<"$now" >"$GATE_DIR/state.diff"
}
# A run that failed or was cut off may have left its change behind, and a slow "before" would let a slow change pass.
[ ! -e "$GATE_DIR/unclean" ] || no_result "a run on this copy failed or was cut off during its change; make a new copy"
[ -f "$GATE_DIR/state" ] || no_result "$GATE_DIR has no record of the copy's state; make a new copy"
as_made || no_result "the copy's schema, gc or bd are not as make-copy.sh left them ($GATE_DIR/state.diff); make a new copy"

T="('blocks','parent-child','conditional-blocks','waits-for')"
root=$(q "SELECT JSON_UNQUOTE(JSON_EXTRACT(metadata, '\$.\"gc.root_bead_id\"')) r FROM wisps WHERE JSON_EXTRACT(metadata, '\$.\"gc.root_bead_id\"') IS NOT NULL LIMIT 1" | tail -n 1)
declare -A P M
P[join]="q \"SELECT EXISTS (SELECT 1 FROM issues JOIN wisps ON wisps.id = issues.id) a\""
P[blocked]="q \"SELECT EXISTS (SELECT t.id FROM issues t WHERE t.is_blocked = 1 AND NOT EXISTS (SELECT 1 FROM dependencies d WHERE d.issue_id = t.id AND d.type IN $T)) a\""
P[probe]="q \"SELECT EXISTS (SELECT 1 FROM wisps), EXISTS (SELECT 1 FROM wisp_dependencies), EXISTS (SELECT t.id FROM issues t WHERE t.is_blocked = 1 AND NOT EXISTS (SELECT 1 FROM dependencies d WHERE d.issue_id = t.id AND d.type IN $T)), EXISTS (SELECT t.id FROM wisps t WHERE t.is_blocked = 1 AND NOT EXISTS (SELECT 1 FROM wisp_dependencies d WHERE d.issue_id = t.id AND d.type IN $T)), EXISTS (SELECT 1 FROM issues WHERE defer_until IS NOT NULL AND defer_until > UTC_TIMESTAMP()), EXISTS (SELECT 1 FROM wisps WHERE defer_until IS NOT NULL AND defer_until > UTC_TIMESTAMP()), EXISTS (SELECT 1 FROM issues JOIN wisps ON wisps.id = issues.id)\""
P[rootlookup]="q \"SELECT id FROM wisps WHERE JSON_UNQUOTE(JSON_EXTRACT(metadata, '\\\$.\\\"gc.root_bead_id\\\"')) = '$root'\""
P[fullrows]="q \"SELECT * FROM issues WHERE status = 'open' ORDER BY priority, created_at LIMIT 200\""
P[bdready]="b --readonly ready --json --limit 20"
P[bdlist]="b --readonly list --status in_progress --include-ephemeral --json --limit 0"
P[claim]="claim"

# Puts the tickets that the claims took back, so that every claim starts from the same queue (outside the timing).
reset_claims() { q "UPDATE issues SET status='open', assignee=NULL WHERE (status='in_progress' AND assignee='pi') OR assignee LIKE 'gate-%'; UPDATE wisps SET status='open', assignee=NULL WHERE assignee LIKE 'gate-%'" >/dev/null; }

BAD=
measure() {
    local label=$1 p s ms
    for p in "${O[@]}"; do
        ms=
        eval "${P[$p]}" >/dev/null 2>&1
        [ "$p" = claim ] && reset_claims
        for _ in $(seq "$N"); do
            s=$(date +%s%N)
            # The answers hold ticket text, so only the exit code and the error output tell an error.
            if ! eval "${P[$p]}" >/dev/null 2>"$GATE_DIR/path.err" || grep -qiE '^error|panic|no beads database' "$GATE_DIR/path.err"; then
                BAD="$BAD $label:$p-error"
                head -n 3 "$GATE_DIR/path.err"
            fi
            ms="$ms $((($(date +%s%N) - s) / 1000000))"
            [ "$p" = claim ] && reset_claims
        done
        M[$label,$p]=$(tr ' ' '\n' <<<"$ms" | grep . | sort -n | awk '{a[NR]=$1} END{print a[int((NR+1)/2)]}')
        printf '%-8s %-11s median %6s ms  (%s )\n' "$label" "$p" "${M[$label,$p]}" "$ms"
    done
}
# A migration refuses to run over rows that are not committed, and the claims leave some.
settle() { q "CALL DOLT_ADD('-A'); CALL DOLT_COMMIT('--skip-empty','-m','gate: rows of the timed claims')" >/dev/null; }
# One round: time without, with and after the change. SLOW holds the paths that were slower with it.
round() {
    local p w r
    SLOW=
    settle
    measure before
    settle
    : >"$GATE_DIR/unclean"
    change "$UP" || no_result "the change itself failed, nothing was compared; make a new copy"
    measure with
    settle
    change "$DOWN" || no_result "the change could not be taken away again, look at the copy"
    as_made || no_result "DOWN did not put the copy back ($GATE_DIR/state.diff); make a new copy"
    rm -f "$GATE_DIR/unclean"
    measure after
    for p in "${O[@]}"; do
        w=${M[with,$p]} r=${M[before,$p]}
        [ "${M[after,$p]}" -gt "$r" ] && r=${M[after,$p]}
        if awk -v w="$w" -v r="$r" -v f="$FACTOR" -v s="$SLACK" 'BEGIN{exit !(w>r*f+s)}'; then
            SLOW="$SLOW $p"
            echo "slower: $p $r -> $w ms"
        fi
    done
}

echo "timing gate $(sha256sum "${BASH_SOURCE[0]}" | cut -c1-12) on the copy at port $PORT, $(date -u +%Y-%m-%dT%H:%M:%SZ), N=$N FACTOR=$FACTOR SLACK=$SLACK"
round
# A busy machine can slow one path by chance, so a path fails only when it is slower in a second round too.
if [ -n "$SLOW" ]; then
    echo "second round for:$SLOW"
    read -ra O <<<"$SLOW"
    round
fi
[ -z "$PART" ] || no_result "only some paths were timed, which is no verdict (slower:${SLOW:- none}, errors:${BAD:- none})"
if [ -z "$BAD$SLOW" ]; then echo "GATE PASS"; else
    echo "GATE FAIL$SLOW$BAD"
    exit 1
fi
