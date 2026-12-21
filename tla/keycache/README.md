# KeyCache TLA+ Specification

Formal lock-grain model of `github.com/anyproto/any-sync/app/keycache`'s single-mutex slot state machine (`Absent`, `Loading`, `Active`, `Draining`, `TryingClose`, `Closing`, `Held`).

Every atomic action in `KeyCache.tla` corresponds to either a single `c.mu` critical section or an out-of-lock I/O step (`LoadFunc`, `Close`, `TryClose`, `Section` `fn`, active `Lease`, or `Cache.Close` timeout).

## Verified Model-Checking Results

All runs use TLC 2.19 (`tlc -workers auto -cleanup -metadir /tmp/tlc-meta-<cfg> -config <Cfg>.cfg KeyCache.tla`):

| Config | Scope | Distinct States | Depth | Result |
|---|---|---:|---:|---|
| `KeyCacheSafe.cfg` | 1 key, 2 acquirers (incl. `AcquireWith`), 1 evicter, 2 sections (`Exclusive`, `IfAbsent`), GC, `Close` | 33,595,936 | 29 | **0 errors** (all 8 safety invariants, no deadlocks) |
| `KeyCacheSafeModes.cfg` | 1 key, 1 acquirer, 1 evicter, 3 sections (`Exclusive`, `IfIdle`, `TryIfIdle`), GC, `Close` | 1,816,338 | 26 | **0 errors** |
| `KeyCacheSafe2Keys.cfg` | 2 keys, 2 acquirers, 1 section, GC, `Close` timeout isolation | 1,336,428 | 27 | **0 errors** (proves `InvHealthyClosedAtCloseFinish`) |
| `KeyCacheLive.cfg` | 1 key, 2 acquirers (incl. `AcquireWith`), 1 evicter, 2 sections (`Exclusive`, `TryIfIdle`), GC, `Close`, weak fairness | 6,080,255 | 25 | **0 errors** (8 safety invariants + `LiveAllTerminate` + `LiveAllValuesClosedAfterClose`) |

## Mutation Proofs (Bug-Injection Configs)

Each switch defaults to `FALSE`; turning one switch `TRUE` breaks its target invariant in < 1s:

| Config | Injected Defect | Violated Invariant | Counterexample Length |
|---|---|---|---:|
| `BugDeclineResurrectsOnClosed.cfg` | Declining `TryClose` restores `Active` after `Close` instead of escalating to `Close()` | `InvNoDoubleCloseAndNoLeak` | 10 states |
| `BugIgnorePinsOnEvict.cfg` | `Evict` skips `Draining` and closes an `Active` value with `pins > 0` | `InvLeasePinSafety` | 5 states |
| `BugBoolPreempted.cfg` | Single boolean `preempted` cleared by first cancelling section instead of `preempters` refcount | `InvNoWedgedSlot` | 5 states |
| `BugRevertDrainIgnored.cfg` | Cancelling `Evict` leaves `Draining` wedged instead of reverting to `Active` | `InvNoWedgedSlot` | 6 states |

## Checked Safety Invariants & Temporal Properties

- `InvSingleLiveValue`: at most one published value per key, never simultaneously with a `Section` running `fn`.
- `InvLeasePinSafety`: any value held by an active `Lease` is always `Published` with `closeCount = 0` (never closed while pinned, even across `Close` timeout).
- `InvPinCountExact`: `pins[k]` matches the exact count of active leases on `slotGen[k]`.
- `InvSectionMutualExclusion`: at most one `Section` runs `fn` per key, and only when `slotState = Held`, `heldTaken = TRUE`, and `pins = 0`.
- `InvNoFnAfterCacheCloseStart`: no `Section` enters `fn` after `Cache.Close` starts.
- `InvNoDoubleCloseAndNoLeak`: `closeCount[v] <= 1` always; after `Cache.Close` settles, all slots are `Absent` and every produced value has `closeCount = 1`.
- `InvNoWedgedSlot`: no unclaimed `Held` slot with `preempters = 0`, no `Draining` slot with `evicters = 0 /\ preempters = 0 /\ ~cacheClosed`, and exact `preempters` refcount.
- `InvHealthyClosedAtCloseFinish`: once `Cache.Close` returns, no unpinned `Active` entry remains unclosed even if an earlier busy key exhausted the close deadline.
- `LiveAllTerminate` & `LiveAllValuesClosedAfterClose`: under weak fairness, all actors terminate and every produced value is closed with all slots `Absent`.
