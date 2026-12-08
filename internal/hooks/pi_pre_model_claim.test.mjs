// Behavioral tests for the pi gc-hooks.js pre-model claim step (gc-snsf.4).
//
// Run directly with `node --test internal/hooks/pi_pre_model_claim.test.mjs`;
// TestPiPreModelClaimNodeSuite (pi_pre_model_claim_node_test.go) runs the same
// file under `go test ./internal/hooks` whenever node is on PATH.
//
// The step runs `gc hook --claim --drain-ack --json` in the session before
// the first model turn and hands the model the claimed ticket (or the drain
// result) so a weak or slow model never has to execute the claim procedure
// itself. The suite drives the exported block builder directly — the exact
// decision surface — and then spawns the extension in a child process with a
// fake gc to pin the gate: the claim runs only when GC_PRE_MODEL_CLAIM=1.

import { describe, it, before, after } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

// Resolved from import.meta.url rather than import.meta.dirname (Node 20.11+):
// the PATH Bazel pins for tests can resolve an older system node.
const here = path.dirname(fileURLToPath(import.meta.url));
const hookSource = path.resolve(
  here,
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

const { _preModelClaim } = await import(pathToFileURL(hookSource).href);

describe("pi gc-hooks pre-model claim block builder", () => {
  const json = (obj) => JSON.stringify(obj);

  it("hands a claimed ticket to the model, with its work dir and branch", () => {
    const block = _preModelClaim.block(
      json({
        schema_version: "1",
        ok: true,
        command: "gc hook --claim",
        action: "work",
        reason: "claimed",
        bead_id: "gc-test.42",
        work_dir: "/tmp/wt",
        work_branch: "fix/gc-test.42",
      }),
    );
    assert.match(block, /PRE-MODEL CLAIM/);
    assert.match(block, /claimed bead gc-test\.42/);
    assert.match(block, /work_dir|Work dir \/tmp\/wt/);
    assert.match(block, /branch fix\/gc-test\.42/);
    assert.match(block, /gc bd show gc-test\.42 --json/);
  });

  it("hands a ticket even when the result carries no work dir", () => {
    const block = _preModelClaim.block(
      json({
        schema_version: "1",
        ok: true,
        command: "gc hook --claim",
        action: "work",
        reason: "existing_assignment",
        bead_id: "gc-test.42",
      }),
    );
    assert.match(block, /claimed bead gc-test\.42/);
    assert.match(block, /existing_assignment/);
    assert.doesNotMatch(block, /Work dir/);
  });

  it("reports an acknowledged drain as end the turn", () => {
    const block = _preModelClaim.block(
      json({
        schema_version: "1",
        ok: true,
        command: "gc hook --claim",
        action: "drain",
        reason: "no_work",
        drain_acknowledged: true,
      }),
    );
    assert.match(block, /no claimable work/);
    assert.match(block, /drain_acknowledged=true/);
    assert.match(block, /End the turn/);
  });

  it("flags an unacknowledged drain for reporting", () => {
    const block = _preModelClaim.block(
      json({
        schema_version: "1",
        ok: true,
        command: "gc hook --claim",
        action: "drain",
        drain_acknowledged: false,
      }),
    );
    assert.match(block, /drain_acknowledged=false/);
    assert.match(block, /report the result/);
    assert.doesNotMatch(block, /End the turn/);
  });

  it("falls back to the one-line claim when the step got no result", () => {
    const block = _preModelClaim.block("");
    assert.match(block, /no usable result/);
    assert.match(block, /gc hook --claim --drain-ack --json/);
    assert.match(block, /not an empty queue/);
  });

  it("falls back when the output is not the hook's JSON result", () => {
    const block = _preModelClaim.block("some human-facing text, no json");
    assert.match(block, /no usable result/);
  });

  it("falls back on an explicit failure result", () => {
    const block = _preModelClaim.block(
      json({ schema_version: "1", ok: false, command: "gc hook --claim" }),
    );
    assert.match(block, /no usable result/);
  });

  it("falls back on an unrecognized action", () => {
    const block = _preModelClaim.block(
      json({
        schema_version: "1",
        ok: true,
        command: "gc hook --claim",
        action: "mystery",
      }),
    );
    assert.match(block, /unrecognized/);
    assert.match(block, /action=mystery/);
  });

  it("reads the JSON line even when the command prints extra lines", () => {
    const block = _preModelClaim.block(
      `warning: something
${json({
        schema_version: "1",
        ok: true,
        command: "gc hook --claim",
        action: "drain",
        reason: "no_work",
        drain_acknowledged: true,
      })}
`,
    );
    assert.match(block, /no claimable work/);
  });
});

describe("pi gc-hooks pre-model claim gate", () => {
  let tmp;

  before(() => {
    tmp = fs.mkdtempSync(path.join(os.tmpdir(), "gc-pre-model-claim-"));
  });

  after(() => {
    fs.rmSync(tmp, { recursive: true, force: true });
  });

  // Spawn the extension in a child so the module-level env gate loads with
  // the chosen environment. The fake gc logs every exact
  // `hook --claim --drain-ack --json` call and answers it with a fixed claim
  // result (any other argv, such as `hook claim`, is not served, so a wrong
  // command fails the test); the other commands it serves stay
  // silent, as the real ones do when there is nothing to deliver.
  function spawnPrompt({ enabled, beadId }) {
    const claimLog = path.join(tmp, `claim-log-${Math.random().toString(36).slice(2)}`);
    fs.mkdirSync(tmp, { recursive: true });
    const fakeGc = path.join(tmp, "fake-gc.sh");
    fs.writeFileSync(
      fakeGc,
      `#!/bin/sh
case "$*" in
  "hook --claim --drain-ack --json")
    printf '%s\\n' "claim" >> "${claimLog}"
    printf '%s' '${JSON.stringify({
      schema_version: "1",
      ok: true,
      command: "gc hook --claim",
      action: "work",
      reason: "claimed",
      bead_id: beadId,
    })}'
    ;;
esac
exit 0
`,
      { mode: 0o755 },
    );
    const runner = path.join(tmp, "runner.cjs");
    fs.writeFileSync(
      runner,
      `const fs = require("node:fs");
const ext = require(process.env.GC_HOOK_PATH);
const handlers = {};
ext({ on: (name, fn) => { handlers[name] = fn; } });
const ctx = { cwd: process.cwd() };
const out = handlers.before_agent_start({ systemPrompt: "BASE PROMPT" }, ctx) || {};
process.stdout.write(JSON.stringify({
  prompt: out.systemPrompt || "BASE PROMPT",
  claimed: fs.existsSync(process.env.GC_CLAIM_LOG),
}));
`,
    );
    const env = {
      ...process.env,
      GC_HOOK_PATH: hookSource,
      GC_CLAIM_LOG: claimLog,
      GC_BIN: fakeGc,
    };
    if (!enabled) {
      delete env.GC_PRE_MODEL_CLAIM;
    } else {
      env.GC_PRE_MODEL_CLAIM = "1";
    }
    const raw = execFileSync(process.execPath, [runner], {
      env,
      encoding: "utf-8",
    });
    return JSON.parse(raw);
  }

  it("runs the claim and hands the ticket to the model when enabled", () => {
    const { prompt, claimed } = spawnPrompt({ enabled: true, beadId: "gc-test.7" });
    assert.equal(claimed, true, "the fake gc must have served the claim");
    assert.match(prompt, /PRE-MODEL CLAIM/);
    assert.match(prompt, /claimed bead gc-test\.7/);
    assert.ok(prompt.startsWith("BASE PROMPT"), "the base prompt stays first");
  });

  it("never claims when the gate is unset", () => {
    const { prompt, claimed } = spawnPrompt({ enabled: false, beadId: "gc-test.7" });
    assert.equal(claimed, false, "no claim may run without the gate");
    assert.doesNotMatch(prompt, /PRE-MODEL CLAIM/);
    assert.equal(prompt, "BASE PROMPT", "no additions when the step is off");
  });
});
