# Metadata lookup indexes: they failed the timing gate

**Do not run `migrate.sh` on `hq` or `cty` unless `../timing-gate` passes for the version you are about to run.**

The four functional indexes for `gc.root_bead_id` and `gc.source_bead_id` on `issues` and `wisps` (gc-snsf.248) went live on 25 December 2026 at 06:17Z and were taken out at 07:20Z. The lookup got faster and every claim got slower: claims that got work fell from 86 of 104 to 84 of 233, and the median claim went from 36 to 90 seconds.

Median times on a copy of the live store, in milliseconds:

| Path | Without | With the indexes | After the drop |
|---|---|---|---|
| Ready check of every claim | 454 | 5954 | 425 |
| `bd ready` | 1141 | 6305 | 812 |
| Whole `gc hook --claim` | 18264 | 29476 | 16565 |
| The lookup itself | 808 | 182 | 743 |

`migrate.sh` therefore refuses to run unless `GC_TIMING_GATE_PASSED=1` says that the gate passed. `rollback.sh` drops the indexes and needs no variable.
