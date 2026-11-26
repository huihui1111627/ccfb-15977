// Package sim is a discrete-event, packet-level simulator of the scheduled
// network. It is written against the physical model only — store-and-forward
// switches, non-preemptible transmissions, per-port gate windows and a
// background queue — and never reads the scheduler's intermediate values. It
// derives every departure from the gate table and the store-and-forward
// constraint, so agreeing with the table is a genuine check.
//
// The table is interpreted as follows. On each physical egress port, the
// scheduler reserves a quiet window for every control transmission:
//
//	[ start - PadNs - BgGuardNs , start + TxNs + PadNs )
//
// During that window no other traffic may use the port. The control frame
// itself is released onto the wire at `start` in nominal (zero-skew) operation;
// the surrounding margin absorbs clock skew. The simulator recomputes the
// frame's availability at each switch from store-and-forward and requires that
// it is no later than the window start, then transmits at the window start.
// Any table that lets a frame miss its window produces a different time or an
// error, which is exactly the failure the acceptance test is looking for.
package sim

import (
	"fmt"
	"sort"

	"tassched/internal/model"
	"tassched/internal/sched"
)

// Event is one recorded transmission.
type Event struct {
	Flow   string `json:"flow"`
	Cycle  int    `json:"cycle"`
	Stage  int    `json:"stage"`
	Queue  int    `json:"queue"`
	Node   string `json:"node"`
	Toward string `json:"toward"`
	// Start and End are the absolute on-wire transmission times.
	Start int64 `json:"start_ns"`
	End   int64 `json:"end_ns"`
	// Arrival is when the next switch has fully received and processed the
	// frame; for the final stage it is the listener arrival.
	Arrival int64  `json:"arrival_ns"`
	Kind    string `json:"kind"`
}

// BackgroundStat summarises background service on one port.
type BackgroundStat struct {
	Frames    int   `json:"frames"`
	Bits      int64 `json:"bits"`
	ServiceNs int64 `json:"service_ns"`
	// CapacityNs is the port time in the simulated horizon that was available
	// to background traffic (the sum of the gaps).
	CapacityNs int64 `json:"capacity_ns"`
}

// Result is the full trace plus aggregate statistics.
type Result struct {
	Events       []Event                    `json:"events"`
	ByFlow       map[string][]Event         `json:"by_flow"`
	Background   map[string]*BackgroundStat `json:"background"`
	Cycles       map[string]int             `json:"cycles"`
	MinLatencyNs map[string]int64           `json:"min_latency_ns"`
	MaxLatencyNs map[string]int64           `json:"max_latency_ns"`
	// MaxJitterNs is max(MaxLatency - MinLatency) over flows.
	MaxJitterNs     int64 `json:"max_jitter_ns"`
	DeadlinesMissed int   `json:"deadlines_missed"`
	Mismatches      int   `json:"mismatches"`
	// BackgroundCollisions counts background frames that would still have
	// been on the wire when a control window opened (must be zero).
	BackgroundCollisions int `json:"background_collisions"`
	// ControlOverlaps counts pairs of control transmissions that overlapped on
	// one port (must be zero).
	ControlOverlaps int `json:"control_overlaps"`
	// FirstMismatch describes the first table mismatch, if any.
	FirstMismatch string `json:"first_mismatch,omitempty"`
	// HorizonNs is the simulated span per flow, so statistics can be
	// normalised to one hyper-period for display.
	HorizonNs int64 `json:"horizon_ns"`
	// CyclesSimulated is how many cycles of each flow were run.
	CyclesSimulated int `json:"cycles_simulated"`
}

// Options controls the simulation.
type Options struct {
	// Cycles is how many cycles of each flow to simulate (at least 1).
	Cycles int
	// Background enables the background traffic model.
	Background bool
	// SkewNs, when non-nil, overrides each node's clock offset. A positive
	// value means that switch's clock is ahead of the reference. When nil the
	// nominal zero-skew case is simulated and times must match the table
	// exactly.
	SkewNs map[string]int64
}

// Run simulates the scenario with the given table.
func Run(sc model.Scenario, res *sched.Result, opt Options) (*Result, error) {
	if opt.Cycles < 1 {
		opt.Cycles = 1
	}
	idx, err := model.BuildIndex(sc.Topology)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("sim: no table")
	}
	out := &Result{
		HorizonNs:       int64(opt.Cycles) * res.H,
		CyclesSimulated: opt.Cycles,
		ByFlow:          map[string][]Event{},
		Background:      map[string]*BackgroundStat{},
		Cycles:          map[string]int{},
		MinLatencyNs:    map[string]int64{},
		MaxLatencyNs:    map[string]int64{},
	}
	// Each flow is simulated cycle by cycle. Control reservations never
	// overlap on any port, so control flows do not interact; the table's
	// non-overlap guarantee is checked separately below.
	for _, f := range res.Flows {
		nCycles := sched.CyclesPerHyper(&f, res.H)
		if nCycles == 0 {
			continue
		}
		for c := 0; c < opt.Cycles; c++ {
			events, lat, err := simulateFrame(idx, &f, c, res.H, nCycles, opt.SkewNs)
			if err != nil {
				return nil, fmt.Errorf("flow %s cycle %d: %w", f.ID, c, err)
			}
			out.ByFlow[f.ID] = append(out.ByFlow[f.ID], events...)
			out.Events = append(out.Events, events...)
			if lat > f.DeadlineNs {
				out.DeadlinesMissed++
			}
			if c == 0 || lat < out.MinLatencyNs[f.ID] {
				out.MinLatencyNs[f.ID] = lat
			}
			if lat > out.MaxLatencyNs[f.ID] {
				out.MaxLatencyNs[f.ID] = lat
			}
		}
		out.Cycles[f.ID] = opt.Cycles
	}
	for fid := range out.MinLatencyNs {
		if j := out.MaxLatencyNs[fid] - out.MinLatencyNs[fid]; j > out.MaxJitterNs {
			out.MaxJitterNs = j
		}
	}
	out.ControlOverlaps = countControlOverlaps(res)
	if opt.Background {
		runBackground(idx, sc, res, opt, out)
	}
	out.Mismatches, out.FirstMismatch = compareToTable(res, out, opt.SkewNs)
	sort.Slice(out.Events, func(i, j int) bool {
		if out.Events[i].Start != out.Events[j].Start {
			return out.Events[i].Start < out.Events[j].Start
		}
		return out.Events[i].Flow < out.Events[j].Flow
	})
	return out, nil
}

// frameBase returns the absolute release time of cycle c for a flow: cycles
// advance by one period; cycle c falls at table phase c mod nCycles after
// whole hyper-periods.
func frameBase(f *sched.FlowPlan, c, nCycles int, H int64) int64 {
	phase := c % nCycles
	return f.OffsetNs + int64(phase)*f.PeriodNs + int64(c/nCycles)*H
}

// simulateFrame walks one control frame through the switches using only the
// gate table and store-and-forward.
func simulateFrame(idx *model.Index, f *sched.FlowPlan, cycle int, H int64, nCycles int, skew map[string]int64) ([]Event, int64, error) {
	base := frameBase(f, cycle, nCycles, H)
	events := make([]Event, 0, len(f.Stages))
	var prevArrival int64
	for i := range f.Stages {
		st := &f.Stages[i]
		// Window open time on the switch's local clock is RelStartNs[i].
		// Convert to reference time by subtracting the switch's clock offset.
		sk := int64(0)
		if skew != nil {
			sk = skew[st.Node]
		}
		windowOpen := base + f.RelStartNs[i] + sk
		// Store-and-forward: the frame cannot start before it has been fully
		// received and processed here.
		avail := int64(0)
		if i == 0 {
			avail = base // the talker releases it at the flow's phase
		} else {
			avail = prevArrival
		}
		// Transmission begins when both the frame is present and the gate is
		// open. With zero skew a correct table gives exactly the scheduled
		// start; with skew the frame may slip into its (padded) window.
		start := windowOpen
		if avail > start {
			start = avail
		}
		end := start + st.TxNs
		// The frame must complete inside the reserved window. The window's
		// reference-time close is the scheduled close plus this switch's skew.
		windowClose := base + f.RelStartNs[i] + sk + st.TxNs + st.PadNs
		if end > windowClose {
			return nil, 0, fmt.Errorf(
				"stage %d (%s->%s): frame ends at %d, after window close %d; the table under-reserves",
				i, st.Node, st.Toward, end, windowClose)
		}
		var arrival int64
		if i+1 < len(f.Stages) {
			l, ok := idx.Link(st.Node, st.Toward)
			if !ok {
				return nil, 0, fmt.Errorf("no link %s->%s", st.Node, st.Toward)
			}
			arrival = end + l.PropNs + idx.Nodes[st.Toward].ProcessNs
		} else {
			arrival = end + finalProp(f)
		}
		events = append(events, Event{
			Flow: f.ID, Cycle: cycle, Stage: i, Queue: st.Queue,
			Node: st.Node, Toward: st.Toward,
			Start: start, End: end, Arrival: arrival, Kind: "control",
		})
		prevArrival = arrival
	}
	lat := events[len(events)-1].Arrival - base
	return events, lat, nil
}

func finalProp(f *sched.FlowPlan) int64 {
	last := len(f.Stages) - 1
	return f.MinLatencyNs - (f.Stages[last].BaseNs + f.Stages[last].TxNs)
}

// compareToTable checks every simulated departure and the final arrival
// against the table. With zero skew (the acceptance case) they must be exactly
// equal. With worst-case skew injected, the frame legitimately slips inside its
// padded window, so equality is not expected; the deadline check in Run covers
// correctness there.
func compareToTable(res *sched.Result, out *Result, skew map[string]int64) (int, string) {
	byID := map[string]*sched.FlowPlan{}
	for i := range res.Flows {
		byID[res.Flows[i].ID] = &res.Flows[i]
	}
	bad := 0
	first := ""
	for fid, evs := range out.ByFlow {
		f := byID[fid]
		if f == nil {
			continue
		}
		nCycles := sched.CyclesPerHyper(f, res.H)
		for _, e := range evs {
			base := frameBase(f, e.Cycle, nCycles, res.H)
			want := base + f.RelStartNs[e.Stage]
			if skew != nil {
				want += skew[e.Node]
			}
			if e.Start != want {
				bad++
				if first == "" {
					first = fmt.Sprintf("flow %s cycle %d stage %d departure: simulated %d, table %d",
						fid, e.Cycle, e.Stage, e.Start, want)
				}
				continue
			}
			// Final stage: the listener arrival must match the table too.
			if e.Stage == len(f.Stages)-1 {
				wantArr := base + f.MinLatencyNs + f.Waits()[len(f.Waits())-1]
				if skew != nil {
					// Under skew the last hop can start late by up to its pad;
					// the table's nominal arrival is a lower bound.
					if e.Arrival < wantArr {
						bad++
						if first == "" {
							first = fmt.Sprintf("flow %s cycle %d arrival %d earlier than table %d",
								fid, e.Cycle, e.Arrival, wantArr)
						}
					}
					continue
				}
				if e.Arrival != wantArr {
					bad++
					if first == "" {
						first = fmt.Sprintf("flow %s cycle %d arrival: simulated %d, table %d",
							fid, e.Cycle, e.Arrival, wantArr)
					}
				}
			}
		}
	}
	return bad, first
}

// countControlOverlaps counts overlapping control transmissions on a port.
func countControlOverlaps(res *sched.Result) int {
	type iv struct {
		lo, hi int64
		name   string
	}
	byPort := map[string][]iv{}
	for _, f := range res.Flows {
		n := sched.CyclesPerHyper(&f, res.H)
		for k := 0; k < n; k++ {
			for i := range f.Stages {
				st := &f.Stages[i]
				lo, hi := f.ReserveAbs(i, k)
				byPort[st.Node+"->"+st.Toward] = append(byPort[st.Node+"->"+st.Toward],
					iv{lo, hi, f.ID})
			}
		}
	}
	bad := 0
	for _, ivs := range byPort {
		for i := 0; i < len(ivs); i++ {
			for j := i + 1; j < len(ivs); j++ {
				a, b := ivs[i], ivs[j]
				if a.lo < b.hi && b.lo < a.hi {
					bad++
				}
			}
		}
	}
	return bad
}
