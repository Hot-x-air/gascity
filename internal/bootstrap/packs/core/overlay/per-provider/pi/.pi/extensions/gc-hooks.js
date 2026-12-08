// Gas City hooks for Pi Coding Agent.
// Installed by gc into {workDir}/.pi/extensions/gc-hooks.js
// Managed by `gc hooks install`; put custom Pi hooks in separate extension
// files so upgrades can replace this file safely.
//
// Pi 0.70+ extension API uses a factory function and pi.on(...)
// subscriptions. Keep this file as .js for existing Gas City provider args
// and auto-discovery paths.
//
// Events:
//   session_start    → gc prime --hook (load context side effects)
//   session_compact  → gc prime --hook + gc handoff --auto "context cycle"
//   before_agent_start → gc hook --inject + queued nudges + unread mail
//                        (+ the pre-model claim step, when GC_PRE_MODEL_CLAIM=1)

const { execFileSync } = require("node:child_process");
const fs = require("node:fs");
const path = require("node:path");

const GC_PI_HOOK_VERSION = 11;
// Managed sessions supply the authoritative binary and PATH. Do not prepend
// ambient host locations here: gc's descendants must inherit the same runtime.
const GC_BIN = process.env.GC_BIN || "gc";
let mirrorTempCounter = 0;
// `gc prime --hook` writes the session's startup context to stdout. pi has no
// session_start hook surface that can inject into the model's context, so the
// SessionStart output is parked here and drained into the system prompt by the
// next before_agent_start. Dropping it would consume auto-handoff mail (gc
// archives it once the write succeeds) without ever delivering it.
let pendingPrimeContext = "";

// Loop guard: a dog that repeats one identical tool call in a row is stuck in a
// cycle (ga-v1q4: dog-7 re-ran the same `ps -eo args` ~40 times in 4 minutes,
// hit the output cap, compacted twice and died). Track the signature of each
// tool call — name plus a stable form of its arguments — and once the same
// signature repeats LOOP_GUARD_MAX times consecutively, block the call and tell
// the model to change approach instead of silently letting it burn the turn.
// A different tool call resets the streak, so legitimate repetition separated by
// other work is never penalized. State lives in the extension closure, so it is
// per loaded session and resets when the session reloads.
const LOOP_GUARD_MAX = 3;
let loopGuardLastSignature = "";
let loopGuardStreak = 0;

// Pre-model claim step (gc-snsf.4): a session whose environment sets
// GC_PRE_MODEL_CLAIM=1 runs `gc hook --claim --drain-ack --json` before every
// model turn and hands the model the claimed ticket (or the drain result)
// instead of making the model execute the claim procedure itself. Weak and
// slow models cannot reliably run the multi-command claim recipe inside the
// claim deadline; the claim is deterministic, so the session does it.
// Re-claiming in-progress work each turn is the turn-bound claim protocol:
// it returns reason=existing_assignment for the session's own ticket and
// surfaces a reassignment or release on the next turn instead of letting the
// model work on a stale ticket. Read once at module load: the pane's
// environment is fixed for the session's lifetime.
const preModelClaimEnabled = process.env.GC_PRE_MODEL_CLAIM === "1";

function preModelClaimBlock(raw) {
  // Parse the first non-empty line as the hook's JSON result; anything else
  // is a failure shape and the model falls back to the one-line claim itself.
  const lines = String(raw || "").split("\n").map((line) => line.trim());
  const jsonLine = lines.find((line) => line.startsWith("{")) || "";
  let result = null;
  if (jsonLine) {
    try {
      result = JSON.parse(jsonLine);
    } catch {
      result = null;
    }
  }
  if (!result || result.ok === false && result.action !== "drain") {
    return (
      "PRE-MODEL CLAIM: the pre-model claim step got no usable result. " +
      "Run `gc hook --claim --drain-ack --json` yourself, once. An error is " +
      "not an empty queue: report a failure instead of substituting bead " +
      "lists, ready queries or manual claims."
    );
  }
  if (result.action === "drain") {
    const acked = result.drain_acknowledged ? "true" : "false";
    return (
      "PRE-MODEL CLAIM: no claimable work " +
      `(${result.reason || "drain"}); drain_acknowledged=${acked}. ` +
      (acked === "true"
        ? "End the turn without claiming work."
        : "The drain was not acknowledged: report the result, do not claim different work this turn.")
    );
  }
  if (result.action === "work") {
    const where = result.work_dir
      ? ` Work dir ${result.work_dir}${result.work_branch ? `, branch ${result.work_branch}` : ""}.`
      : "";
    return (
      "PRE-MODEL CLAIM: this session claimed bead " +
      `${result.bead_id || "(unspecified)"} ` +
      `(${result.reason || "claimed"}).` +
      where +
      " This is your ticket: read it with `gc bd show " +
      String(result.bead_id || "<bead_id>") + " --json` and execute it. " +
      "Do not run your own work queries and do not claim other work in this turn."
    );
  }
  // Unknown action shape: treat as failure so the model claims itself.
  return (
    "PRE-MODEL CLAIM: the pre-model claim step returned an unrecognized " +
    `result (action=${result.action || "?"}). Run ` +
    "`gc hook --claim --drain-ack --json` yourself, once."
  );
}

function preModelClaim(cwd) {
  const raw = run(["hook", "claim", "--drain-ack", "--json"], cwd);
  if (!raw) {
    return preModelClaimBlock("");
  }
  return preModelClaimBlock(raw);
}

function loopGuardSignature(toolName, input) {
  try {
    return `${toolName}|${JSON.stringify(input ?? {})}`;
  } catch {
    // Non-serializable input: fall back to the tool name alone so the guard
    // still bounds a bare-name cycle without ever throwing out of the hook.
    return `${toolName}|<unserializable>`;
  }
}

function checkLoopGuard(toolName, input) {
  const signature = loopGuardSignature(toolName, input);
  if (signature === loopGuardLastSignature) {
    loopGuardStreak += 1;
  } else {
    loopGuardLastSignature = signature;
    loopGuardStreak = 1;
  }
  if (loopGuardStreak < LOOP_GUARD_MAX) {
    return undefined;
  }
  // Reset so the next distinct call, or a deliberate retry after changing
  // approach, starts a fresh streak rather than tripping on every call.
  loopGuardStreak = 0;
  loopGuardLastSignature = "";
  return {
    block: true,
    reason:
      `gc loop guard: ${toolName} was called with identical arguments ` +
      `${LOOP_GUARD_MAX} times in a row. This call is blocked. The repetition ` +
      `is not producing new information — change approach: read a different ` +
      `input, narrow the query, use a different tool, or report the blocker ` +
      `and stop rather than repeating the same call.`,
  };
}

function run(args, cwd, extraEnv = {}) {
  try {
    return execFileSync(GC_BIN, args, {
      cwd: cwd || process.cwd(),
      encoding: "utf-8",
      timeout: 30000,
      stdio: ["ignore", "pipe", "inherit"],
      env: {
        ...process.env,
        ...extraEnv,
      },
    }).trim();
  } catch (err) {
    logRunFailure(args, cwd, err);
    return "";
  }
}

function logRunFailure(args, cwd, err) {
  try {
    const detail =
      (err && (err.code || err.signal || err.message)) || "unknown error";
    console.error(
      "gc-hooks run:",
      `gc ${args.join(" ")}`,
      "cwd",
      cwd || process.cwd(),
      "failed:",
      detail,
    );
  } catch {
    // Keep Pi hooks non-fatal even if stderr is unavailable.
  }
}

function safeSessionID(sessionID) {
  // Keep this filename contract in sync with safePiSessionID in
  // internal/sessionlog/pi_reader.go.
  return String(sessionID || "").replace(/[^A-Za-z0-9_.-]/g, "_");
}

function mirrorTempPath(dst) {
  mirrorTempCounter += 1;
  return `${dst}.tmp.${process.pid}.${Date.now()}.${mirrorTempCounter}`;
}

function sessionManagerHeader(manager, cwd) {
  try {
    const header = manager.getHeader && manager.getHeader();
    if (header && typeof header === "object") {
      return { ...header, cwd: header.cwd || cwd };
    }
  } catch {
    // Continue to the fallback header below.
  }
  return {
    type: "session",
    version: 3,
    id: manager.getSessionId && manager.getSessionId(),
    timestamp: new Date().toISOString(),
    cwd,
  };
}

function providerSessionEnv(ctx) {
  const sessionID = ctx?.sessionManager?.getSessionId?.() || "";
  const env = { GC_PROVIDER_SESSION_ID_REQUIRED: "pi" };
  if (!sessionID) {
    return env;
  }
  env.GC_PROVIDER_SESSION_ID = String(sessionID);
  return env;
}

// gc identifies a managed hook invocation by GC_MANAGED_SESSION_HOOK and
// routes on GC_HOOK_EVENT_NAME, exactly as the claude settings.json hook does.
// Without both, `gc prime --hook` cannot tell that gc already delivered the
// startup prompt inline and re-emits the entire prompt on top of it.
function hookEnv(ctx, eventName) {
  return {
    ...providerSessionEnv(ctx),
    GC_MANAGED_SESSION_HOOK: "1",
    GC_HOOK_EVENT_NAME: eventName,
  };
}

function mirrorTranscript(ctx) {
  const exportDir = process.env.GC_PI_TRANSCRIPT_DIR || "";
  const manager = ctx && ctx.sessionManager;
  if (!exportDir || !manager) {
    return;
  }
  let tmp = "";
  try {
    const cwd = (manager.getCwd && manager.getCwd()) || ctx.cwd || process.cwd();
    const sessionID = safeSessionID(manager.getSessionId && manager.getSessionId());
    if (!sessionID) {
      return;
    }
    fs.mkdirSync(exportDir, { recursive: true });
    const dst = path.join(exportDir, `${sessionID}.jsonl`);
    tmp = mirrorTempPath(dst);
    const sessionFile = manager.getSessionFile && manager.getSessionFile();
    if (sessionFile && fs.existsSync(sessionFile)) {
      fs.copyFileSync(sessionFile, tmp);
      fs.renameSync(tmp, dst);
      return;
    }
    const header = sessionManagerHeader(manager, cwd);
    const entries = manager.getEntries ? manager.getEntries() : [];
    const lines = [header, ...entries].map((entry) => JSON.stringify(entry));
    fs.writeFileSync(tmp, `${lines.join("\n")}\n`, "utf8");
    fs.renameSync(tmp, dst);
  } catch (err) {
    if (tmp) {
      try {
        fs.rmSync(tmp, { force: true });
      } catch {
        // Keep the original mirror error as the useful diagnostic.
      }
    }
    try {
      console.error(
        "gc-hooks mirrorTranscript:",
        err && err.message ? err.message : String(err),
      );
    } catch {
      // Keep Pi hooks non-fatal even if stderr is unavailable.
    }
  }
}

function appendSystemPrompt(systemPrompt, additions) {
  const extras = additions.filter(Boolean);
  if (extras.length === 0) {
    return systemPrompt;
  }
  return [systemPrompt, ...extras].filter(Boolean).join("\n\n");
}

module.exports = function gascityPiExtension(pi) {
  pi.on("session_start", (_event, ctx) => {
    pendingPrimeContext = run(["prime", "--hook"], ctx.cwd, hookEnv(ctx, "SessionStart"));
    mirrorTranscript(ctx);
  });

  pi.on("session_compact", (_event, ctx) => {
    run(["prime", "--hook"], ctx.cwd, hookEnv(ctx, "PreCompact"));
    run(["handoff", "--auto", "context cycle"], ctx.cwd);
    mirrorTranscript(ctx);
  });

  pi.on("before_agent_start", (event, ctx) => {
    const prime = pendingPrimeContext;
    pendingPrimeContext = "";
    const work = run(["hook", "--inject"], ctx.cwd);
    const nudges = run(["nudge", "drain", "--inject"], ctx.cwd);
    const mail = run(["mail", "check", "--inject"], ctx.cwd);
    const claim = preModelClaimEnabled ? preModelClaim(ctx.cwd) : "";
    const systemPrompt = appendSystemPrompt(event.systemPrompt, [prime, work, claim, nudges, mail]);
    if (systemPrompt !== event.systemPrompt) {
      return { systemPrompt };
    }
  });

  pi.on("tool_call", (event) => {
    return checkLoopGuard(event.toolName, event.input);
  });

  pi.on("message_end", (_event, ctx) => {
    mirrorTranscript(ctx);
  });

  pi.on("agent_end", (_event, ctx) => {
    mirrorTranscript(ctx);
  });

  pi.on("session_shutdown", (_event, ctx) => {
    mirrorTranscript(ctx);
  });
};

// Exported for tests: drive checkLoopGuard directly and reset its streak
// between cases without loading a fresh module instance.
module.exports._loopGuard = {
  check: checkLoopGuard,
  reset() {
    loopGuardLastSignature = "";
    loopGuardStreak = 0;
  },
  max: LOOP_GUARD_MAX,
};

// Exported for tests: drive preModelClaimBlock directly without executing gc.
module.exports._preModelClaim = {
  block: preModelClaimBlock,
};
