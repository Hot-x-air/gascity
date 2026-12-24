#!/usr/bin/env bash
# The beads-module rule of check-native-dependency-surface.sh: exactly one beads
# module, upstream or the pinned Hot-x-air replacement.
set -euo pipefail

guard="$(cd "$(dirname "$0")" && pwd)/check-native-dependency-surface.sh"
tmp="$(mktemp -d "${TEST_TMPDIR:-${TMPDIR:-/tmp}}/beads-guard.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
: >"$tmp/gc"
chmod +x "$tmp/gc"
failed=0

# check WANT(pass|fail) NAME "module version"...
check() {
	local want="$1" name="$2" got=pass
	shift 2
	printf '%s h1:x=\n' "example.com/other v1.0.0" "$@" >"$tmp/go.sum"
	(cd "$tmp" && bash "$guard" --gc-binary "$tmp/gc") >"$tmp/out" 2>&1 || got=fail
	# A failure counts only when the beads rule made it.
	if [ "$got" = fail ] && ! grep -q "expected exactly one beads module" "$tmp/out"; then got=error; fi
	if [ "$got" != "$want" ]; then
		echo "FAIL: $name: want $want, got $got: $(cat "$tmp/out")"
		failed=1
	fi
}

up="github.com/steveyegge/beads"
fork="github.com/Hot-x-air/beads"
check pass "upstream" "$up v1.4.0" "$up v1.4.0/go.mod" "$up v1.3.0/go.mod"
check pass "pinned replacement" "$fork v1.4.3" "$fork v1.4.3/go.mod"
check fail "replacement at another version" "$fork v1.4.4" "$fork v1.4.4/go.mod"
check fail "replacement at two versions" "$fork v1.4.3" "$fork v1.4.2/go.mod"
check fail "another replacement" "github.com/someone/beads v1.4.3"
check fail "upstream and the replacement" "$up v1.4.0" "$fork v1.4.3"
check fail "a second beads module" "$fork v1.4.3" "github.com/someone/beads/v2 v2.0.0"
check fail "no beads module"
exit "$failed"
