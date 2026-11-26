// Package sched computes a repeating gate-control schedule for a set of
// periodic control flows over a switched Ethernet.
//
// # Physical model
//
// Every control frame is store-and-forward: a switch only starts transmitting
// once it has fully received the frame and waited ProcessNs. On every egress
// port queue 0 carries background traffic and the remaining queues carry
// time-triggered control flows. Each flow is assigned a control queue on every
// port it crosses (flows sharing a port may share a queue, since their
// reservations never overlap). The table says, for every port and every
// instant in [0,H), which queue is open. H is the least common multiple of all
// flow periods.
//
// A flow's frame may be held in a switch queue before its egress window. Let
// base_i be the earliest time, measured from the talker release, at which the
// frame can start transmitting on stage i (the sum of serialisation,
// propagation and processing along the path). A schedule chooses, for every
// stage i, a wait w_i >= 0 with w_i non-decreasing in i so that the stage
// starts at release + base_i + w_i. Waiting at one stage delays every later
// stage, which is exactly the physical constraint, and the end-to-end latency
// is MinLatency + w_last. Because the pattern is periodic with the flow's
// period, every cycle has the same latency; jitter is zero by construction.
//
// # Discretisation
//
// Gate hardware programs its events on a grid of TickNs. Offsets and waits are
// multiples of TickNs, which makes "is there a feasible table" a finite
// question and lets an exhaustive checker agree with the solver exactly.
//
// # Guards
//
//   - PadNs is the clock-skew margin: switch clocks may differ by MaxSkewNs, so
//     a frame crossing switches 0..i can shift by GuardNs + sum(skew_0..skew_i).
//     Every reservation is widened by that amount on both sides.
//   - BgGuardNs is the background guard: Ethernet transmission is not
//     preemptible, so the background queue must be closed for tx(BackdropBits)
//     before each control reservation, guaranteeing that the largest background
//     frame is off the wire when the control frame starts.
//
// Reservations on one physical egress port never overlap, counting both guards.
// The guards are the bandwidth the margin costs; the viewer reports it.
package sched

import (
	"fmt"
	"sort"

	"tassched/internal/model"
)

// StagePlan is one switch-egress transmission of a flow.
type StagePlan struct {
	Node   string `json:"node"`
	Toward string `json:"toward"`
	LinkID string `json:"link_id"`
	// Queue is the control queue assigned to the flow on this port.
	Queue int `json:"queue"`
	// TxNs is the frame serialisation time on this stage's link.
	TxNs int64 `json:"tx_ns"`
	// BaseNs is the earliest start of this stage relative to the flow's
	// talker release.
	BaseNs int64 `json:"base_ns"`
	// PadNs is the clock-skew margin (rounded up to TickNs), applied on both
	// sides of the transmission.
	PadNs int64 `json:"pad_ns"`
	// BgGuardNs is the leading-edge background guard (rounded up to TickNs).
	BgGuardNs int64 `json:"bg_guard_ns"`
}

// Port returns the physical egress port this stage uses.
func (s StagePlan) Port() model.PhysPort { return model.PhysPort{Node: s.Node, Toward: s.Toward} }

// Reserve returns the reservation [lo,hi) for a given nominal start.
func (s StagePlan) Reserve(start int64) (lo, hi int64) {
	return start - s.PadNs - s.BgGuardNs, start + s.TxNs + s.PadNs
}

// ReserveNs is the width of the reservation.
func (s StagePlan) ReserveNs() int64 { return s.TxNs + 2*s.PadNs + s.BgGuardNs }

// FlowPlan is the resolved, schedulable form of a control flow.
type FlowPlan struct {
	ID           string      `json:"id"`
	PeriodNs     int64       `json:"period_ns"`
	DeadlineNs   int64       `json:"deadline_ns"`
	Stages       []StagePlan `json:"stages"`
	MinLatencyNs int64       `json:"min_latency_ns"`
	SlackNs      int64       `json:"slack_ns"`
	// EffSlackNs is the largest admissible last-stage wait once the final
	// stage's clock-skew padding is reserved as deadline headroom. Under
	// worst-case skew the last hop can start up to PadNs late, so the nominal
	// latency must keep that much room before the deadline.
	EffSlackNs int64 `json:"eff_slack_ns"`
	FrameBits  int64 `json:"frame_bits"`
	SrcBps     int64 `json:"src_bps"`
	DstBps     int64 `json:"dst_bps"`
	SrcPropNs  int64 `json:"src_prop_ns"`
	DstPropNs  int64 `json:"dst_prop_ns"`

	// Scheduled placement, filled by the solver.
	//
	// OffsetNs is the talker release phase within the hyper-period.
	// RelStartNs[i] is the nominal start of stage i measured from the release
	// of the frame, so stage i of cycle k starts at
	// OffsetNs + k*PeriodNs + RelStartNs[i]. RelStartNs[0] may exceed BaseNs
	// (the frame is held in the first switch's queue) and RelStartNs is
	// non-decreasing in the sense RelStart_i - Base_i is non-decreasing.
	OffsetNs   int64   `json:"offset_ns"`
	RelStartNs []int64 `json:"rel_start_ns"`
	LatencyNs  int64   `json:"latency_ns"`
	Pinned     bool    `json:"pinned"`
}

// Waits returns the queueing wait at each stage (RelStart - Base).
func (f *FlowPlan) Waits() []int64 {
	w := make([]int64, len(f.Stages))
	for i := range f.Stages {
		w[i] = f.RelStartNs[i] - f.Stages[i].BaseNs
	}
	return w
}

// StageStartAbs returns the nominal absolute start of stage i in cycle k.
func (f *FlowPlan) StageStartAbs(i, k int) int64 {
	return f.OffsetNs + int64(k)*f.PeriodNs + f.RelStartNs[i]
}

// ReserveAbs returns the reservation [lo,hi) of stage i in cycle k.
func (f *FlowPlan) ReserveAbs(i, k int) (lo, hi int64) {
	return f.Stages[i].Reserve(f.StageStartAbs(i, k))
}

// ArrivalAbs returns the nominal listener arrival of cycle k.
func (f *FlowPlan) ArrivalAbs(k int) int64 {
	last := len(f.Stages) - 1
	// MinLatency - Base_last is the tail (final tx + propagation) after the
	// last stage starts.
	tail := f.MinLatencyNs - f.Stages[last].BaseNs
	return f.OffsetNs + int64(k)*f.PeriodNs + f.RelStartNs[last] + tail
}

// LastWait returns the queueing wait of the last stage, which is the amount
// the end-to-end latency exceeds the minimum.
func (f *FlowPlan) LastWait() int64 {
	last := len(f.Stages) - 1
	return f.RelStartNs[last] - f.Stages[last].BaseNs
}

// DeadlineAbs returns the absolute deadline of cycle k.
func (f *FlowPlan) DeadlineAbs(k int) int64 {
	return f.OffsetNs + int64(k)*f.PeriodNs + f.DeadlineNs
}

// CyclesPerHyper returns how many cycles of f fit in the hyper-period.
func CyclesPerHyper(f *FlowPlan, H int64) int { return int(H / f.PeriodNs) }

func roundUp(v, step int64) int64 {
	if step <= 1 || v%step == 0 {
		return v
	}
	if v < 0 {
		return v - (step - (-v)%step)
	}
	return v + (step - v%step)
}

// CeilToGrid rounds v up to the next multiple of step (step>0).
func CeilToGrid(v, step int64) int64 { return roundUp(v, step) }

// BuildPlans validates the scenario, resolves routes, assigns control queues
// and computes the padded stage chains. It returns the plans (sorted by ID) and
// the hyper-period.
func BuildPlans(sc model.Scenario) ([]FlowPlan, int64, error) {
	idx, err := model.BuildIndex(sc.Topology)
	if err != nil {
		return nil, 0, err
	}
	routes, err := model.ResolveRoutes(idx, sc.Flows)
	if err != nil {
		return nil, 0, err
	}
	tick := sc.TickNs
	if tick <= 0 {
		return nil, 0, fmt.Errorf("scenario: TickNs must be positive")
	}
	byID := map[string]model.Flow{}
	for _, f := range sc.Flows {
		byID[f.ID] = f
	}

	type pending struct {
		f     model.Flow
		route model.Route
	}
	pend := make([]pending, 0, len(routes))
	for _, r := range routes {
		f := byID[r.FlowID]
		pend = append(pend, pending{f: f, route: r})
	}
	sort.Slice(pend, func(i, j int) bool { return pend[i].f.ID < pend[j].f.ID })

	plans := make([]FlowPlan, 0, len(pend))
	for _, pd := range pend {
		f, r := pd.f, pd.route
		if err := validateFlowTimes(sc, f, r); err != nil {
			return nil, 0, err
		}
		nodes := f.Nodes()
		p := FlowPlan{
			ID: f.ID, PeriodNs: f.PeriodNs, DeadlineNs: f.DeadlineNs,
			MinLatencyNs: r.LatencyNs, SlackNs: f.DeadlineNs - r.LatencyNs,
			FrameBits: f.FrameBits, SrcBps: f.SrcBps, DstBps: f.DstBps,
			SrcPropNs: f.SrcPropNs, DstPropNs: f.DstPropNs,
			OffsetNs: f.OffsetNs,
		}
		if p.SlackNs < 0 {
			return nil, 0, fmt.Errorf("flow %q: minimum latency %d exceeds deadline %d",
				f.ID, r.LatencyNs, f.DeadlineNs)
		}
		cum := sc.GuardNs + sc.EndpointSkewNs
		for i, st := range r.Stages {
			cum += idx.Nodes[nodes[i]].MaxSkewNs
			pad := roundUp(cum, tick)
			bg := roundUp(bgGuardFor(sc, st.Link), tick)
			p.Stages = append(p.Stages, StagePlan{
				Node: st.Port.Node, Toward: st.Port.Toward, LinkID: st.LinkID,
				TxNs: st.TxNs, BaseNs: st.OffsetNs, PadNs: pad, BgGuardNs: bg,
			})
			if st.TxNs+2*pad+bg > f.PeriodNs {
				return nil, 0, fmt.Errorf(
					"flow %q: stage %d needs %dns on the port (%dns frame + 2x%dns skew + %dns bg guard), period is %dns",
					f.ID, i, st.TxNs+2*pad+bg, st.TxNs, pad, bg, f.PeriodNs)
			}
		}
		p.RelStartNs = make([]int64, len(p.Stages))
		for i := range p.Stages {
			p.RelStartNs[i] = p.Stages[i].BaseNs
		}
		last := len(p.Stages) - 1
		p.EffSlackNs = p.SlackNs - p.Stages[last].PadNs
		if p.EffSlackNs < 0 {
			return nil, 0, fmt.Errorf(
				"flow %q: clock-skew margin %dns exceeds slack %dns; the deadline cannot survive worst-case skew",
				f.ID, p.Stages[last].PadNs, p.SlackNs)
		}
		p.LatencyNs = p.MinLatencyNs
		plans = append(plans, p)
	}
	if err := assignQueues(idx, plans); err != nil {
		return nil, 0, err
	}
	H := model.HyperPeriodNs(sc.Flows)
	if H == 0 {
		return nil, 0, fmt.Errorf("hyper-period overflow or invalid period")
	}
	return plans, H, nil
}

// assignQueues gives each flow a control queue on each port it crosses.
// Queue indices start at 1 (queue 0 is background). When a port has more flows
// than spare queues, the flows share queues round-robin; that is safe because
// the scheduler keeps their reservations disjoint.
func assignQueues(idx *model.Index, plans []FlowPlan) error {
	// next queue per physical port.
	next := map[model.PhysPort]int{}
	for pi := range plans {
		for si := range plans[pi].Stages {
			st := &plans[pi].Stages[si]
			pp := st.Port()
			n := idx.Nodes[pp.Node].Queues
			if n < 2 {
				return fmt.Errorf("node %q needs at least 2 queues (1 background + 1 control), has %d",
					pp.Node, n)
			}
			q, ok := next[pp]
			if !ok {
				q = 1
			}
			st.Queue = q
			next[pp] = q + 1
			if next[pp] >= n {
				next[pp] = 1
			}
		}
	}
	return nil
}

// validateFlowTimes checks deadline-vs-latency and frame-vs-period physical
// limits that do not depend on the schedule.
func validateFlowTimes(sc model.Scenario, f model.Flow, r model.Route) error {
	if f.DeadlineNs < r.LatencyNs {
		return fmt.Errorf("flow %q: minimum latency %d exceeds deadline %d",
			f.ID, r.LatencyNs, f.DeadlineNs)
	}
	if f.DeadlineNs > f.PeriodNs {
		return fmt.Errorf("flow %q: deadline %d longer than period %d; the repeating table cannot honour it",
			f.ID, f.DeadlineNs, f.PeriodNs)
	}
	return nil
}

// bgGuardFor returns the leading-edge background guard for a link: the
// serialisation time of the largest background frame.
func bgGuardFor(sc model.Scenario, l model.Link) int64 {
	if sc.BackdropBits <= 0 {
		return 0
	}
	return l.TxTimeNs(sc.BackdropBits)
}

// OffsetMonotone reports whether abs is an exact multiple of tick.
func onGrid(v, tick int64) bool { return tick <= 1 || v%tick == 0 }
