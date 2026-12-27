// Behavioral tests for the pi gc-hooks.js tool-call loop guard.
//
// Run directly with `node --test internal/hooks/pi_loop_guard.test.mjs`;
// TestProviderPluginNodeSuite (plugin_node_test.go) runs the same file
// under `go test ./internal/hooks` whenever node is on PATH.
//
// The guard stops a stuck agent from repeating one identical tool call
// forever (ga-v1q4: a dog re-ran the same `ps -eo args` ~40 times, hit the
// output cap and died). The suite drives the exported guard directly — the
// same function the `tool_call` hook consults — because that is the exact
// decision surface, and it needs no subprocess or fake gc.

import { describe, it, beforeEach } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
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

// The hook reads GC_BIN once at load and calls gc from before_agent_start, so
// point it at a gc that does nothing before importing.
const fakeGcDir = fs.mkdtempSync(path.join(os.tmpdir(), "pi-loop-guard-"));
const fakeGc = path.join(fakeGcDir, "gc");
fs.writeFileSync(fakeGc, "#!/bin/sh\nexit 0\n", { mode: 0o755 });
process.env.GC_BIN = fakeGc;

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

  it("keeps blocking an identical run after tripping (ga-v1q4: 40 identical calls)", () => {
    const call = () => _loopGuard.check("bash", { command: "ps -eo args" });
    let allowed = 0;
    let blocked = 0;
    for (let i = 0; i < 40; i++) {
      if (call()?.block) blocked += 1;
      else allowed += 1;
    }
    // Only the calls before the cap run; a block must not restart the streak,
    // or the loop resumes and runs two of every three attempts.
    assert.equal(allowed, _loopGuard.max - 1, "only the calls before the cap run");
    assert.equal(blocked, 40 - (_loopGuard.max - 1), "every call from the cap on is blocked");
  });

  it("recovers after a distinct call once the guard has tripped", () => {
    const ps = () => _loopGuard.check("bash", { command: "ps" });
    for (let i = 1; i < _loopGuard.max; i++) assert.equal(ps(), undefined);
    assert.ok(ps()?.block, "first trip blocks");
    assert.ok(ps()?.block, "the same call stays blocked");
    assert.equal(_loopGuard.check("read", { path: "/tmp/x" }), undefined, "a different call runs");
    assert.equal(ps(), undefined, "after a different call the old call starts a fresh streak");
    assert.equal(
      _loopGuard.check("bash", { command: "ps" }),
      undefined,
      "the second call of the fresh streak still runs",
    );
  });

  it("recovers when only the arguments change once the guard has tripped", () => {
    for (let i = 1; i < _loopGuard.max; i++) _loopGuard.check("bash", { command: "ps" });
    assert.ok(_loopGuard.check("bash", { command: "ps" })?.block);
    assert.equal(_loopGuard.check("bash", { command: "ps -e" }), undefined);
  });

  it("lets the graph worker's four-call re-check run (graph-worker.md, Re-checking Before Drain)", () => {
    // After closing a bead the worker runs `gc hook --claim --json` and then
    // re-checks up to three more times, each the same call in its own tool call.
    for (let i = 1; i <= 4; i++) {
      assert.equal(
        _loopGuard.check("bash", { command: "gc hook --claim --json" }),
        undefined,
        `re-check call ${i} of 4 must run`,
      );
    }
  });

  it("a new agent run clears a tripped streak", () => {
    const handlers = {};
    gascityPiExtension({
      on(name, fn) {
        handlers[name] = fn;
      },
    });
    const claim = () =>
      handlers.tool_call({ toolName: "bash", input: { command: "gc hook --claim --json" } });
    for (let i = 1; i < _loopGuard.max; i++) assert.equal(claim(), undefined);
    assert.ok(claim()?.block, "the streak trips inside one run");
    // A later wake ("check for assigned work") starts a new run.
    handlers.before_agent_start({ systemPrompt: "base" }, { cwd: fakeGcDir });
    assert.equal(claim(), undefined, "the first call of a new run must run");
  });

  const hookHandlers = () => {
    const handlers = {};
    gascityPiExtension({
      on(name, fn) {
        handlers[name] = fn;
      },
    });
    return handlers;
  };

  it("lets a claim run again for as long as it ends with drain reason deadline", () => {
    const handlers = hookHandlers();
    const input = { command: "gc hook --claim --drain-ack --json" };
    const result = (text) =>
      handlers.tool_result({ toolName: "bash", input, content: [{ type: "text", text }] });
    for (let i = 1; i <= 3 * _loopGuard.max; i++) {
      assert.equal(handlers.tool_call({ toolName: "bash", input }), undefined, `claim ${i}`);
      result('{"action":"drain","reason":"deadline"}');
    }
    // Any other answer counts towards the streak again.
    for (let i = 1; i < _loopGuard.max; i++) {
      assert.equal(handlers.tool_call({ toolName: "bash", input }), undefined);
      result('{"action":"drain","reason":"no_work"}');
    }
    assert.ok(handlers.tool_call({ toolName: "bash", input })?.block);
  });

  it("does not let another command's output clear the streak", () => {
    const handlers = hookHandlers();
    const input = { command: "cat claim.log" };
    for (let i = 1; i < _loopGuard.max; i++) {
      assert.equal(handlers.tool_call({ toolName: "bash", input }), undefined);
      handlers.tool_result({
        toolName: "bash",
        input,
        content: [{ type: "text", text: '{"reason":"deadline"}' }],
      });
    }
    assert.ok(handlers.tool_call({ toolName: "bash", input })?.block);
  });

  it("does not count the calls a script makes: one script may poll", () => {
    const handlers = hookHandlers();
    const nested = { toolName: "bash", input: { command: "ps" }, parentToolCallId: "c1" };
    for (let i = 1; i <= 3 * _loopGuard.max; i++) {
      assert.equal(handlers.tool_call(nested), undefined, `nested call ${i}`);
    }
  });

  it("blocks a model that repeats one script, whatever the script calls", () => {
    const handlers = hookHandlers();
    const script = { toolName: "codemode", input: { code: "await tools.bash({command:'ps'})" } };
    let blocked;
    for (let i = 1; i <= _loopGuard.max; i++) {
      blocked = handlers.tool_call(script);
      handlers.tool_call({ toolName: "bash", input: { command: "ps" }, parentToolCallId: `c${i}` });
    }
    assert.ok(blocked?.block, "the script's own calls must not reset the model's streak");
  });

  it("handles non-serializable input without throwing", () => {
    const circular = {};
    circular.self = circular;
    assert.equal(_loopGuard.check("bash", circular), undefined);
  });
});
