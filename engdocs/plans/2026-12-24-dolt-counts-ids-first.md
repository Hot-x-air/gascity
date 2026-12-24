# Dolt counts ids-first implementation plan (Step 1)

**Goal:** cut Gas City Dolt load from counted list/ready queries by pinning gc's beads library and source-built bd to a Hot-x-air/beads fork carrying upstream PR #8535 (ids-first counts) on v1.4.2, without changing schema or list results.

**Architecture:** upstream merged #8535 only to main (v1.3.4 line), while releases v1.4.x lack it. Hot-x-air/beads `release/1.4.2` has the PR cherry-picked as commit `35aa1d35`, tag `v1.4.3`. GC pins it with `replace github.com/steveyegge/beads => github.com/Hot-x-air/beads v1.4.3`, keeping the existing `require` and release anchors at v1.4.0 so the pin tests stay on the 1.4 series.

**Tech Stack:** Go 1.27.5, beads, Dolt, GC fork (Hot-x-air/gascity).

**Spec:** Storm approved Step 1 and creating Hot-x-air/beads (2026-12-24), with guardrails on parity tests.

## Global Constraints

- No schema migrations (v1.4.2 schema 0074 matches v1.4.0).
- Parity checks must explicitly cover `--include-ephemeral`, beads with zero labels and dependencies (LEFT JOIN safety), and `--limit 0` vs `--limit 1` sort order.
- Machines: cachyos only. gc-deploy builds gc; bd is built from fork tag v1.4.3 and installed with a backup.

## Cross-machine dependencies

cachyos only. After merge, gc-deploy deploys gc; bd installed at `~/.local/bin/bd`.

## Review Focus

- `--limit 0` unbounded probe returns the same full result set above 200 matches.
- Wisp plane union keeps both tables without duplicates or drops.
- Zero-label/zero-dependency rows survive LEFT JOINs.
- Sort ties have deterministic ID order so `--limit 1` equals the first row of `--limit 0`.
- The replace points at the reviewed fork tag and pin tests still pass.

---

### Task 1: Backport and pin

- [x] Fork Hot-x-air/beads; branch release/1.4.2 from tag v1.4.2; cherry-pick #8535 (merge commit 5bf9bd7d); resolve three conflicts; PR #1 merged; tag v1.4.3.
- [x] Guardrail parity on a throwaway embedded-Dolt fixture: old v1.4.0 bd vs fork bd, 20 queries, 0 differences; explicit checks for --include-ephemeral, zero labels/deps, --limit 0 vs 1 order, limit 200/201 and sort id/priority.
- [x] Targeted tests on NAS: sqlbuild pass; issueops ids-first pass; domain/db single-plane pass.
- [ ] GC worktree: `replace github.com/steveyegge/beads => github.com/Hot-x-air/beads v1.4.3`; go mod tidy; pin tests pass; compile/build pass.
- [ ] Checkpoint, PR to live, review, merge; build/install bd from v1.4.3; verify gc-deploy and measure Dolt load and claim p90.
