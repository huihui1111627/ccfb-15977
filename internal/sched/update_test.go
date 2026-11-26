package sched

import (
	"testing"

	"tassched/internal/gen"
	"tassched/internal/model"
)

// TestDeleteMovesNothing checks that deleting a flow leaves every other flow's
// placement bit-identical.
func TestDeleteMovesNothing(t *testing.T) {
	sc := gen.Generate(3, gen.Medium())
	prev, err := Solve(sc, Options{MaxRestarts: 6})
	if err != nil || !prev.Feasible {
		t.Fatalf("initial solve: %v %v", err, prev)
	}
	victim := sc.Flows[0]
	next, rep, err := Update(sc, prev, Change{Op: OpDelete, Flow: victim}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Feasible || rep.Undone {
		t.Fatalf("delete refused: %+v", rep)
	}
	if len(rep.Moved) != 0 {
		t.Fatalf("delete moved flows: %v", rep.Moved)
	}
	prevByID := map[string]*FlowPlan{}
	for i := range prev.Flows {
		prevByID[prev.Flows[i].ID] = &prev.Flows[i]
	}
	for i := range next.Flows {
		f := &next.Flows[i]
		if f.ID == victim.ID {
			t.Fatalf("deleted flow still present")
		}
		p := prevByID[f.ID]
		if p == nil {
			t.Fatalf("unexpected flow %s", f.ID)
		}
		if p.OffsetNs != f.OffsetNs || !equalInt64(p.RelStartNs, f.RelStartNs) {
			t.Fatalf("flow %s moved on delete", f.ID)
		}
	}
}

// TestAddMovesNothingWhenRoom checks that adding a flow into free capacity
// leaves every existing flow untouched.
func TestAddMovesNothingWhenRoom(t *testing.T) {
	sc := gen.Generate(3, gen.Medium())
	prev, err := Solve(sc, Options{MaxRestarts: 6})
	if err != nil || !prev.Feasible {
		t.Fatalf("initial solve: %v %v", err, prev)
	}
	// Add a flow along a route already used but at a light period, so there
	// should be room without disturbing anything.
	base := sc.Flows[0]
	added := base
	added.ID = "added"
	added.PeriodNs = base.PeriodNs * 2
	if added.PeriodNs > 4_000_000 {
		added.PeriodNs = base.PeriodNs
	}
	added.OffsetNs = 0
	// Give it a generous deadline so it only needs to fit in a gap.
	added.DeadlineNs = added.PeriodNs

	next, rep, err := Update(sc, prev, Change{Op: OpAdd, Flow: added}, Options{})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if rep.Undone {
		t.Skipf("no room for added flow: %s", rep.Note)
	}
	if len(rep.Moved) != 0 {
		t.Fatalf("add moved existing flows: %v", rep.Moved)
	}
	prevByID := map[string]*FlowPlan{}
	for i := range prev.Flows {
		prevByID[prev.Flows[i].ID] = &prev.Flows[i]
	}
	found := false
	for i := range next.Flows {
		f := &next.Flows[i]
		if f.ID == "added" {
			found = true
			continue
		}
		p := prevByID[f.ID]
		if p.OffsetNs != f.OffsetNs || !equalInt64(p.RelStartNs, f.RelStartNs) {
			t.Fatalf("flow %s moved on add", f.ID)
		}
	}
	if !found {
		t.Fatalf("added flow missing")
	}
	// The new table must still be feasible and consistent.
	if !next.Feasible {
		t.Fatalf("new table infeasible")
	}
}

// TestAddRefusedWhenNoRoom verifies that an impossible add is rejected and the
// table is left untouched rather than silently rearranged.
func TestAddRefusedWhenNoRoom(t *testing.T) {
	sc := gen.Generate(3, gen.Medium())
	prev, err := Solve(sc, Options{MaxRestarts: 6})
	if err != nil || !prev.Feasible {
		t.Fatalf("initial solve: %v %v", err, prev)
	}
	// A flow whose reservation is wider than the period can never fit.
	base := sc.Flows[0]
	added := base
	added.ID = "impossible"
	added.FrameBits = base.FrameBits * 100
	_, rep, err := Update(sc, prev, Change{Op: OpAdd, Flow: added}, Options{})
	if err == nil && !rep.Undone && rep.Feasible {
		t.Fatalf("impossible add was accepted: %+v", rep)
	}
}

// TestMinMoveFallback checks that when a strict add fails but the instance is
// globally feasible, the minimal-move fallback finds a valid table and reports
// the flows it moved.
func TestMinMoveFallback(t *testing.T) {
	resolved := 0
	for seed := int64(1); seed <= 40; seed++ {
		sc := gen.Generate(seed, gen.Stress())
		prev, err := Solve(sc, Options{MaxRestarts: 8})
		if err != nil || !prev.Feasible {
			continue
		}
		f := sc.Flows[0]
		f.ID = "X"
		f.OffsetNs = 0
		f.DeadlineNs = f.PeriodNs
		f.FrameBits = 8000
		_, strict, err := Update(sc, prev, Change{Op: OpAdd, Flow: f}, Options{})
		if err != nil || !strict.Undone {
			continue // strict add fit; nothing to test here
		}
		// Is the instance globally feasible?
		sc2 := sc
		sc2.Flows = append(append([]model.Flow(nil), sc.Flows...), f)
		full, ferr := Solve(sc2, Options{MaxRestarts: 10})
		if ferr != nil || !full.Feasible {
			continue
		}
		next, rep, err := Update(sc, prev, Change{Op: OpAdd, Flow: f}, Options{AllowMinMove: true})
		if err != nil || rep.Undone || !rep.Feasible {
			t.Fatalf("seed %d: globally feasible but min-move failed: %v %+v", seed, err, rep)
		}
		if next == nil || !next.Feasible {
			t.Fatalf("seed %d: min-move returned an infeasible table", seed)
		}
		checkResultContract(t, sc2, next)
		resolved++
	}
	if resolved == 0 {
		t.Log("no strict-fail-but-feasible instance in this corpus; fallback not exercised")
	} else {
		t.Logf("min-move resolved %d instances", resolved)
	}
}
