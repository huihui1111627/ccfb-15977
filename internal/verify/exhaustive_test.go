package verify

import (
	"testing"

	"tassched/internal/gen"
	"tassched/internal/sched"
)

// TestBruteForceAgrees compares the solver's feasible/infeasible verdict with
// an exhaustive search on tiny instances. The exhaustive search enumerates
// every grid-aligned offset and every grid-aligned per-stage start (after
// normalising the global phase), so it cannot miss a schedule the solver's
// heuristic would find, and it rejects physically impossible instances the
// same way the solver does.
func TestBruteForceAgrees(t *testing.T) {
	p := gen.Brute()
	feas, infeas := 0, 0
	for seed := int64(1); seed <= 400; seed++ {
		sc := gen.Generate(seed, p)
		inst, err := BuildInstance(sc)
		if err != nil {
			continue
		}
		bf, _, err := ExhaustiveFeasible(inst, 4_000_000)
		if err == errBudget {
			t.Fatalf("seed %d: brute force budget exceeded", seed)
		}
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		res, err := sched.Solve(sc, sched.Options{MaxRestarts: 6, MaxNodes: 200000})
		solverFeasible := err == nil && res.Feasible
		if err != nil {
			// The solver reported a construction error: that is an
			// infeasible instance by construction, which the exhaustive
			// checker also reports.
			if bf {
				t.Fatalf("seed %d: solver error %v but brute force says feasible", seed, err)
			}
			infeas++
			continue
		}
		if solverFeasible != bf {
			t.Fatalf("seed %d: solver feasible=%v, brute force feasible=%v (unscheduled=%v)",
				seed, solverFeasible, bf, res.Unscheduled)
		}
		if solverFeasible {
			rep := CheckTable(inst, res)
			if !rep.OK {
				t.Fatalf("seed %d: table check failed: %v", seed, rep.Problems)
			}
			feas++
		} else {
			infeas++
		}
	}
	if feas < 80 || infeas < 40 {
		t.Fatalf("poor corpus mix: %d feasible, %d infeasible", feas, infeas)
	}
	t.Logf("checked 400 instances: %d feasible, %d infeasible, all agree", feas, infeas)
}
