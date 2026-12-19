#!/usr/bin/env bash
# A copy of //cmd/gc outside its runfiles starts and runs: the binary carries
# ICU statically and names no ICU shared library. See BUILD.bazel.
set -euo pipefail

src=$1
dir=$(mktemp -d "${TEST_TMPDIR:-/tmp}/copied-gc.XXXXXX")
trap 'rm -rf "$dir"' EXIT
mkdir -p "$dir/bin" "$dir/home"
cp "$src" "$dir/bin/gc"

if LC_ALL=C grep -a -q -E 'libicu[a-z0-9]*\.so' "$dir/bin/gc"; then
	echo "FAIL: gc names an ICU shared library; ICU must be linked statically" >&2
	exit 1
fi

out=$(cd "$dir" && env -i HOME="$dir/home" PATH=/usr/bin:/bin "$dir/bin/gc" version 2>&1) || {
	echo "FAIL: copied gc did not start: $out" >&2
	exit 1
}
if [ "$out" != "dev" ]; then
	echo "FAIL: copied gc version printed $out, want dev" >&2
	exit 1
fi
echo "PASS: copied gc started and printed $out"
