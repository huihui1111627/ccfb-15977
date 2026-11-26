package sim

import (
	"testing"

	"tassched/internal/gen"
	"tassched/internal/sched"
)

// TestSimMatchesTable runs the packet simulator for many cycles on the
// acceptance corpus and requires every control departure and arrival to match
// the table exactly, with no deadline miss and no collision.
func TestSimMatchesTable(t *testing.T) {
	for _, prof := range []struct {
		name string
		p    gen.Profile
		n    int64
	}{{"medium", gen.Medium(), 40}, {"industrial", gen.Industrial(), 20}, {"stress", gen.Stress(), 15}} {
		for seed := int64(1); seed <= prof.n; seed++ {
			sc := gen.Generate(seed, prof.p)
			res, err := sched.Solve(sc, sched.Options{MaxRestarts: 8, MaxNodes: 200000})
			if err != nil {
				t.Fatalf("%s seed %d: solve: %v", prof.name, seed, err)
			}
			if !res.Feasible {
				t.Fatalf("%s seed %d: infeasible: %v", prof.name, seed, res.Unscheduled)
			}
			sim, err := Run(sc, res, Options{Cycles: 1000, Background: true})
			if err != nil {
				t.Fatalf("%s seed %d: sim: %v", prof.name, seed, err)
			}
			if sim.Mismatches != 0 {
				t.Fatalf("%s seed %d: %d mismatches, first: %s", prof.name, seed, sim.Mismatches, sim.FirstMismatch)
			}
			if sim.DeadlinesMissed != 0 {
				t.Fatalf("%s seed %d: %d deadline misses", prof.name, seed, sim.DeadlinesMissed)
			}
			if sim.ControlOverlaps != 0 {
				t.Fatalf("%s seed %d: %d control overlaps", prof.name, seed, sim.ControlOverlaps)
			}
			if sim.BackgroundCollisions != 0 {
				t.Fatalf("%s seed %d: %d background collisions", prof.name, seed, sim.BackgroundCollisions)
			}
			if sim.MaxJitterNs != 0 {
				t.Fatalf("%s seed %d: jitter %d ns, want 0", prof.name, seed, sim.MaxJitterNs)
			}
		}
	}
}

// TestSimDetectsBadTable confirms the simulator is not vacuously passing: a
// table whose per-hop starts have been shifted out of their windows must be
// rejected or produce deadline misses.
func TestSimDetectsBadTable(t *testing.T) {
	sc := gen.Generate(2, gen.Medium())
	res, err := sched.Solve(sc, sched.Options{MaxRestarts: 8})
	if err != nil || !res.Feasible {
		t.Fatalf("solve: %v", err)
	}
	// Corrupt: pull every stage of the first flow far later than its window,
	// pushing its latency well past the deadline.
	bad := *res
	bad.Flows = append([]sched.FlowPlan(nil), res.Flows...)
	f := &bad.Flows[0]
	f.RelStartNs = append([]int64(nil), f.RelStartNs...)
	for i := range f.RelStartNs {
		f.RelStartNs[i] += f.DeadlineNs * 4
	}
	got, err := Run(sc, &bad, Options{Cycles: 5})
	if err != nil {
		return // an error is an acceptable detection
	}
	if got.Mismatches == 0 && got.DeadlinesMissed == 0 {
		t.Fatalf("corrupted table was accepted silently (mismatches=%d, misses=%d)",
			got.Mismatches, got.DeadlinesMissed)
	}
}
