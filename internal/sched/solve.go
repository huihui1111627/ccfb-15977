package sched

import (
	"fmt"
	"sort"

	"tassched/internal/model"
)

// Options controls the solver's effort.
type Options struct {
	// MaxNodes bounds the placement search per flow. Zero uses a default.
	MaxNodes int
	// MaxRestarts bounds full rebuilds with a perturbed flow order when the
	// first attempt fails.
	MaxRestarts int
	// Incremental keeps every flow marked Pinned at its current OffsetNs and
	// Waits and only places unpinned flows.
	Incremental bool
	// AllowMinMove lets Update fall back to evicting the fewest contending
	// flows when a strict, move-nothing add fails. The report then names every
	// moved flow. Off by default, so an add never disturbs an existing flow
	// without the caller asking for it.
	AllowMinMove bool
	// MinGapNs is a soft objective: penalise placements that leave a
	// background gap shorter than this. Zero disables the penalty.
	MinGapNs int64
}

// Result is the output of Solve.
type Result struct {
	H             int64                `json:"hyper_period_ns"`
	Flows         []FlowPlan           `json:"flows"`
	Ports         map[string]*Calendar `json:"-"`
	PortOrder     []string             `json:"port_order"`
	Feasible      bool                 `json:"feasible"`
	Unscheduled   []string             `json:"unscheduled,omitempty"`
	SearchedNodes int                  `json:"searched_nodes"`
	Stats         Stats                `json:"stats"`
	Log           []string             `json:"log"`
}

// Stats are the aggregate metrics shown by the viewer.
type Stats struct {
	Ports          int     `json:"ports"`
	ControlTxNs    int64   `json:"control_tx_ns"`
	MarginNs       int64   `json:"margin_ns"`
	ReservedNs     int64   `json:"reserved_ns"`
	PortNs         int64   `json:"port_ns"`
	MaxFragments   int     `json:"max_fragments"`
	LargestGapNs   int64   `json:"largest_gap_ns"`
	AvgGapNs       int64   `json:"avg_gap_ns"`
	UtilisationPct float64 `json:"utilisation_pct"`
}

// Solver owns the mutable state of one scheduling run.
type Solver struct {
	sc    model.Scenario
	H     int64
	plans []FlowPlan
	cal   *calendarSet
	opt   Options
}

// Solve builds the plan and searches for a feasible placement.
func Solve(sc model.Scenario, opt Options) (*Result, error) {
	plans, H, err := BuildPlans(sc)
	if err != nil {
		return nil, err
	}
	ordered := orderFlows(plans)
	best := run(plans, ordered, sc, H, opt)
	if !best.Feasible && opt.MaxRestarts > 0 {
		for r := 0; r < opt.MaxRestarts; r++ {
			alt := run(plans, perturb(ordered, r), sc, H, opt)
			best.SearchedNodes += alt.SearchedNodes
			if alt.Feasible {
				best = alt
				break
			}
		}
	}
	best.Log = append(best.Log, fmt.Sprintf("hyper-period %dns, %d flows", H, len(plans)))
	return best, nil
}

// run performs one full pass over the given placement order.
func run(plans []FlowPlan, order []int, sc model.Scenario, H int64, opt Options) *Result {
	s := &Solver{sc: sc, H: H, cal: newCalendarSet(H), opt: opt}
	res := &Result{H: H, Feasible: true, Ports: map[string]*Calendar{}}
	work := make([]FlowPlan, len(plans))
	for i := range plans {
		work[i] = plans[i]
		work[i].RelStartNs = append([]int64(nil), plans[i].RelStartNs...)
		work[i].LatencyNs = plans[i].MinLatencyNs
	}
	maxNodes := opt.MaxNodes
	if maxNodes <= 0 {
		maxNodes = 20000
	}
	placed := make([]bool, len(work))
	if opt.Incremental {
		for i := range work {
			if !work[i].Pinned {
				continue
			}
			if ok, _ := s.cal.tryPlace(&work[i]); ok {
				placed[i] = true
			} else {
				res.Feasible = false
				res.Unscheduled = append(res.Unscheduled, work[i].ID)
			}
		}
	}
	for _, idx := range order {
		if placed[idx] {
			continue
		}
		f := &work[idx]
		nodes, ok := s.placeFlow(f, maxNodes)
		res.SearchedNodes += nodes
		if !ok {
			res.Feasible = false
			res.Unscheduled = append(res.Unscheduled, f.ID)
			f.RelStartNs = make([]int64, len(f.Stages))
			for i := range f.Stages {
				f.RelStartNs[i] = f.Stages[i].BaseNs
			}
			f.LatencyNs = f.MinLatencyNs
			continue
		}
		placed[idx] = true
	}
	res.Flows = work
	sort.Slice(res.Flows, func(i, j int) bool { return res.Flows[i].ID < res.Flows[j].ID })
	sort.Strings(res.Unscheduled)
	for _, k := range s.cal.sortedKeys() {
		res.PortOrder = append(res.PortOrder, k.String())
		res.Ports[k.String()] = s.cal.cals[k]
	}
	if res.PortOrder == nil {
		res.PortOrder = []string{}
	}
	res.Stats = computeStats(s.cal, H)
	return res
}

func computeStats(cs *calendarSet, H int64) Stats {
	var st Stats
	st.Ports = len(cs.order)
	st.PortNs = int64(len(cs.order)) * H
	for _, k := range cs.order {
		c := cs.cals[k]
		for _, e := range c.Items() {
			switch e.Kind {
			case "tx":
				st.ControlTxNs += e.Hi - e.Lo
			default:
				st.MarginNs += e.Hi - e.Lo
			}
		}
		gaps := c.Gaps()
		if len(gaps) > st.MaxFragments {
			st.MaxFragments = len(gaps)
		}
		var totalGap int64
		for _, g := range gaps {
			d := g[1] - g[0]
			totalGap += d
			if d > st.LargestGapNs {
				st.LargestGapNs = d
			}
		}
		if len(gaps) > 0 {
			if g := totalGap / int64(len(gaps)); g > st.AvgGapNs {
				st.AvgGapNs = g
			}
		}
	}
	st.ReservedNs = st.ControlTxNs + st.MarginNs
	if st.PortNs > 0 {
		st.UtilisationPct = 100 * float64(st.ReservedNs) / float64(st.PortNs)
	}
	return st
}

// orderFlows returns indices most-constrained-first.
func orderFlows(plans []FlowPlan) []int {
	order := make([]int, len(plans))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		fa, fb := &plans[order[a]], &plans[order[b]]
		ua, ub := occupancy(fa), occupancy(fb)
		if ua != ub {
			return ua > ub
		}
		if fa.PeriodNs != fb.PeriodNs {
			return fa.PeriodNs < fb.PeriodNs
		}
		return fa.ID < fb.ID
	})
	return order
}

func occupancy(f *FlowPlan) float64 {
	var worst float64
	for _, st := range f.Stages {
		if u := float64(st.ReserveNs()) / float64(f.PeriodNs); u > worst {
			worst = u
		}
	}
	return worst
}

func perturb(order []int, round int) []int {
	out := append([]int(nil), order...)
	if len(out) < 2 {
		return out
	}
	shift := ((round + 1) * 7) % len(out)
	if shift == 0 {
		shift = 1
	}
	rot := append(append([]int(nil), out[shift:]...), out[:shift]...)
	return rot
}
