// Behavioral tests for the pi gc-hooks.js tool-call loop guard.
//
// Run directly with `node --test internal/hooks/pi_loop_guard.test.mjs`;
// TestPiLoopGuardNodeSuite (pi_loop_guard_node_test.go) runs the same file
// under `go test ./internal/hooks` whenever node is on PATH.
//
// The guard stops a stuck agent from repeating one identical tool call
// forever (ga-v1q4: a dog re-ran the same `ps -eo args` ~40 times, hit the
// output cap and died). The suite drives the exported guard directly — the
// same function the `tool_call` hook consults — because that is the exact
// decision surface, and it needs no subprocess or fake gc.

import { describe, it, beforeEach } from "node:test";
import assert from "node:assert/strict";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

// Resolved from import.meta.url rather than import.meta.dirname (Node 20.11+):
// the PATH Bazel pins for tests can resolve an older system node.
const hookSource = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "..",
  "bootstrap",
  "packs",
  "core",
  "overlay",
  "per-provider",
  "pi",
  ".pi",
  "extensions",
  "gc-hooks.js",
);

const { default: gascityPiExtension, _loopGuard } = await import(
  pathToFileURL(hookSource).href
);

describe("pi gc-hooks loop guard", () => {
  beforeEach(() => {
    _loopGuard.reset();
  });

  it("exports the guard alongside the extension factory", () => {
    assert.equal(typeof gascityPiExtension, "function");
    assert.equal(typeof _loopGuard.check, "function");
    assert.ok(Number.isInteger(_loopGuard.max) && _loopGuard.max > 1);
  });

  it("lets the first distinct calls through and blocks at the streak cap", () => {
    const call = () => _loopGuard.check("bash", { command: "ps -eo args" });
    // Calls 1..max-1 run; call `max` is the repeated one that trips the guard.
    for (let i = 1; i < _loopGuard.max; i++) {
      assert.equal(call(), undefined, `call ${i} of an identical run must run`);
    }
    const blocked = call();
    assert.ok(blocked, "the repeated call must be blocked");
    assert.equal(blocked.block, true);
    assert.match(blocked.reason, /loop guard/);
    assert.match(blocked.reason, /change approach/);
  });

  it("a different tool call resets the streak", () => {
    const ps = () => _loopGuard.check("bash", { command: "ps -eo args" });
    const read = () => _loopGuard.check("read", { path: "/tmp/x" });
    ps();
    ps();
    // Interleave a different call: the ps streak must start over, so the next
    // ps is only the second identical call and still runs.
    assert.equal(read(), undefined);
    assert.equal(ps(), undefined, "a streak broken by another call must reset");
  });

  it("changed arguments are a different call, not a repeat", () => {
    assert.equal(_loopGuard.check("bash", { command: "ps -eo args" }), undefined);
    assert.equal(
      _loopGuard.check("bash", { command: "ps -eo args | head" }),
      undefined,
      "different arguments must not count as a repeat",
    );
  });

  it("blocks again on a fresh streak after tripping, not on every call", () => {
    const call = () => _loopGuard.check("bash", { command: "ps" });
    for (let i = 1; i < _loopGuard.max; i++) assert.equal(call(), undefined);
    assert.ok(call()?.block, "first trip blocks");
    // The guard resets after tripping, so a single further identical call is
    // the start of a new streak and runs rather than hard-blocking forever.
    assert.equal(call(), undefined, "after a trip the streak restarts");
  });

  it("handles non-serializable input without throwing", () => {
    const circular = {};
    circular.self = circular;
    assert.equal(_loopGuard.check("bash", circular), undefined);
  });
});
