package scripts_test

import (
	"strings"
	"testing"
)

// workladderSuite is the unit lane's //internal/workladder:workladder_test,
// whose property sims each run for seconds to minutes.
var workladderSuite = shardedGoTest{
	build:      "internal/workladder/BUILD.bazel",
	rule:       "workladder_test",
	dir:        "internal/workladder",
	heavyTests: "internal/workladder/heavy_tests.txt",
	tags:       map[string]bool{"linux": true, "amd64": true},
}

// TestWorkladderShardsKeepHeavyTestsApart guards workladder_test's shards
// against its timeout: with two or three of the sims in
// internal/workladder/heavy_tests.txt in one shard, a loaded worker ran that
// shard past 300 s (ga-9yad1bw0).
func TestWorkladderShardsKeepHeavyTestsApart(t *testing.T) {
	checkHeavyTestsApart(t, workladderSuite)
}

// TestWorkladderTimeoutFitsItsHeavySims keeps workladder_test at the large
// timeout (900 s). On a loaded fork CI runner three 9-shard shards with one
// heavy sim each still hit the medium 300 s timeout (run 48591266304,
// gc-snsf.282).
func TestWorkladderTimeoutFitsItsHeavySims(t *testing.T) {
	root := repoRoot(t)
	rule := goTestRule(t, readFile(t, root, workladderSuite.build), workladderSuite.build, workladderSuite.rule)
	if !strings.Contains(rule, "\n    size = \"large\",") {
		t.Errorf("%s: %s must keep size = \"large\" (900 s); one 100k-sequence sim shard exceeded the medium 300 s timeout on a loaded runner (gc-snsf.282)",
			workladderSuite.build, workladderSuite.rule)
	}
}
