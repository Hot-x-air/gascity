# gc-v1q4 evidence: pi startup prompt off argv + tool-call loop guard

Bead: gc-v1q4 (P1 bug). PR: https://github.com/Hot-x-air/gascity/pull/6

## Claim

City Pi sessions were launched with the whole role prompt as a command-line
argument (`pi -e .pi/extensions/gc-hooks.js` plus the full role text), so
`ps -eo args` printed ~50 KB per agent, `/proc` exposed the prompt to any
local user, long roles risked `ARG_MAX`, and one dog hit the output cap,
looped ~40 times on the same `ps` call and died.

## Fix

1. `internal/worker/builtin/profiles.go`: the `pi` profile now uses
   `PromptMode: "none"` instead of `"arg"`. `planStartupPrompt` routes a
   `none`-mode prompt through the post-start nudge, leaving `PromptSuffix`
   empty, so `buildLaunchCommand` renders just the provider command and no
   prompt bytes reach the argv line. The prompt still arrives: tmux pastes the
   nudge into the pane after the readiness wait (step 6 of the start), and
   `GC_STARTUP_PROMPT_DELIVERED` keeps `gc prime --hook` from re-emitting it.
2. `internal/bootstrap/packs/core/overlay/per-provider/pi/.pi/extensions/gc-hooks.js`:
   added a `tool_call` loop guard. From the `LOOP_GUARD_MAX`th (5) consecutive
   identical call (tool name + arguments) it blocks the call and tells the
   model to change approach. Every further identical call in that run stays
   blocked; a different call, different arguments or a new agent run
   (`before_agent_start`) reset the streak (gc-snsf.91, gc-o9x9.9). The cap
   sits above the graph-worker prompt's four identical re-check calls. The
   hook is version 11, so installed version-10 hooks are upgraded.

## Checks

| Requirement | Proof | Result |
|---|---|---|
| `ps -eo args` shows short lines for every role | `TestPiProfileDeliversStartupPromptWithoutArgv` (internal/worker/builtin/pi_prompt_delivery_test.go) pins the pi profile to `none` with no prompt flag; `TestPlanStartupPromptTruthTable` pins that `none` leaves no argv suffix | PASS |
| A fresh dog still gets its prompt | `TestPlanStartupPromptTruthTable` case "fresh none mode carries the prompt in the nudge" (cmd/gc/startup_prompt_delivery_test.go) pins that `none` mode delivers the prompt via the nudge and sets the delivered marker | PASS |
| The guard trips on a repeated call in a test | `internal/hooks/pi_loop_guard.test.mjs`, run under `go test` and Bazel in the same node run as the OpenCode suite (`TestProviderPluginNodeSuite`, internal/hooks/plugin_node_test.go): blocks at the streak cap, keeps blocking a 40-call identical run (4 run, 36 blocked), lets the graph worker's four-call re-check run, resets on a different call, different arguments or a new agent run, never throws on non-serializable input | PASS |
| Installed seats get the guard | `TestInstallPiHookUpgradesReleasedVersion10Hook` (internal/hooks/hooks_test.go) installs over the released version-10 hook (`internal/hooks/testdata/pi-gc-hooks-v10.js`) and gets the guarded version-11 hook, with a backup and an unrelated extension untouched | PASS |
| Upstream check | The launch code lives in `gastownhall/gascity` (`internal/worker/builtin/profiles.go`, `cmd/gc/prompt_delivery.go`, `internal/runtime/tmux/adapter.go`); fix opened from Storm's fork `Hot-x-air/gascity` | PR #6 |
| Worktree + PR, free-tier review | Branch `gc-v1q4-fork` off `Hot-x-air/gascity` main; PR #6 open, not self-merged | open |

## Test runs

- `go test ./internal/hooks/ ./internal/worker/builtin/` — ok
- `go test ./cmd/gc/ -run 'TestPlanStartupPrompt|StartupPrompt|PromptDeliveryBudget'` — ok
- `node --test internal/hooks/pi_loop_guard.test.mjs` — 10/10 pass (gc-snsf.91, gc-o9x9.9)

Free-tier authored: needs subscription ponytail review before merge (R24).
