#!/usr/bin/env bash
# test-ci-route.sh — the route for a check that cannot run on this host
# (gc-snsf.133): GC_PRECOMMIT_LINT and GC_PREPUSH_SUITE=ci, the fork-verify
# nogo job the lint leans on, and the `make lint-changed` that job runs.
#
# The real hooks, the job's real step script and the real Makefile run in
# temporary directories; go, make, bd, git and bazel are recorded stand-ins
# where a case needs them. A shell test, so a change to the route does not have
# to change Go files and start the pre-push suite it exists to route around.

# The stand-ins below are sh bodies, single-quoted to expand when they run.
# shellcheck disable=SC2016
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PRECOMMIT="$REPO_ROOT/.githooks/pre-commit"
WORKFLOW="$REPO_ROOT/.github/workflows/fork-verify.yml"

pass=0
fail=0
record_pass() { echo "  ok   $1"; pass=$((pass + 1)); }
record_fail() { echo "  FAIL $1 — $2"; fail=$((fail + 1)); }
check_eq() { if [ "$2" = "$3" ]; then record_pass "$1"; else record_fail "$1" "got [$2], want [$3]"; fi; }
check_has() {
    case "$2" in
    *"$3"*) record_pass "$1" ;;
    *) record_fail "$1" "missing [$3] in: $2" ;;
    esac
}

export GIT_AUTHOR_NAME="Test Author" GIT_AUTHOR_EMAIL="author@example.com"
export GIT_COMMITTER_NAME="Test Author" GIT_COMMITTER_EMAIL="author@example.com"
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GC_PRECOMMIT_LINT GC_PREPUSH_SUITE MAKEFLAGS MAKELEVEL MFLAGS 2>/dev/null || true

TMP="$(mktemp -d "${TMPDIR:-/tmp}/gc-ci-route.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

# stub <dir> <name> <body>: an executable sh stand-in.
stub() {
    mkdir -p "$1"
    printf '#!/bin/sh\n%s\n' "$3" >"$1/$2"
    chmod +x "$1/$2"
}

new_repo() {
    git -C "$1" init -q -b main
    git -C "$1" config commit.gpgsign false
    git -C "$1" add .
    git -C "$1" commit -qm base
}

# ---------------------------------------------------------------------------
# pre-commit, GC_PRECOMMIT_LINT: only ci skips the lint, and nothing else.
# ---------------------------------------------------------------------------
BIN="$TMP/bin"
stub "$BIN" bd 'exit 0'
stub "$BIN" go 'echo "go $*" >>"$RUNS"'
stub "$BIN" make 'echo "make $*" >>"$RUNS"; exit "$LINT_EXIT"'

LINT_RUN="make lint-changed LINT_CHANGED_SCOPE=staged"
CODEGEN="go run ./cmd/genspec
go generate ./internal/api/genclient
go run ./cmd/genschema"

# run_precommit <name> <mode or empty> <lint exit>: sets code, out and runs.
run_precommit() {
    local repo="$TMP/$1" f
    mkdir -p "$repo/.githooks/lib" "$repo/scripts" "$repo/internal/api/genclient" "$repo/docs/reference/schema"
    cp "$PRECOMMIT" "$repo/.githooks/pre-commit"
    cp "$REPO_ROOT/.githooks/lib/beads-chain.sh" "$repo/.githooks/lib/beads-chain.sh"
    chmod +x "$repo/.githooks/pre-commit" "$repo/.githooks/lib/beads-chain.sh"
    stub "$repo/scripts" precommit-format-staged-go 'cat >/dev/null; echo format >>"$RUNS"'
    # The files the hook regenerates and stages, committed unchanged.
    for f in internal/api/openapi.json internal/api/genclient/client_gen.go \
        docs/reference/schema/openapi.json docs/reference/schema/openapi.txt \
        docs/reference/schema/city-schema.json docs/reference/schema/city-schema.txt \
        docs/reference/schema/pack-schema.json docs/reference/schema/pack-schema.txt \
        docs/reference/config.md docs/reference/cli.md; do
        echo generated >"$repo/$f"
    done
    new_repo "$repo"
    echo 'package main' >"$repo/main.go"
    git -C "$repo" add main.go
    : >"$repo.runs"
    out="$(cd "$repo" && env PATH="$BIN:$PATH" RUNS="$repo.runs" LINT_EXIT="$3" \
        ${2:+GC_PRECOMMIT_LINT="$2"} bash .githooks/pre-commit 2>&1)"
    code=$?
    runs="$(cat "$repo.runs")"
}

echo "pre-commit GC_PRECOMMIT_LINT"
run_precommit unset "" 0
check_eq "unset: passes" "$code" 0
check_eq "unset: lints here, then generates" "$runs" "format
$LINT_RUN
$CODEGEN"

run_precommit unset-red "" 1
check_eq "unset: a lint failure blocks the commit" "$code" 1
check_eq "unset: and stops there" "$runs" "format
$LINT_RUN"

run_precommit ci ci 1
check_eq "ci: passes without the lint" "$code" 0
check_eq "ci: every other step still runs" "$runs" "format
$CODEGEN"
check_has "ci: says the lint did not run" "$out" "nogo lint and vet NOT run here"
check_has "ci: says how to start the job on any branch" "$out" \
    "gh workflow run fork-verify.yml -R <your-fork> --ref main"

run_precommit unknown skip 0
check_eq "unknown value: refused" "$code" 2
check_eq "unknown value: before lint or codegen" "$runs" "format"
check_has "unknown value: names the values" "$out" "is not one of local, ci"

# ---------------------------------------------------------------------------
# pre-push, GC_PREPUSH_SUITE=ci: the route claims no pass it cannot get.
# ---------------------------------------------------------------------------
echo "pre-push GC_PREPUSH_SUITE=ci"
PUSH="$TMP/push"
mkdir -p "$PUSH/.githooks/lib"
cp "$REPO_ROOT/.githooks/lib/push-suite.sh" "$REPO_ROOT/.githooks/lib/local-runtime.sh" "$PUSH/.githooks/lib/"
new_repo "$PUSH"
# bazel and make stand in, so a broken mode can never start a real suite.
PUSHBIN="$TMP/pushbin"
stub "$PUSHBIN" bazel 'echo "bazel $*" >>"$RUNS"'
stub "$PUSHBIN" make 'echo "make $*" >>"$RUNS"'
: >"$TMP/push.runs"
out="$(cd "$PUSH" && env PATH="$PUSHBIN:$PATH" RUNS="$TMP/push.runs" GC_PREPUSH_SUITE=ci \
    bash .githooks/lib/push-suite.sh 2>&1)"
code=$?
check_eq "passes the push" "$code" 0
check_eq "starts no bazel or make" "$(cat "$TMP/push.runs")" ""
check_has "holds the merge for bazel CI" "$out" "do not merge until bazel CI"
check_has "says it is judged against live" "$out" "comparing its failures with live"

# ---------------------------------------------------------------------------
# fork-verify, job nogo: its condition, its command, and it fails closed.
# ---------------------------------------------------------------------------
echo "fork-verify nogo job"
job="$(awk '/^  [A-Za-z0-9_-]+:$/ { inside = ($1 == "nogo:") } inside' "$WORKFLOW")"
check_eq "runs in forks only" "$(printf '%s\n' "$job" | grep -E '^    if:')" \
    "    if: \${{ github.repository != 'gastownhall/gascity' }}"
case "$job" in
*BAZEL_FORK_CACHE* | *config=fork-cache*) record_fail "no shared cache" "the job turns the fork cache on" ;;
*) record_pass "no shared cache" ;;
esac
step="$(printf '%s\n' "$job" | awk '
    /- name: nogo over the changed packages$/ { named = 1; next }
    named && /^        run: \|$/ { body = 1; next }
    body && /^          / { print substr($0, 11); next }
    body { exit }')"

GITBIN="$TMP/stepbin"
stub "$GITBIN" git 'if [ "$1" = merge-base ]; then [ "$MERGE_BASE_EXIT" = 0 ] || exit "$MERGE_BASE_EXIT"; echo base123; fi'
stub "$GITBIN" make 'echo "$*" >>"$RUNS"'

# run_step <merge-base exit>: the step as GitHub runs it, bash -e.
run_step() {
    : >"$TMP/step.runs"
    out="$(env PATH="$GITBIN:$PATH" RUNS="$TMP/step.runs" MERGE_BASE_EXIT="$1" bash --noprofile --norc -e -c "$step" 2>&1)"
    code=$?
    runs="$(cat "$TMP/step.runs")"
}

run_step 0
check_eq "lints: step passes" "$code" 0
check_eq "lints the packages changed since live" "$runs" \
    "lint-changed LINT_CHANGED_SCOPE=tracked LINT_CHANGED_REF=base123 NOGO_BUILD_FLAGS=--keep_going --output_groups=nogo_fix --local_resources=cpu=1"
run_step 1
if [ "$code" -ne 0 ]; then record_pass "no merge base: step fails"; else record_fail "no merge base: step fails" "it passed: $out"; fi
check_eq "no merge base: nothing is linted as if it had passed" "$runs" ""

# ---------------------------------------------------------------------------
# make lint-changed: a file list that cannot be read is not "nothing changed".
# ---------------------------------------------------------------------------
echo "make lint-changed"
MK="$TMP/mk"
mkdir -p "$MK/alpha"
: >"$MK/alpha/BUILD.bazel"
echo 'package alpha' >"$MK/alpha/alpha.go"
new_repo "$MK"
echo '// changed' >>"$MK/alpha/alpha.go"
MKBIN="$TMP/mkbin"
stub "$MKBIN" go 'exit 0'
stub "$MKBIN" bazel 'echo "$*" >>"$RUNS"'

# run_lint <ref>: the tracked scope, the one the nogo job uses.
run_lint() {
    : >"$TMP/lint.runs"
    out="$(cd "$MK" && env PATH="$MKBIN:$PATH" RUNS="$TMP/lint.runs" make --no-print-directory \
        -f "$REPO_ROOT/Makefile" NOGO_BAZEL="$MKBIN/bazel" LINT_CHANGED_SCOPE=tracked \
        LINT_CHANGED_REF="$1" lint-changed 2>&1)"
    code=$?
    runs="$(cat "$TMP/lint.runs")"
}

run_lint HEAD
check_eq "a readable ref lints" "$runs" "build --keep_going --output_groups=nogo_fix //alpha:all"
run_lint no-such-ref
if [ "$code" -ne 0 ]; then record_pass "an unreadable ref fails"; else record_fail "an unreadable ref fails" "it passed: $out"; fi
check_eq "an unreadable ref lints nothing" "$runs" ""

echo "pass=$pass fail=$fail"
[ "$fail" -eq 0 ]
