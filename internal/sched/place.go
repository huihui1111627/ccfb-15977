package sched

import "sort"

// placement is a candidate arrangement of one flow, before it is committed.
type placement struct {
	offset   int64
	relStart []int64
	latency  int64
	// score is the local objective: smaller is better.
	score int64
	gaps  int
}

// placeFlow searches for an offset and per-stage start times that fit the flow
// into the calendar without overlapping existing reservations, meet the
// deadline and keep the background gaps as contiguous as possible.
func (s *Solver) placeFlow(f *FlowPlan, maxNodes int) (int, bool) {
	n := len(f.Stages)
	if n == 0 {
		return 0, true
	}
	cands := s.offsetCandidates(f)
	var best placement
	found := false
	searched := 0

	try := func(off int64) {
		p, ok, nodes := s.evaluateOffset(f, off)
		searched += nodes
		if !ok {
			return
		}
		if !found || p.score < best.score ||
			(p.score == best.score && p.latency < best.latency) {
			best = p
			found = true
		}
	}

	for _, off := range cands {
		if searched >= maxNodes {
			break
		}
		try(off)
	}
	if !found {
		step := s.sweepStep(f)
		for off := int64(0); off < f.PeriodNs && searched < maxNodes; off += step {
			try(off)
		}
	}
	if !found {
		return searched, false
	}

	f.OffsetNs = best.offset
	f.RelStartNs = best.relStart
	f.LatencyNs = best.latency
	for k := 0; k < CyclesPerHyper(f, s.H); k++ {
		for i := range f.Stages {
			st := &f.Stages[i]
			cal := s.cal.get(portKey{st.Node, st.Toward})
			if !cal.AddReservation(f.ID, i, *st, f.StageStartAbs(i, k)) {
				return searched, false
			}
		}
	}
	return searched, true
}

// evaluateOffset runs the earliest-feasible greedy stage chain for a fixed
// phase. It does not modify the calendar.
//
// Stage i starts at the smallest grid-aligned absolute time >= the previous
// stage's start + (base_i - base_{i-1}) at which every cycle's reservation on
// the stage's port is free.
func (s *Solver) evaluateOffset(f *FlowPlan, off int64) (placement, bool, int) {
	if off%s.sc.TickNs != 0 {
		off = CeilToGrid(off, s.sc.TickNs)
	}
	nCycles := CyclesPerHyper(f, s.H)
	n := len(f.Stages)
	rel := make([]int64, n)
	var prevRel int64
	nodes := 0
	for i := 0; i < n; i++ {
		st := &f.Stages[i]
		lowerRel := st.BaseNs
		if i > 0 {
			lowerRel = prevRel + (st.BaseNs - f.Stages[i-1].BaseNs)
		}
		lowerAbs := off + lowerRel
		startAbs, ok, used := s.earliestFree(st, lowerAbs, f.PeriodNs, nCycles)
		nodes += used
		if !ok {
			return placement{}, false, nodes
		}
		rel[i] = startAbs - off
		prevRel = rel[i]
	}
	if rel[n-1]-f.Stages[n-1].BaseNs > f.EffSlackNs {
		return placement{}, false, nodes
	}
	p := placement{offset: off, relStart: rel, latency: f.MinLatencyNs + rel[n-1] - f.Stages[n-1].BaseNs}
	p.gaps, p.score = s.fragmentationScore(f, off, rel, nCycles)
	return p, true, nodes
}

// earliestFree returns the smallest absolute start >= lower, on the tick grid,
// such that for every cycle k the reservation around start+k*Period is free on
// the stage's port.
func (s *Solver) earliestFree(st *StagePlan, lower, P int64, nCycles int) (int64, bool, int) {
	tick := s.sc.TickNs
	lower = CeilToGrid(lower, tick)
	cal, ok := s.cal.cals[portKey{st.Node, st.Toward}]
	if !ok {
		return lower, true, 0
	}
	limit := lower + s.H + P + 2*tick
	cur := lower
	used := 0
	for cur <= limit {
		var maxDelta int64
		blocked := false
		for k := 0; k < nCycles; k++ {
			start := cur + int64(k)*P
			lo, hi := st.Reserve(start)
			if b, d := cal.BlockDelta(lo, hi); b {
				blocked = true
				if d > maxDelta {
					maxDelta = d
				}
			}
		}
		used++
		if !blocked {
			return cur, true, used
		}
		if maxDelta <= 0 {
			maxDelta = tick
		}
		cur = CeilToGrid(cur+maxDelta, tick)
	}
	return 0, false, used
}

// fragmentationScore simulates adding the flow with the given placement to a
// scratch copy of the affected calendars and returns gap count and score.
func (s *Solver) fragmentationScore(f *FlowPlan, off int64, rel []int64, nCycles int) (int, int64) {
	affected := map[portKey]*Calendar{}
	for i := range f.Stages {
		st := &f.Stages[i]
		k := portKey{st.Node, st.Toward}
		if _, ok := affected[k]; ok {
			continue
		}
		if c, ok := s.cal.cals[k]; ok {
			affected[k] = &Calendar{H: c.H, Port: c.Port, items: append([]Interval(nil), c.items...)}
		} else {
			affected[k] = newCalendar(k.String(), s.H)
		}
	}
	for k := 0; k < nCycles; k++ {
		for i := range f.Stages {
			st := &f.Stages[i]
			cp := affected[portKey{st.Node, st.Toward}]
			cp.AddReservation(f.ID, i, *st, off+int64(k)*f.PeriodNs+rel[i])
		}
	}
	totalGaps := 0
	var largest int64
	for _, cp := range affected {
		gaps := cp.Gaps()
		totalGaps += len(gaps)
		for _, g := range gaps {
			if g[1]-g[0] > largest {
				largest = g[1] - g[0]
			}
		}
	}
	return totalGaps, int64(totalGaps)*1_000_000_000 - largest
}

// sweepStep picks a coarse phase step for the fallback sweep.
func (s *Solver) sweepStep(f *FlowPlan) int64 {
	step := f.PeriodNs / 500
	if step < s.sc.TickNs {
		step = s.sc.TickNs
	}
	step = CeilToGrid(step, s.sc.TickNs)
	return step
}

// offsetCandidates proposes phases where some stage's reservation boundary
// exactly touches an existing reservation boundary.
func (s *Solver) offsetCandidates(f *FlowPlan) []int64 {
	const maxCands = 4096
	tick := s.sc.TickNs
	seen := map[int64]bool{}
	var out []int64
	add := func(v int64) bool {
		if len(out) >= maxCands {
			return false
		}
		v = CeilToGrid(v, tick)
		v = mod(v, f.PeriodNs)
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
		return true
	}
	add(0)
	add(f.OffsetNs)
	for i := range f.Stages {
		st := &f.Stages[i]
		c, ok := s.cal.cals[portKey{st.Node, st.Toward}]
		if !ok {
			continue
		}
		for _, e := range c.items {
			// Reservation start aligns with an existing reservation end.
			if !add(e.Hi + st.PadNs + st.BgGuardNs - st.BaseNs) {
				break
			}
			// Reservation end aligns with an existing reservation start.
			if !add(e.Lo - st.TxNs - st.PadNs - st.BaseNs) {
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
