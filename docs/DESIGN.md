# Design notes

## What is being scheduled

A **time-triggered gate schedule** for a switched Ethernet carrying periodic
control flows alongside background traffic. Each switch egress port has two
usable queues:

* **queue 0** — time-triggered control frames,
* **queue 1** — background traffic (video, reports, bulk data).

The schedule is a single table that repeats every hyper-period `H`, the least
common multiple of all flow periods. For every port the table says, for every
instant in `[0,H)`, whether queue 0 and queue 1 are open. When queue 0 is open
only the control frame reserved for that slot may transmit; when it is closed
the port can serve background traffic.

## Timing model (all integer nanoseconds)

Path of a flow: `talker -> S0 -> S1 -> ... -> Sk -> listener`.

* `tx(l)` = ceil((frame_bits + overhead(l)) * 1e9 / bps(l)) — serialisation.
* A switch is **store-and-forward**: it starts its egress transmission only
  after the frame has been fully received (`tx` of the incoming link), the
  link propagation delay has elapsed, and `ProcessNs` of switching latency has
  passed.
* `base_i` = earliest instant stage `i` can start, measured from the talker's
  release of the frame. It is the real cumulative serialisation + propagation
  + processing along the path.
* The talker releases cycle `k` at `OffsetNs + k*PeriodNs`.
* Stage `i` starts at `OffsetNs + k*PeriodNs + RelStart_i` where
  `RelStart_i >= base_i` and `RelStart_i >= RelStart_{i-1} + (base_i - base_{i-1})`.
  The slack `w_i = RelStart_i - base_i` is **non-decreasing**: holding a frame
  at one switch delays everything after it and cannot be undone.
* Arrival at the listener = `RelStart_last + tx_last + final_prop`.
* End-to-end latency = `MinLatency + w_last`, identical in every cycle, so
  **jitter is exactly zero** by construction.

## Discretisation

Gate events are quantised to a scenario-wide `TickNs` (a real property of GCL
hardware, and what makes exhaustive verification finite):

* `OffsetNs` and every `RelStart_i` are multiples of `TickNs`.
* `PadNs`, `BgGuardNs`, `TxSlotNs` are each rounded **up** to a multiple of
  `TickNs`, so reserved intervals have grid-aligned edges.
* The real transmission is still the real `tx`; it lies inside the rounded
  reservation.

## Reservations and the two guards

A stage's reservation on its egress port is

```
[ start - PadNs - BgGuardNs ,  start + TxSlotNs + PadNs )
```

* **`PadNs`** is the clock-skew margin. Switch clocks differ by up to
  `MaxSkewNs`; a frame crossing switches `0..i` can be displaced by
  `GuardNs + sum(skew_0..skew_i)`. Padding every reservation by that amount on
  both sides guarantees the *nominal* times still hold under skew, and the
  unions of reservations stay disjoint.
* **`BgGuardNs`** is the background guard. Ethernet transmission is
  non-preemptible: a background frame already on the wire when the control
  window opens would collide. The background gate is closed
  `BgGuardNs = tx(BackdropBits)` before each control reservation begins, so the
  last possible background frame is off the wire exactly when the control frame
  starts. This is requirement 3.

Reservations of different frames on one physical egress port are never
overlapping; that is requirement 2 (and it is stricter than "frames do not
overlap" because it also separates the skew margins).

Requirement 6 (contiguous background time) is an objective: among feasible
placements the solver minimises the number of background gaps and maximises the
largest gap.

## Feasibility search

Placement of one flow = `(OffsetNs, RelStart_0..RelStart_last)` on the tick
grid. Given a fixed offset, the **greedy earliest** per stage (respecting the
non-decreasing wait rule) is optimal for meeting the deadline, because the
minimal feasible wait at each stage is monotone in the previous one.

The solver:

1. Places flows most-constrained-first.
2. Candidate offsets are the critical boundaries: each stage's reservation is
   aligned to end exactly where an existing reservation starts, or start
   exactly where one ends, plus phase 0 and the flow's configured phase.
3. For each candidate offset, runs the greedy stage chain across all cycles in
   `H` at once (the calendar repeats, so all cycles must fit simultaneously).
4. Scores candidates by fragmentation of the affected ports, then latency.
5. If no candidate works, falls back to a dense grid sweep of the phase, then
   (for small instances) to a complete DFS.

## Incremental updates (requirement 7)

`Update` takes the previous result and a single add/delete/modify change.

* **Delete** drops the flow's reservations; nothing else moves, always.
* **Add** (default) pins every existing flow at its current offset and waits and
  places only the new flow into the remaining gaps. If it fits, nothing else
  moves. If it does not, the add is refused (`Undone`) and the table is left
  untouched.
* **Add with `AllowMinMove`** additionally searches for the smallest set of
  contending flows (up to 4, chosen from the flows sharing a port with the new
  one) whose re-placement makes room. It re-places the new flow first, then the
  evicted ones, and reports every flow whose instant changed. This is a
  bounded, deterministic search over victim subsets, so the number of flows
  disturbed is minimised and explicit.
* **Modify** is delete-then-add under the same rules; only the changed flow (and,
  with `AllowMinMove`, the minimal victims) may move.

The viewer exposes both the strict and min-move behaviour and shows the change
report, including the exact offsets that moved.

## Verification

* **Brute force** (`internal/verify`): an independent exhaustive search over
  every tick-aligned send time and every tick-aligned per-hop start, with DFS
  and pruning, after normalising the global phase (feasibility is
  translation-invariant). It re-derives the whole model from the scenario and
  shares no code with the solver. Its feasible/infeasible verdict must match the
  solver's on the seeded corpus.
* **Packet simulator** (`internal/sim`): discrete-event, one frame at a time,
  respecting gates, store-and-forward and the background queue. Runs hundreds to
  thousands of cycles. Every control frame's per-hop departure and final
  arrival must equal the table exactly, and every arrival must be before its
  deadline. A negative-control test corrupts a table and confirms the simulator
  rejects it.
* **Table checker** (`internal/verify.CheckTable`): a third independent
  re-derivation of the hard constraints from the raw scenario, used in tests
  and shown as the viewer's "table verified" badge.
