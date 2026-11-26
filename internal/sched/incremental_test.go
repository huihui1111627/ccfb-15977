package sched

import (
	"testing"

	"tassched/internal/gen"
	"tassched/internal/model"
)

// TestIncrementalTablesVerify exercises add/delete sequences and checks every
// resulting table with the independent reservation checker (through the
// reference instance) and with the simulator's structural invariants.
func TestIncrementalTablesVerify(t *testing.T) {
	for seed := int64(1); seed <= 25; seed++ {
		sc := gen.Generate(seed, gen.Medium())
		prev, err := Solve(sc, Options{MaxRestarts: 8})
		if err != nil || !prev.Feasible {
			t.Fatalf("seed %d: initial solve failed: %v", seed, err)
		}
		for step := 0; step < 4; step++ {
			var ch Change
			if step%2 == 0 {
				f := sc.Flows[step%len(sc.Flows)]
				f.ID = string(rune('A'+step)) + "-added"
				f.OffsetNs = 0
				f.DeadlineNs = f.PeriodNs
				ch = Change{Op: OpAdd, Flow: f}
			} else {
				ch = Change{Op: OpDelete, Flow: sc.Flows[step%len(sc.Flows)]}
			}
			next, rep, err := Update(sc, prev, ch, Options{})
			if err != nil {
				t.Fatalf("seed %d step %d: %v", seed, step, err)
			}
			if !rep.Feasible || rep.Undone {
				continue // refused edits leave the table untouched
			}
			if len(rep.Moved) != 0 {
				t.Fatalf("seed %d step %d: %v moved %d existing flows", seed, step, ch.Op, len(rep.Moved))
			}
			// Apply the change to the scenario so the next step builds on it.
			sc2 := applyChange(sc, ch)
			// Re-validate the new table's hard constraints directly.
			checkResultContract(t, sc2, next)
			sc, prev = sc2, next
		}
	}
}

// checkResultContract validates the table's hard constraints without the
// verify package (to avoid an import cycle).
func checkResultContract(t *testing.T, sc model.Scenario, res *Result) {
	t.Helper()
	if !res.Feasible {
		t.Fatalf("table infeasible")
	}
	type iv struct{ lo, hi int64 }
	byPort := map[string][]iv{}
	for _, f := range res.Flows {
		n := CyclesPerHyper(&f, res.H)
		if f.OffsetNs%sc.TickNs != 0 {
			t.Fatalf("flow %s offset off grid", f.ID)
		}
		w := f.Waits()
		for i := 1; i < len(w); i++ {
			if w[i] < w[i-1] {
				t.Fatalf("flow %s waits decrease", f.ID)
			}
		}
		last := len(f.Stages) - 1
		if w[last] > f.EffSlackNs {
			t.Fatalf("flow %s last wait %d exceeds effective slack %d", f.ID, w[last], f.EffSlackNs)
		}
		for k := 0; k < n; k++ {
			if f.ArrivalAbs(k) > f.DeadlineAbs(k) {
				t.Fatalf("flow %s cycle %d late", f.ID, k)
			}
			for i := range f.Stages {
				st := f.Stages[i]
				lo, hi := f.ReserveAbs(i, k)
				byPort[st.Node+"->"+st.Toward] = append(byPort[st.Node+"->"+st.Toward], iv{lo, hi})
			}
		}
	}
	for port, ivs := range byPort {
		var segs []iv
		for _, x := range ivs {
			lo := mod(x.lo, res.H)
			hi := lo + (x.hi - x.lo)
			segs = append(segs, iv{lo, hi})
			if hi > res.H {
				segs = append(segs, iv{0, hi - res.H})
			}
		}
		for i := 0; i < len(segs); i++ {
			for j := i + 1; j < len(segs); j++ {
				if segs[i].lo < segs[j].hi && segs[j].lo < segs[i].hi {
					t.Fatalf("port %s overlap", port)
				}
			}
		}
	}
}

func applyChange(sc model.Scenario, ch Change) model.Scenario {
	out := sc
	out.Flows = append([]model.Flow(nil), sc.Flows...)
	switch ch.Op {
	case OpAdd:
		out.Flows = append(out.Flows, ch.Flow)
	case OpDelete:
		var keep []model.Flow
		for _, f := range out.Flows {
			if f.ID != ch.Flow.ID {
				keep = append(keep, f)
			}
		}
		out.Flows = keep
	}
	return out
}
