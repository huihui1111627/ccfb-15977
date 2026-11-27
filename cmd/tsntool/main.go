// tsntool — cyclic schedule computation for time-sensitive control traffic
// on a shared Ethernet (e.g. a desalination plant's high-pressure pumps,
// valves and flow meters sharing a network with video and reporting).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"

	"tsntool/internal/accept"
	"tsntool/internal/model"
	"tsntool/internal/sched"
	"tsntool/internal/sim"
	"tsntool/internal/web"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "gen":
		cmdGen(os.Args[2:])
	case "schedule":
		cmdSchedule(os.Args[2:])
	case "sim":
		cmdSim(os.Args[2:])
	case "serve":
		cmdServe(os.Args[2:])
	case "verify":
		cmdVerify(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Println(`tsntool — TSN-style cyclic scheduler + packet simulator

Commands:
  gen       -profile small|large -seed N -out scenario.json
  schedule  -in scenario.json -out schedule.json
  sim       -scenario s.json -schedule sch.json -cycles 2000 [-skew] -out report.json
  serve     -profile small|large -seed N [-cycles 500] [-addr :8080]
              generate, schedule, simulate, then open the timeline web UI
  verify    run the acceptance suite (dozens of seeded scenarios,
              brute-force cross-checks, thousands of simulated cycles)`)
}

func profile(name string) model.GenProfile {
	switch name {
	case "small":
		return model.SmallProfile
	case "large":
		return model.LargeProfile
	default:
		log.Fatalf("unknown profile %q (small|large)", name)
		return model.GenProfile{}
	}
}

func writeJSON(path string, v any) {
	f, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		log.Fatal(err)
	}
}

func readJSON(path string, v any) {
	f, err := os.Open(path)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	if err := json.NewDecoder(f).Decode(v); err != nil {
		log.Fatal(err)
	}
}

func cmdGen(args []string) {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	prof := fs.String("profile", "large", "small|large")
	seed := fs.Int64("seed", 1, "RNG seed")
	out := fs.String("out", "scenario.json", "output file")
	fs.Parse(args)
	sc, err := model.Generate(profile(*prof), *seed)
	if err != nil {
		log.Fatal(err)
	}
	writeJSON(*out, sc)
	fmt.Printf("scenario %s: %d nodes, %d links, %d control flows, %d bg flows, hyperperiod %d ns -> %s\n",
		sc.Name, len(sc.Nodes), len(sc.Links), len(sc.Flows), len(sc.BgFlows), sc.Hyperperiod(), *out)
}

func cmdSchedule(args []string) {
	fs := flag.NewFlagSet("schedule", flag.ExitOnError)
	in := fs.String("in", "scenario.json", "scenario file")
	out := fs.String("out", "schedule.json", "output file")
	fs.Parse(args)
	var sc model.Scenario
	readJSON(*in, &sc)
	s, err := sched.New(&sc, nil)
	if err != nil {
		log.Fatal(err)
	}
	sch, ok := s.Schedule()
	writeJSON(*out, sch)
	if !ok {
		fmt.Printf("INFEASIBLE: %s -> %s\n", sch.Message, *out)
		os.Exit(1)
	}
	fmt.Printf("feasible schedule: hyperperiod %d ns, %d ports, %d flows -> %s\n",
		sch.Hyperperiod, len(sch.Ports), len(sch.Flows), *out)
}

func cmdSim(args []string) {
	fs := flag.NewFlagSet("sim", flag.ExitOnError)
	scPath := fs.String("scenario", "scenario.json", "scenario file")
	schPath := fs.String("schedule", "schedule.json", "schedule file")
	cycles := fs.Int("cycles", 2000, "hyperperiod cycles to simulate")
	skew := fs.Bool("skew", false, "apply random clock offsets within the margin")
	seed := fs.Int64("seed", 1, "RNG seed for background traffic")
	out := fs.String("out", "report.json", "output file")
	fs.Parse(args)
	var sc model.Scenario
	var sch model.Schedule
	readJSON(*scPath, &sc)
	readJSON(*schPath, &sch)
	if !sch.Feasible {
		log.Fatal("schedule is infeasible; nothing to simulate")
	}
	sm, err := sim.New(&sc, &sch, sim.Config{Cycles: *cycles, Skew: *skew, Seed: *seed})
	if err != nil {
		log.Fatal(err)
	}
	rep := sm.Run()
	writeJSON(*out, rep)
	fmt.Printf("simulated %d cycles (%d ns): %d deadline misses, %d table mismatches -> %s\n",
		rep.Cycles, rep.SimTime, rep.TotalMisses, rep.TotalMismatch, *out)
	if rep.TotalMisses != 0 || (!*skew && rep.TotalMismatch != 0) {
		os.Exit(1)
	}
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	prof := fs.String("profile", "large", "small|large")
	seed := fs.Int64("seed", 1, "RNG seed")
	cycles := fs.Int("cycles", 500, "hyperperiod cycles to simulate")
	addr := fs.String("addr", "127.0.0.1:8080", "listen address")
	fs.Parse(args)
	sc, err := model.Generate(profile(*prof), *seed)
	if err != nil {
		log.Fatal(err)
	}
	s, err := sched.New(sc, nil)
	if err != nil {
		log.Fatal(err)
	}
	sch, ok := s.Schedule()
	if !ok {
		log.Fatalf("scenario infeasible: %s", sch.Message)
	}
	sm, err := sim.New(sc, sch, sim.Config{Cycles: *cycles, Seed: *seed})
	if err != nil {
		log.Fatal(err)
	}
	rep := sm.Run()
	log.Printf("scenario %s: %d control flows, hyperperiod %.1f us, simulated %d cycles, misses=%d mismatches=%d",
		sc.Name, len(sc.Flows), float64(sch.Hyperperiod)/1000, rep.Cycles, rep.TotalMisses, rep.TotalMismatch)
	if err := web.Serve(*addr, sc, sch, rep); err != nil {
		log.Fatal(err)
	}
}

func cmdVerify(args []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	smallN := fs.Int("small", 24, "number of small scenarios")
	largeN := fs.Int("large", 10, "number of large scenarios")
	smallCycles := fs.Int("small-cycles", 2000, "cycles per small scenario")
	largeCycles := fs.Int("large-cycles", 1500, "cycles per large scenario")
	fs.Parse(args)
	err := accept.Verify(*smallN, *largeN, *smallCycles, *largeCycles, func(format string, a ...any) {
		log.Printf(format, a...)
	})
	if err != nil {
		log.Fatalf("VERIFY FAILED: %v", err)
	}
	log.Printf("VERIFY OK: all scenarios consistent with brute force, all schedules packet-exact over the simulated cycles")
}
