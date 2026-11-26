package sched

import (
	"testing"

	"tassched/internal/gen"
	"tassched/internal/model"
)

// checkFeasible validates that a solver result obeys all hard constraints.
func checkFeasible(t *testing.T, sc model.Scenario, res *Result) {
	t.Helper()
	if !res.Feasible {
		return
	}
	// Per-port reservation disjointness, re-derived independently from the
	// flow placements.
	type iv struct {
		lo, hi int64
		name   string
	}
	byPort := map[string][]iv{}
	for _, f := range res.Flows {
		n := CyclesPerHyper(&f, res.H)
		if n <= 0 {
			t.Fatalf("flow %s: zero cycles in hyper-period", f.ID)
		}
		for k := 0; k < n; k++ {
			for i := range f.Stages {
				st := f.Stages[i]
				lo, hi := f.ReserveAbs(i, k)
				key := st.Node + "->" + st.Toward
				byPort[key] = append(byPort[key], iv{lo, hi, f.ID})
			}
			// Deadline and non-decreasing waits.
			if f.ArrivalAbs(k) > f.DeadlineAbs(k) {
				t.Fatalf("flow %s cycle %d: arrival %d after deadline %d",
					f.ID, k, f.ArrivalAbs(k)-f.OffsetNs-int64(k)*f.PeriodNs,
					f.DeadlineNs)
			}
		}
		w := f.Waits()
		for i := 1; i < len(f.Stages); i++ {
			if w[i] < w[i-1] {
				t.Fatalf("flow %s: waits decrease at stage %d", f.ID, i)
			}
		}
		if f.LatencyNs != f.MinLatencyNs+w[len(w)-1] {
			t.Fatalf("flow %s: latency mismatch", f.ID)
		}
		if f.OffsetNs%sc.TickNs != 0 {
			t.Fatalf("flow %s: offset %d off grid", f.ID, f.OffsetNs)
		}
		for i := range f.RelStartNs {
			if f.RelStartNs[i]%sc.TickNs != 0 {
				t.Fatalf("flow %s: relstart %d off grid at stage %d", f.ID, f.RelStartNs[i], i)
			}
			if f.RelStartNs[i] < f.Stages[i].BaseNs {
				t.Fatalf("flow %s: stage %d starts before its base", f.ID, i)
			}
		}
	}
	for port, ivs := range byPort {
		// Compare in [0,H) with wraparound by materialising two periods.
		type seg struct{ a, b int64 }
		var segs []seg
		for _, x := range ivs {
			lo := mod(x.lo, res.H)
			hi := lo + (x.hi - x.lo)
			segs = append(segs, seg{lo, hi})
			if hi > res.H {
				segs = append(segs, seg{0, hi - res.H})
			}
		}
		for i := 0; i < len(segs); i++ {
			for j := i + 1; j < len(segs); j++ {
				a, b := segs[i], segs[j]
				if a.a < b.b && b.a < a.b {
					t.Fatalf("port %s: reservations overlap %v %v", port, a, b)
				}
			}
		}
	}
}

func TestSolveMedium(t *testing.T) {
	p := gen.Medium()
	for seed := int64(1); seed <= 40; seed++ {
		sc := gen.Generate(seed, p)
		res, err := Solve(sc, Options{})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if !res.Feasible {
			t.Fatalf("seed %d: infeasible, unscheduled=%v", seed, res.Unscheduled)
		}
		checkFeasible(t, sc, res)
	}
}
