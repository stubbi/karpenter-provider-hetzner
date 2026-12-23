# DriftSnapshot: the shared server snapshot behind drift checks

A TLA+ model of `pkg/providers/instance/snapshot.go`, the cache that serves
`GetForDrift` for `IsDrifted`, as suggested in
[stubbi/karpenter-provider-hetzner#148](https://github.com/stubbi/karpenter-provider-hetzner/issues/148):
freshness, failed refreshes and concurrent reads.

## Pins

| what | version |
|---|---|
| provider | stubbi/karpenter-provider-hetzner main `6fed675`; `snapshot.go` is byte-identical in v3.2.0 (`c9a35ae`), and neither #149 nor #150 touches it |
| Karpenter core | sigs.k8s.io/karpenter v1.15.3 |
| hcloud-go | v2.54.0 |
| TLC | `TLC2 Version 2.19 of 08 August 2024 (rev: 5a47802)`, `tla2tools.jar` sha256 `936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88` |
| Java | `eclipse-temurin@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b` (21.0.13.1) |

`run.sh` uses that image digest. The jar is read from `~/.cache/tla-tools/tla2tools.jar`
(`TLA_TOOLS_DIR` to change); check its sha256 before running.

## What is modelled

One `serverSnapshot` (snap = `snapshot.go`, line numbers at `6fed675`):

- its state (snap:46-73): the listed IDs, `fetchedAt` (as an age), `valid`,
  `failures`, `retryAt` (as time left), the refresh in flight, the generation
  (as "started in the current generation" per lookup), `lookups` (in flight or
  finished), `lookupFailures` (count and retry deadline);
- `Get` (snap:113-145) and `ensureFresh` (194-229) for two concurrent
  callers, each step that holds the lock as one atomic step: use a fresh copy,
  serve a stale copy younger than `MaxAge` before `retryAt` or fail, start or join
  the refresh, wait, re-check the copy after a failed refresh, serve a listed
  server, reuse a finished lookup of this generation, join one in flight, refuse
  one that backs off, or start one;
- a caller's own cancellation while it waits (snap:141, 220); the refresh and the
  lookup it started run on (`WithoutCancel`, 156, 213);
- the refresh goroutine (243-287) and the lookup goroutines (160-189): the request
  reaches hcloud at some instant, then completes, or fails (outage, 429, 5xx,
  timeout) and backs off (`backoffFor`, 290-296);
- hcloud: servers created and deleted, API outages.

Not modelled: the server contents beyond existence (an answer is "hcloud as it was
at instant t"; contents follow), `IsDrifted`'s comparisons, `ParseProviderID`,
the per-request context deadlines other than `refreshTimeout`, the map entries'
memory (bounded by #131; see the abstraction below).

The launch model behind #145-#147 (`HetznerLaunch.tla`) is not part of this
directory; it lives with its pins, bounds and assumptions in
[gecube/karpenter-hetzner-tla](https://github.com/gecube/karpenter-hetzner-tla).

## Time

Time is an integer tick; every timestamp is kept as an age or a time left, and ages
saturate one above the largest bound a property compares with, so the state space
is finite while time runs forever.

| constant | code | model |
|---|---|---|
| `BMin` (`snapshotBackoffMin`) | 5 s | 1 |
| `TTL` (`DefaultSnapshotTTL`) | 60 s | 2 |
| `RT` (`refreshTimeout(TTL)` = max(TTL, 30 s)) | 60 s | 2 |
| `BMax` (`snapshotBackoffMax`) | 300 s | 4 |
| `MaxAge` (`snapshotMaxAge`) | 600 s | 6 |
| `Idle` (`lookupFailureIdle`) | 1800 s | 8 (unused, see below) |

The scaling is not proportional; it keeps the code's order
`BMin < TTL <= RT < BMax < MaxAge < Idle` (an `ASSUME` in the module) and the
doubling of the backoff (1, 2, 4 here; 5 s … 300 s in the code). The freshness
bounds below are stated in the constants, and the argument for them does not
depend on their values (see Results).

## Assumptions

- **List visibility.** A label-selector list shows hcloud's state as of up to `Lag`
  ticks before the request reaches hcloud (`Lag = 1`): a new server may be missing,
  a deleted one may still be listed. hcloud does not document list consistency;
  `Lag` is a parameter, and the freshness bound grows by it.
- **GET by ID is read-your-writes**: it shows the server as it is when the request
  arrives.
- **Local work takes no time.** Steps between the snapshot's critical sections
  (returning from `ensureFresh` into `Get`, waking from a channel) happen without a
  tick in between. Requests and waits take time.
- **Request duration.** A request in flight completes or fails within `RT` ticks
  (`refreshTimeout`). While the API is healthy it is answered within `RT`; an
  unhealthy API (outage, rate limit, slowness past the timeout) fails it.
- **Bounded faults per behaviour**: `MaxDowns` outages (the API comes back), at
  most `MaxCancels` caller cancellations, each server created at most once and
  deleted at most once.
- **Servers asked about**: two IDs, one existing from the start, one created later;
  a drift check asks only about a server that has been created (it has a provider
  ID).
- **Abstraction of failure-record cleanup.** On a successful refresh the code drops
  a lookup failure record whose retry deadline passed `lookupFailureIdle` ago
  (snap:279-283). The model may drop any record whose deadline has passed. That
  includes the code's behaviour, so the safety results carry over; `Idle` drops out
  of the state.
- **Fairness (liveness only)**: strong fairness of time; weak fairness of every
  goroutine step (refresh and lookup observe/complete/fail), of the API coming back,
  and of every caller step (start, re-check, get). Outages, cancellations, server
  creates and deletes are not fair: they may or may not happen.
- **No Zeno runs (liveness only).** With `LiveMode = TRUE` a caller starts at most
  one check per tick. Without it, two callers can start checks forever while one of
  them is always between critical sections, so time never passes; TLC finds that
  loop, and it says nothing about the code. Safety runs keep `LiveMode = FALSE`
  (checks unrestricted).

## Properties

| property | kind | meaning |
|---|---|---|
| `Fresh` | invariant | every server or "not found" answer reflects hcloud as it was at most `FreshBound` ticks earlier |
| `Healthy` | invariant | while no request has failed, at most `HealthyBound` ticks earlier |
| `NotFoundOnlyFromGet` | invariant | "not found" comes only from a GET that saw the server absent, never from a failed, lagging or empty list |
| `NoAnswerPastMaxAge` | invariant | nothing is served from the snapshot (or a finished lookup kept in it) when there is no snapshot or it is `MaxAge` old |
| `NoStaleLookupReuse` | invariant | a finished lookup kept for reuse started after the latest successful refresh |
| `OneList`, `OneGetPerID` | invariant | at most one list in flight; at most one GET per ID in flight |
| `SnapshotOnlyFromSuccess` | action | a valid snapshot is never lost; only a successful list changes it |
| `RequestsOnlyWhenDue` | action | no list while the copy is fresh or before `retryAt`; no GET for a listed ID or before its retry deadline |
| `WaitersReturn` | liveness | every waiting check returns, whatever other callers do (a cancelled first caller does not stall the others) |
| `EventuallyFresh` | liveness | once outages are over, checks keep getting answers within `HealthyBound` |

## Run

From this directory, with Docker and `tla2tools.jar` (pinned above) in
`~/.cache/tla-tools`:

```sh
./run.sh cfg/safety.cfg          # every safety property: two callers, one outage, one cancel (~7 min)
./run.sh cfg/tight-fresh.cfg     # FreshBound one tick lower: must be violated
./run.sh cfg/tight-healthy.cfg   # HealthyBound one tick lower: must be violated
./run.sh cfg/liveness.cfg        # WaitersReturn, EventuallyFresh (~4 min)
python3 trace.py tight-fresh     # a counterexample, one step per line
```

`WORKERS` (default 4) sets TLC's workers; output goes to `out/NAME.txt`.

Each config declares its result in one `\* expect: exit STATUS, LINE` line: the
exit status TLC must return (0 when nothing is violated, 12 when an invariant is)
and a line it must print. `run.sh` exits 0 only when both match. So a `tight-*`
run passes only on its declared violation, and a Docker or Java failure, a parse
error or a different verdict fails every run.

## Results

TLC 2.19 with 4 workers on an Apple M4 Pro; times are wall clock. Constants for
every config: `TTL = RT = 2`, `BMin = 1`, `BMax = 4`, `FCap = 3`, `MaxAge = 6`,
`Idle = 8`, `Lag = 1`, servers `{s1, s2}` with `s1` existing from the start
(liveness: `{s1}` only).

| config | callers | outages / cancels | checks | verdict | distinct states | time |
|---|---|---|---|---|---|---|
| `safety` | 2 | 1 / 1 | every invariant and action property | holds | 25,253,779 | 7 min 20 s |
| `tight-fresh` | 2 | 1 / 0 | `Fresh` one tick tighter (7) | violated, 18 steps | | 8 s |
| `tight-healthy` | 2 | 0 / 0 | `Healthy` one tick tighter (3) | violated, 11 steps | | 1 s |
| `liveness` | 2 (one server) | 1 / 1 | `WaitersReturn`, `EventuallyFresh` | holds | 528,787 | 3 min 37 s |

What this says about the code:

- **Freshness.** A drift check is served hcloud's state from at most
  `MaxAge + RT + Lag` earlier (10 min + 1 min + list lag in the code), and from at
  most `TTL + RT + Lag` earlier (2 min + list lag) while no request has failed. Both
  bounds are attained. `snapshotMaxAge` (and the CHANGELOG's "at most 10 min") counts
  from `fetchedAt`, which is when the list *completed*; the list may have seen hcloud
  up to `refreshTimeout` before that. A Go test with the package's fakes and fake
  clock shows it on the code: a copy served 9m59s after `fetchedAt` shows the server
  as it was 10m58s earlier
  ([snapshot_bound_test.go](https://github.com/gecube/karpenter-hetzner-tla/blob/main/snapshot/go/snapshot_bound_test.go)).
  This is a documentation point, not a defect; the comments on `DefaultSnapshotTTL`
  and `snapshotMaxAge` now say so.
  The argument does not depend on the scaled values: an answer from the copy is
  `fetchedAge + (completion - observation) + lag` old, with `fetchedAge < TTL` on the
  fresh path and `< MaxAge` on the stale path, `completion - observation <= RT`, and
  `lag <= Lag`; an answer from a lookup is at most `RT` old when waited for, and when
  reused it started after the copy was installed, so it is younger than the copy.
- **Failed refreshes.** A failure never replaces or drops a valid copy, nothing is
  served from the copy once it is `MaxAge` old (or before the first successful list),
  and "not found" only comes from a live GET that saw the server absent, never from
  a failed, lagging or empty list.
- **Request budget.** At most one list is in flight and at most one GET per ID; no
  list is made while the copy is fresh or before `retryAt`, and no GET for a listed
  ID or before its retry deadline. A finished lookup is reused only within the
  generation it started in.
- **Concurrent reads.** Every waiting check returns, whoever else cancels, and once
  outages end checks keep getting answers within `TTL + RT + Lag`.

No defect was found.

The `tight-fresh` counterexample: the first list reaches hcloud and its response
takes `RT`, so the copy is installed with `fetchedAge = 0` showing hcloud as it was
`RT + Lag` earlier. Later a refresh starts, the API goes down, the refresh fails,
and a check inside the backoff is served the copy at `fetchedAge = MaxAge - 1`:
hcloud's state `MaxAge - 1 + RT + Lag` earlier.

### Non-vacuity

Each property group was checked against a mutant of the model, and each mutant is
caught:

| mutant | caught by |
|---|---|
| a stale copy is served at any age (no `MaxAge` check in `ensureFresh`/`staleErrLocked`) | `NoAnswerPastMaxAge` (4 s) |
| a lookup that started before a refresh is kept for reuse after it (no generation check) | `NoStaleLookupReuse` (1 s) |
| a refresh never succeeds again after a failure | `EventuallyFresh` (3 s) |

### Not checked here

- Three concurrent callers (two outages, one cancel): stopped at 19 M distinct
  states with the queue still growing. Two callers already cover starting, joining
  and cancelling a shared refresh or lookup; a third adds interleavings of the same
  steps.
- Two outages per behaviour with two callers: stopped at 30 M distinct states, queue
  at 3.9 M and growing. One long outage already reaches every backoff level
  (failures saturate at `FCap`).
- Both stopped runs used the model before its last two edits (normalising idle
  callers and the liveness-only rate limit); neither had found a violation.

## Limits

- Two concurrent callers, two servers (liveness: one), one outage and one cancel per
  behaviour; larger runs were stopped unfinished (see "Not checked here").
- Time is scaled (see Time); the bounds are argued symbolically above and checked
  at the scaled values.
- The failure-record cleanup is over-approximated, so the model says nothing about
  how many records are retained (that is #131's test, `TestGetForDrift_LookupFailuresBoundedUnderChurn`).
- `Lag` and read-your-writes GET are assumptions about hcloud, not facts.
- The model checks the snapshot alone; what `IsDrifted` and core do with a stale
  answer is outside it.
