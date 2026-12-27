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
// Every further identical call stays blocked: only a different tool call or
// different arguments reset the streak, so legitimate repetition separated by
// other work is never penalized while a stuck loop cannot resume. The streak
// also resets when a new agent run starts (before_agent_start), so a call that
// each wake repeats once is never blocked. The cap sits above the core
// graph-worker prompt's own re-check, which runs `gc hook --claim --json` up to
// four times in a row (graph-worker.md, Re-checking Before Drain).
//
// Only the model's own calls count. A call another tool made (a codemode
// script) carries parentToolCallId and is left alone: a script that polls is
// one call of the model, and a model repeating that script is still counted.
const LOOP_GUARD_MAX = 5;
// A claim that ends with drain reason "deadline" acknowledged nothing, and the
// worker prompts ask for the same claim again, with no limit
// (claim-protocol.template.md), so such a result clears the streak. The
// backslashes allow for output a script passed on inside JSON.
const CLAIM_DEADLINE = /reason\\*"\s*:\s*\\*"deadline/;
let loopGuardLastSignature = "";
let loopGuardStreak = 0;

function resetLoopGuard() {
  loopGuardLastSignature = "";
  loopGuardStreak = 0;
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
  // No reset here: the signature and streak stay at the cap, so the same call
  // keeps being blocked until the model changes the tool or its arguments.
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

function noteToolResult(event) {
  const claim = JSON.stringify(event.input ?? {}).includes("--claim");
  if (claim && (event.content || []).some((part) => CLAIM_DEADLINE.test(part.text || ""))) {
    resetLoopGuard();
  }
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
    resetLoopGuard();
    const prime = pendingPrimeContext;
    pendingPrimeContext = "";
    const work = run(["hook", "--inject"], ctx.cwd);
    const nudges = run(["nudge", "drain", "--inject"], ctx.cwd);
    const mail = run(["mail", "check", "--inject"], ctx.cwd);
    const systemPrompt = appendSystemPrompt(event.systemPrompt, [prime, work, nudges, mail]);
    if (systemPrompt !== event.systemPrompt) {
      return { systemPrompt };
    }
  });

  pi.on("tool_call", (event) => {
    if (event.parentToolCallId) {
      return undefined;
    }
    return checkLoopGuard(event.toolName, event.input);
  });

  pi.on("tool_result", (event) => {
    noteToolResult(event);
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
  reset: resetLoopGuard,
  max: LOOP_GUARD_MAX,
};
