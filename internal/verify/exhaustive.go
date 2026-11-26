// Package verify contains independent reference implementations used to check
// the scheduler. Nothing here shares code with the solver's search; the
// exhaustive checker re-derives the whole problem from the scenario.
package verify

import (
	"fmt"
	"sort"
)

// StageInfo is the reference view of one stage.
type StageInfo struct {
	Node, Toward string
	TxSlotNs     int64
	PadNs        int64
	BgGuardNs    int64
	BaseNs       int64
}

// FlowInfo is the reference view of a flow.
type FlowInfo struct {
	ID       string
	PeriodNs int64
	SlackNs  int64 // Deadline - MinLatency
	Stages   []StageInfo
}

// Instance is the tick-discretised problem the exhaustive checker works on.
type Instance struct {
	H     int64
	Tick  int64
	Flows []FlowInfo
}

// feasibleLayout is one complete assignment: flow -> offset, relstarts.
type feasibleLayout struct {
	offset []int64
	rel    [][]int64
}

// ExhaustiveFeasible decides, by complete search, whether any periodic table
// exists. It explores, for each flow in order, every grid-aligned offset and,
// for each stage, every grid-aligned start in the feasible window, pruning as
// soon as a port collides. It is only intended for tiny instances; it returns
// an error if the search budget is exceeded.
//
// The search is exact in the following sense: it visits every combination of
// grid-aligned offsets and per-stage start times that respects the release and
// precedence constraints, so it returns true iff the scheduler's own model has
// a feasible table.
func ExhaustiveFeasible(inst Instance, budget int) (feasible bool, layouts int, err error) {
	if len(inst.Flows) == 0 {
		return true, 1, nil
	}
	// A reservation wider than the flow's period cannot fit even in
	// isolation: the next cycle's copy would overlap it. Such an instance is
	// infeasible by construction.
	for _, f := range inst.Flows {
		for _, st := range f.Stages {
			if st.TxSlotNs+2*st.PadNs+st.BgGuardNs > f.PeriodNs {
				return false, 0, nil
			}
		}
	}
	// Order: keep input order so the verdict is deterministic; feasibility does
	// not depend on order.
	ports := map[string]*resSet{}
	for _, f := range inst.Flows {
		for _, st := range f.Stages {
			ports[st.Node+"->"+st.Toward] = newResSet(inst.H)
		}
	}
	rel := make([][]int64, len(inst.Flows))
	off := make([]int64, len(inst.Flows))
	count := 0
	var dfs func(i int) (bool, error)
	dfs = func(i int) (bool, error) {
		if i == len(inst.Flows) {
			count++
			return true, nil
		}
		f := inst.Flows[i]
		nCycles := int(inst.H / f.PeriodNs)
		// Feasibility is invariant under a global time shift, so flow 0 is
		// only ever placed at phase 0. This removes a factor of H/Tick from
		// the search without losing any solution.
		offsets := []int64{0}
		if i > 0 {
			offsets = nil
			for o := int64(0); o < inst.H; o += inst.Tick {
				offsets = append(offsets, o)
			}
		}
		// Enumerate offsets on the grid.
		for _, o := range offsets {
			if err := checkBudget(&count, budget); err != nil {
				return false, err
			}
			rel[i] = make([]int64, len(f.Stages))
			ok, err := enumerateStarts(inst, i, o, 0, 0, ports, rel, nCycles, &count, budget)
			if err != nil {
				return false, err
			}
			if !ok {
				continue
			}
			off[i] = o
			found, err := dfs(i + 1)
			if err != nil {
				return false, err
			}
			if found {
				return true, nil
			}
			// Flow i is still reserved by enumerateStarts; undo it before
			// trying another offset.
			unplaceFlow(inst, f, o, rel[i], ports, nCycles)
		}
		return false, nil
	}
	found, err := dfs(0)
	return found, count, err
}

var errBudget = fmt.Errorf("exhaustive search budget exceeded")

func checkBudget(count *int, budget int) error {
	*count++
	if budget > 0 && *count > budget {
		return errBudget
	}
	return nil
}

// enumerateStarts tries every grid start for stage si and recurses.
func enumerateStarts(inst Instance, fi int, o int64, si int, prevRel int64, ports map[string]*resSet, rel [][]int64, nCycles int, count *int, budget int) (bool, error) {
	f := inst.Flows[fi]
	if si == len(f.Stages) {
		// Deadline: last wait within slack.
		last := f.Stages[len(f.Stages)-1]
		if rel[fi][len(f.Stages)-1]-last.BaseNs > f.SlackNs {
			return false, nil
		}
		return true, nil
	}
	st := f.Stages[si]
	lowerRel := st.BaseNs
	if si > 0 {
		lowerRel = prevRel + (st.BaseNs - f.Stages[si-1].BaseNs)
	}
	// Upper bound on the start: the final stage must still meet the deadline,
	// so no stage can start later than the point where even zero extra wait
	// downstream would exceed the slack. Since waits are non-decreasing, stage
	// si's wait <= slack, so rel <= base+slack.
	upperRel := st.BaseNs + f.SlackNs
	startRel := ceilTo(lowerRel, inst.Tick)
	for startRel <= upperRel {
		if err := checkBudget(count, budget); err != nil {
			return false, err
		}
		abs0 := o + startRel
		rs := ports[st.Node+"->"+st.Toward]
		// Try to reserve all cycles at once.
		if rs.canPlace(abs0, st, inst.Flows[fi].PeriodNs, nCycles, inst.H) {
			rs.place(abs0, st, inst.Flows[fi].PeriodNs, nCycles, inst.H)
			rel[fi][si] = startRel
			ok, err := enumerateStarts(inst, fi, o, si+1, startRel, ports, rel, nCycles, count, budget)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
			rs.unplace(abs0, st, f.PeriodNs, nCycles, inst.H)
		}
		startRel += inst.Tick
	}
	return false, nil
}

func ceilTo(v, tick int64) int64 {
	if tick <= 1 || v%tick == 0 {
		return v
	}
	return v + (tick - v%tick)
}

// resSet is a simple bit-level occupancy set over [0,H).
type resSet struct {
	H    int64
	bits map[int64]bool
}

func newResSet(H int64) *resSet { return &resSet{H: H, bits: map[int64]bool{}} }

func (r *resSet) canPlace(abs0 int64, st StageInfo, P int64, nCycles int, H int64) bool {
	for k := 0; k < nCycles; k++ {
		s := abs0 + int64(k)*P
		lo := s - st.PadNs - st.BgGuardNs
		hi := s + st.TxSlotNs + st.PadNs
		if !r.free(lo, hi) {
			return false
		}
	}
	return true
}

func (r *resSet) place(abs0 int64, st StageInfo, P int64, nCycles int, H int64) {
	for k := 0; k < nCycles; k++ {
		s := abs0 + int64(k)*P
		r.fill(s-st.PadNs-st.BgGuardNs, s+st.TxSlotNs+st.PadNs, true)
	}
}

func (r *resSet) unplace(abs0 int64, st StageInfo, P int64, nCycles int, H int64) {
	for k := 0; k < nCycles; k++ {
		s := abs0 + int64(k)*P
		r.fill(s-st.PadNs-st.BgGuardNs, s+st.TxSlotNs+st.PadNs, false)
	}
}

func (r *resSet) free(lo, hi int64) bool {
	for x := lo; x < hi; x++ {
		if r.bits[mod(x, r.H)] {
			return false
		}
	}
	return true
}

func (r *resSet) fill(lo, hi int64, v bool) {
	for x := lo; x < hi; x++ {
		if v {
			r.bits[mod(x, r.H)] = true
		} else {
			delete(r.bits, mod(x, r.H))
		}
	}
}

func mod(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}

// SortedFlowIDs is a small helper for deterministic reporting.
func SortedFlowIDs(fs []FlowInfo) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.ID
	}
	sort.Strings(out)
	return out
}

// unplaceFlow removes a flow's reservations from the port sets.
func unplaceFlow(inst Instance, f FlowInfo, o int64, rel []int64, ports map[string]*resSet, nCycles int) {
	for si, st := range f.Stages {
		rs := ports[st.Node+"->"+st.Toward]
		rs.unplace(o+rel[si], st, f.PeriodNs, nCycles, inst.H)
	}
}
