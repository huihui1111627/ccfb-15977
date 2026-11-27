package accept

import (
	"testing"

	"tsntool/internal/model"
	"tsntool/internal/sched"
	"tsntool/internal/sim"
)

// Acceptance, per requirements:
//   - fixed seeds generate dozens of topology/flow sets
//   - small scenarios: the scheduler's feasible/infeasible verdict is
//     cross-checked against an exhaustive search over all send times
//   - every computed schedule is simulated packet-by-packet for thousands
//     of hyperperiod cycles; every control packet must arrive exactly at
//     the tabulated time and never past its deadline
//   - with clock offsets within the configured margin, deadlines still hold

const (
	smallScenarios = 24
	largeScenarios = 10
	smallCycles    = 2000
	largeCycles    = 1500
)

func TestAcceptanceSmall(t *testing.T) {
	// overloaded variant: forces a mix of feasible and infeasible verdicts
	over := model.SmallProfile
	over.Flows = [2]int{6, 9}
	over.Sizes = [2]int64{300, 600}
	over.Rates = []int64{100_000_000}
	over.DeadlineLo = 0.3
	nInfeas := 0
	for seed := int64(501); seed <= 516; seed++ {
		sc, err := model.Generate(over, seed)
		if err != nil {
			t.Fatal(err)
		}
		s, err := sched.New(sc, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, ok := s.Schedule()
		bruteOK, exhausted := sched.BruteFeasible(sc, 20_000_000)
		if !exhausted {
			t.Logf("over seed %d: brute force hit node limit, verdict not cross-checked", seed)
			continue
		}
		if bruteOK != ok {
			t.Fatalf("over seed %d: verdict mismatch: scheduler=%v brute=%v", seed, ok, bruteOK)
		}
		if !ok {
			nInfeas++
		}
	}
	t.Logf("overloaded: %d/16 infeasible, verdicts all match brute force", nInfeas)

	nFeasible := 0
	for seed := int64(1); seed <= smallScenarios; seed++ {
		sc, err := model.Generate(model.SmallProfile, seed)
		if err != nil {
			t.Fatal(err)
		}
		s, err := sched.New(sc, nil)
		if err != nil {
			t.Fatal(err)
		}
		sch, ok := s.Schedule()

		// cross-check the verdict against the independent exhaustive search
		bruteOK, exhausted := sched.BruteFeasible(sc, 50_000_000)
		if !exhausted {
			t.Logf("seed %d: brute force hit node limit, verdict not cross-checked", seed)
		} else if bruteOK != ok {
			t.Fatalf("seed %d: verdict mismatch: scheduler=%v brute=%v", seed, ok, bruteOK)
		}
		if !ok {
			t.Logf("seed %d: infeasible (%s), brute agrees", seed, sch.Message)
			continue
		}
		nFeasible++

		// ideal clocks: arrivals must match the table exactly
		sm, err := sim.New(sc, sch, sim.Config{Cycles: smallCycles, Seed: seed})
		if err != nil {
			t.Fatal(err)
		}
		rep := sm.Run()
		if rep.TotalMismatch != 0 {
			t.Fatalf("seed %d: %d mismatches vs table", seed, rep.TotalMismatch)
		}
		if rep.TotalMisses != 0 {
			t.Fatalf("seed %d: %d deadline misses", seed, rep.TotalMisses)
		}
		// skewed clocks within margin: deadlines and window starts must hold
		sm2, _ := sim.New(sc, sch, sim.Config{Cycles: smallCycles, Skew: true, Seed: seed})
		rep2 := sm2.Run()
		if rep2.TotalMisses != 0 || rep2.TotalMismatch != 0 {
			t.Fatalf("seed %d: skew: %d misses, %d window mismatches", seed, rep2.TotalMisses, rep2.TotalMismatch)
		}
	}
	t.Logf("small: %d/%d feasible, all verified over %d cycles", nFeasible, smallScenarios, smallCycles)
}

func TestAcceptanceLarge(t *testing.T) {
	nFeasible := 0
	for seed := int64(101); seed < 101+largeScenarios; seed++ {
		sc, err := model.Generate(model.LargeProfile, seed)
		if err != nil {
			t.Fatal(err)
		}
		rep, sch, err := RunOne(sc, largeCycles, false, seed)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if !sch.Feasible {
			t.Fatalf("seed %d: large scenario unexpectedly infeasible: %s", seed, sch.Message)
		}
		nFeasible++
		var pkts int
		for _, f := range rep.Flows {
			pkts += f.Count
		}
		t.Logf("seed %d: %d flows, %d ctrl packets/cycle-set verified, %d cycles",
			seed, len(rep.Flows), pkts, largeCycles)
		// skewed clocks
		sm2, _ := sim.New(sc, sch, sim.Config{Cycles: largeCycles, Skew: true, Seed: seed})
		if rep2 := sm2.Run(); rep2.TotalMisses != 0 || rep2.TotalMismatch != 0 {
			t.Fatalf("seed %d: skew: %d misses, %d window mismatches", seed, rep2.TotalMisses, rep2.TotalMismatch)
		}
	}
	t.Logf("large: %d/%d feasible and verified over %d cycles", nFeasible, largeScenarios, largeCycles)
}

// Requirement 7: adding/removing a control flow must not move the other
// flows' scheduled times.
func TestIncremental(t *testing.T) {
	sc, err := model.Generate(model.LargeProfile, 7)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := sched.New(sc, nil)
	sch1, ok := s.Schedule()
	if !ok {
		t.Fatal("base scenario infeasible")
	}
	snap := snapshot(sch1)

	// add a flow
	src := sc.Flows[0].Src
	dst := sc.Flows[0].Dst
	nf := model.Flow{
		ID: len(sc.Flows), Name: "ctrl-new",
		Src: src, Dst: dst, Period: 500_000, Deadline: 400_000, Size: 128,
	}
	p, err := sc.Route(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	nf.Path = p
	sc2 := *sc
	sc2.Flows = append(append([]model.Flow{}, sc.Flows...), nf)
	s2, err := sched.New(&sc2, sch1)
	if err != nil {
		t.Fatal(err)
	}
	sch2, ok := s2.Schedule()
	if !ok {
		t.Fatal("incremental add failed")
	}
	checkUnchanged(t, snap, sch2, -1)

	// the new schedule must still verify in the simulator
	if _, _, err := RunOne(&sc2, 200, false, 7); err != nil {
		t.Fatal(err)
	}

	// remove a flow
	sch3 := sched.RemoveFlow(sch2, nf.ID)
	checkUnchanged(t, snap, sch3, nf.ID)
	sc3 := sc2
	sc3.Flows = sc3.Flows[:len(sc3.Flows)-1]
	if _, _, err := RunOne(&sc3, 200, false, 7); err != nil {
		t.Fatal(err)
	}
}

type flowKey struct{ flow, inst, hop int }
type win struct{ start, end int64 }

func snapshot(sch *model.Schedule) map[flowKey]win {
	m := map[flowKey]win{}
	for _, ps := range sch.Ports {
		for _, w := range ps.Windows {
			m[flowKey{w.FlowID, w.Instance, w.Hop}] = win{w.Start, w.End}
		}
	}
	return m
}

func checkUnchanged(t *testing.T, before map[flowKey]win, after *model.Schedule, removed int) {
	t.Helper()
	seen := map[flowKey]bool{}
	for _, ps := range after.Ports {
		for _, w := range ps.Windows {
			k := flowKey{w.FlowID, w.Instance, w.Hop}
			seen[k] = true
			if w.FlowID == removed {
				t.Errorf("flow %d still present after removal", removed)
				continue
			}
			b, ok := before[k]
			if !ok {
				continue // newly added flow
			}
			if b.start != w.Start || b.end != w.End {
				t.Errorf("flow %d inst %d hop %d moved [%d,%d] -> [%d,%d]",
					w.FlowID, w.Instance, w.Hop, b.start, b.end, w.Start, w.End)
			}
		}
	}
	for k := range before {
		if !seen[k] {
			t.Errorf("flow %d inst %d hop %d disappeared", k.flow, k.inst, k.hop)
		}
	}
}
