# tassched — time-triggered gate schedules for switched Ethernet

A Go tool that computes a repeating **gate-control timetable** for periodic
control flows sharing an Ethernet with background traffic, plus an interactive
web viewer that draws, per egress port, which queue is open when.

The motivating setting is a desalination plant: high-pressure pumps, valves and
flow meters hang off one switched network alongside video and report traffic.
A control command that arrives a few milliseconds late can make a pump
over-pressure, so the control frames must have a guaranteed slot and the
background load must never sit on the wire when a control window opens.

## What it does

* **Input** — a switch topology with link rates and per-switch processing
  delay, and a set of periodic control flows (period, frame length, deadline,
  route, clock-skew bounds, gate granularity).
* **Output** — a table that repeats every hyper-period (the LCM of the flow
  periods) saying, for every physical egress port and every instant, which
  queue is open. Each control frame's per-hop send time is fixed, so every
  cycle arrives at exactly the same instant (zero jitter) and before its
  deadline.
* **Guarantees enforced by construction**
  * every control flow meets its deadline every cycle,
  * control reservations on one port never overlap — not even their clock-skew
    margins,
  * a background frame is never on the wire when a control window opens (a
    leading guard of one maximum background frame),
  * flows with different periods share one unified table,
  * configurable clock-skew margin, visible as a bandwidth cost in the viewer.
* **Objective** — among feasible placements, keep the background queue's free
  time in as few, as large contiguous blocks as possible.
* **Incremental editing** — adding or deleting a flow leaves every other flow's
  instant untouched; if a new flow cannot fit without moving others, the edit
  is refused and the table unchanged.

## Quick start

```sh
go build ./cmd/tassched

# Interactive viewer with a catalogue of demo scenarios
./tassched serve -addr :8080
# then open http://localhost:8080

# Solve one scenario, print the timetable and run the packet simulator
./tassched solve -profile medium -seed 3 -sim 1000

# Regenerate a scenario from a seed as JSON
./tassched gen -seed 3 -profile industrial -out scenario.json

# Full acceptance sweep: exhaustive cross-check + 1000-cycle simulation
./tassched verify -seeds 200 -profile brute -sim-cycles 1000
```

The viewer shows, for every egress port, the gate timeline of one
hyper-period (control window, background guard, clock-skew margin, background
window), the per-flow hop timing with deadline markers, the flows' deadlines
and latencies, per-port reservation breakdown, and — after pressing **Run
simulator** — the measured latency and jitter of every control flow over
thousands of packet-level cycles.

## The web page

`GET /` serves a single-page viewer. It reads three JSON endpoints:

| endpoint | method | purpose |
|---|---|---|
| `/api/catalog` | GET | the list of built-in demo scenarios |
| `/api/scenario?index=N` | GET | solve scenario N and return the full payload |
| `/api/simulate` | POST `{index,cycles,skew}` | simulate the table and return measured results |
| `/api/edit` | POST `{index,op,flow,template}` | incrementally add or delete a flow |

Deep links: `/?index=4&sim=1&cycles=500&skew=1` loads a scenario, runs the
simulator for 500 cycles under worst-case clock skew, and renders the result.

## Acceptance verification

Two independent checkers, neither sharing the solver's search:

1. **Exhaustive (brute force) check** — `internal/verify`. For small instances
   it enumerates every grid-aligned offset and every grid-aligned per-stage
   start (with the global phase normalised, which cannot change feasibility),
   pruning only on genuine collisions. Its feasible/infeasible verdict must
   agree with the solver. This proves the solver neither misses a schedule
   (false infeasible) nor invents an impossible one (false feasible).
2. **Packet simulator** — `internal/sim`. A discrete-event model of
   store-and-forward switches, per-port gates and a background queue. It runs
   the table for thousands of cycles and records every control frame's
   departure and arrival. Acceptance requires **zero** mismatches against the
   table, **zero** deadline misses, **zero** control overlaps, **zero**
   background collisions and **zero** jitter.

`internal/verify.CheckTable` is a third, independent re-derivation of the
table's hard constraints (disjointness, grid alignment, precedence, deadline)
directly from the raw scenario, used both in tests and in the viewer's
"table verified" badge.

Run everything:

```sh
go test ./...
```

## Layout

```
cmd/tassched        CLI: serve, solve, gen, verify
internal/model      topology, flows, routes, integer time arithmetic
internal/sched      plan construction, solver, calendars, incremental update
internal/sim        packet-level simulator with background traffic
internal/verify     exhaustive reference search + table checker
internal/gen        deterministic scenario generator (seeded)
internal/web        HTTP server and embedded single-page viewer
docs/DESIGN.md      the timing model, discretisation, guards and search
```

## Model summary

All times are integer nanoseconds; all rates are bits per second. A flow's
frame is store-and-forwarded switch by switch. If `base_i` is the earliest a
frame can start transmitting on hop `i` (cumulative serialisation,
propagation and processing), the table chooses a per-hop start
`base_i + w_i` with the waits `w_i` non-decreasing — the physical fact that
holding a frame at one switch delays everything after it. The end-to-end
latency is `MinLatency + w_last`, identical in every cycle.

Each reservation is widened by a **clock-skew margin** (`PadNs`, the summed
worst-case skew over the switches crossed, rounded up to the gate grid) and a
leading **background guard** (`BgGuardNs`, one maximum background frame's
transmission time). Reservations, guards included, are disjoint on every port.
See `docs/DESIGN.md` for the full derivation.
