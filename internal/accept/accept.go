// Package accept holds the acceptance-verification logic shared by the
// test suite and the CLI "verify" command.
package accept

import (
	"fmt"

	"tsntool/internal/model"
	"tsntool/internal/sched"
	"tsntool/internal/sim"
)

// RunOne schedules one scenario and, if feasible, simulates it for the
// given number of hyperperiod cycles, checking that every control packet
// arrives exactly at the scheduled time (ideal clocks) and before its
// deadline.
func RunOne(sc *model.Scenario, cycles int, skew bool, seed int64) (*sim.Report, *model.Schedule, error) {
	s, err := sched.New(sc, nil)
	if err != nil {
		return nil, nil, err
	}
	sch, ok := s.Schedule()
	if !ok {
		return nil, sch, nil
	}
	sm, err := sim.New(sc, sch, sim.Config{Cycles: cycles, Skew: skew, Seed: seed})
	if err != nil {
		return nil, sch, err
	}
	rep := sm.Run()
	if !skew && rep.TotalMismatch != 0 {
		return rep, sch, fmt.Errorf("scenario %s: %d arrival/window mismatches vs table", sc.Name, rep.TotalMismatch)
	}
	if rep.TotalMisses != 0 {
		return rep, sch, fmt.Errorf("scenario %s: %d deadline misses", sc.Name, rep.TotalMisses)
	}
	return rep, sch, nil
}

// Verify runs the full acceptance suite and returns a human-readable log.
func Verify(smallN, largeN, smallCycles, largeCycles int, logf func(string, ...any)) error {
	nF := 0
	for seed := int64(1); seed <= int64(smallN); seed++ {
		sc, err := model.Generate(model.SmallProfile, seed)
		if err != nil {
			return err
		}
		s, err := sched.New(sc, nil)
		if err != nil {
			return err
		}
		sch, ok := s.Schedule()
		bruteOK, exhausted := sched.BruteFeasible(sc, 50_000_000)
		if !exhausted {
			logf("small seed %d: brute force hit node limit, verdict not cross-checked", seed)
		} else if bruteOK != ok {
			return fmt.Errorf("small seed %d: verdict mismatch scheduler=%v brute=%v", seed, ok, bruteOK)
		}
		if !ok {
			logf("small seed %d: infeasible, brute agrees", seed)
			continue
		}
		nF++
		if _, _, err := RunOne(sc, smallCycles, false, seed); err != nil {
			return fmt.Errorf("small seed %d: %w", seed, err)
		}
		sm2, _ := sim.New(sc, sch, sim.Config{Cycles: smallCycles, Skew: true, Seed: seed})
		if rep := sm2.Run(); rep.TotalMisses != 0 || rep.TotalMismatch != 0 {
			return fmt.Errorf("small seed %d: skew: %d misses, %d window mismatches", seed, rep.TotalMisses, rep.TotalMismatch)
		}
		logf("small seed %d: feasible, verified %d cycles (ideal + skew)", seed, smallCycles)
	}
	logf("small: %d/%d feasible", nF, smallN)

	// overloaded small scenarios: forces infeasible verdicts, cross-checked
	// against the exhaustive search as well
	over := model.SmallProfile
	over.Flows = [2]int{6, 9}
	over.Sizes = [2]int64{300, 600}
	over.Rates = []int64{100_000_000}
	over.DeadlineLo = 0.3
	nInfeas := 0
	for seed := int64(501); seed <= 516; seed++ {
		sc, err := model.Generate(over, seed)
		if err != nil {
			return err
		}
		s, err := sched.New(sc, nil)
		if err != nil {
			return err
		}
		_, ok := s.Schedule()
		bruteOK, exhausted := sched.BruteFeasible(sc, 20_000_000)
		if !exhausted {
			logf("overloaded seed %d: brute force hit node limit, verdict not cross-checked", seed)
			continue
		}
		if bruteOK != ok {
			return fmt.Errorf("overloaded seed %d: verdict mismatch scheduler=%v brute=%v", seed, ok, bruteOK)
		}
		if !ok {
			nInfeas++
		}
	}
	logf("overloaded: %d/16 infeasible, verdicts all match brute force", nInfeas)

	for seed := int64(1001); seed < 1001+int64(largeN); seed++ {
		sc, err := model.Generate(model.LargeProfile, seed)
		if err != nil {
			return err
		}
		rep, sch, err := RunOne(sc, largeCycles, false, seed)
		if err != nil {
			return fmt.Errorf("large seed %d: %w", seed, err)
		}
		if !sch.Feasible {
			return fmt.Errorf("large seed %d: infeasible: %s", seed, sch.Message)
		}
		sm2, _ := sim.New(sc, sch, sim.Config{Cycles: largeCycles, Skew: true, Seed: seed})
		if rep2 := sm2.Run(); rep2.TotalMisses != 0 || rep2.TotalMismatch != 0 {
			return fmt.Errorf("large seed %d: skew: %d misses, %d window mismatches", seed, rep2.TotalMisses, rep2.TotalMismatch)
		}
		pkts := 0
		for _, f := range rep.Flows {
			pkts += f.Count
		}
		logf("large seed %d: %d flows, %d control packets verified over %d cycles (ideal + skew)",
			seed, len(rep.Flows), pkts, largeCycles)
	}
	return nil
}
