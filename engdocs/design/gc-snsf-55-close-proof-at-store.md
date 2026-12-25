---
title: "gc-snsf.55 — Check worker bead close proof at the owning store"
description: Design of the warn-only check that a shipped close which already carries a pull request URL points at a merged pull request.
---

Status: implemented, warn-only. [PR #8](https://github.com/Hot-x-air/gascity/pull/8)
merged the check into the fork's `main` branch on 2026-12-08. A violation is
logged and the close goes ahead. Blocking the close needs
`GC_WORK_RECORD_ENFORCE`; turning that on is a separate change that PR #8 did
not make.

The fork's `live` branch did not contain PR #8 on 2026-12-25. This page does not
say what any running `gc` does.

## Scope

The merge-state check is not a requirement for every close. It judges only a
gated bead whose outcome is `shipped` and which already has a `pr_url`.

## Problem

Overnight 2026-12-07 22:18Z to 2026-12-08 03:42Z, six beads (gc-snsf.2, .3, .4,
.8, .12, .71) were closed while their linked PRs were still open/unmerged. The
front-end Pi worker guard
(`overlays/role-worker/.pi/extensions/worker-live-guard.js`, `checkBeadClose`)
only checks that a `pr_url` or `evidence_path` is *present*. It never checks that
the PR *merged*. The close verifier at the store accepted a present-but-unmerged
`pr_url`, so the guard is early feedback, not a permission boundary.

Mayor's directive (gc-snsf.55 notes, 09:52Z): close proof must be enforced at the
store — refuse the close while the linked PR is not merged.

## Where the rule lands

ADR-0009's work-record close gate already spans the two per-bead close doors and
delegates the contract to one package:

- CLI door: `cmd/gc/work_record_gate.go` → `evaluateWorkRecordCloseGate`
  (covers `bd close` and `bd update --status=closed`).
- HTTP door: `internal/api/work_record_close_gate.go` → `gateWorkRecordClose`
  (covers `POST /v0/bead/{id}/close` and a closed-status update).
- Shared contract: `internal/workrecord.ValidateOnClose` — owns which beads are
  covered (`Gated`), what a valid record is, whether enforcement is on
  (`EnforceEnabled`, `GC_WORK_RECORD_ENFORCE`).

Before PR #8, `ValidateOnClose` checked only the typed `gc.work_outcome` plus, for
`shipped`, that `gc.work_commit` is reachable on `gc.work_branch`. It did not look
at `pr_url`. Both doors already injected the reachability predicate, so the
PR-merged clause went into the same package, injected the same way: both doors ask
one question of one bead.

Bulk/native teardown (`beads.Store.CloseAll`) is deliberately NOT a door in
ADR-0009's sense — see the package comment in `internal/workrecord/gate.go` and
`humaHandleBeadDelete` for the rationale. This design keeps that boundary: the
PR-merged clause rides the same per-bead doors, it does not gate `CloseAll`.

## Rule

`workrecord.PRMergedOnClose` (`internal/workrecord/pr_merge.go`) extends the
gated close contract with a PR-merged clause:

- If a gated bead carries a `pr_url` metadata value and its outcome is `shipped`,
  the clause reports a violation unless that pull request is merged.
- A bead without a `pr_url` is not asked for one. The clause skips it, and the
  other work-record clauses judge it as before.
- The `no-op`, `blocked` and `abandoned` outcomes are not judged.
- The probe is injected (`PRMergeProbe`), so the rule is unit-testable without
  network, mirroring how `commitReachable` is injected.

`GC_WORK_RECORD_ENFORCE` governs enforcement, so the clause shipped warn-only,
as ADR-0009 itself did.

## Unanswered probe: fails closed

A probe that cannot be answered (GitHub unreachable, `gh` unauthenticated,
rate-limited, timeout) is a violation that names the error. Under enforcement the
close is refused; in warn-only mode it is only logged. The mayor ruled for this
on 2026-12-08, matching the reachability clause.

The alternatives were to allow the close on a probe error, or to fall back to a
cached merge state. An outage exception is to be reconsidered only if warn-only
logs show probe errors.

## Not covered by PR #8

- `evidence_path` closes get no new check here; the existing verify-closes check
  still judges them.
- PR #8 did not change which caller identity a close is judged against, so it
  gives operator closes no separate treatment.

## History

The design was written before the code, on branch `gc-snsf.55` from
`origin/main` at `135ff964f`. PR #8 added tests for the clause in
`internal/workrecord/pr_merge_test.go`.
