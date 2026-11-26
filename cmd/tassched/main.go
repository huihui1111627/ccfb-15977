// Command tassched schedules time-triggered control flows over a switched
// Ethernet and serves an interactive timetable viewer.
//
// Usage:
//
//	tassched serve [-addr :8080]
//	tassched solve -scenario file.json [-json out] [-sim cycles]
//	tassched gen -seed 1 -profile medium [-out file.json]
//	tassched verify [-seeds 200]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"

	"tassched/internal/gen"
	"tassched/internal/model"
	"tassched/internal/sched"
	"tassched/internal/sim"
	"tassched/internal/verify"
	"tassched/internal/web"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		cmdServe(os.Args[2:])
	case "solve":
		cmdSolve(os.Args[2:])
	case "gen":
		cmdGen(os.Args[2:])
	case "verify":
		cmdVerify(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `tassched — time-triggered schedules for switched Ethernet

Commands:
  serve   start the timetable viewer server
  solve   schedule one scenario file and print/emit JSON
  gen     generate a scenario from a seed and profile
  verify  run the exhaustive cross-check and simulator over a seed corpus

Profiles: medium, industrial, stress, brute, small`)
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	fs.Parse(args)
	srv := web.NewServer()
	fmt.Printf("timetable viewer on http://localhost%s\n", *addr)
	if err := http.ListenAndServe(*addr, srv.Handler()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func profileByName(name string) (gen.Profile, bool) {
	switch name {
	case "medium":
		return gen.Medium(), true
	case "industrial":
		return gen.Industrial(), true
	case "brute":
		return gen.Brute(), true
	case "small":
		return gen.Small(), true
	case "stress":
		return gen.Stress(), true
	}
	return gen.Profile{}, false
}

func cmdGen(args []string) {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	seed := fs.Int64("seed", 1, "seed")
	profile := fs.String("profile", "medium", "profile name")
	out := fs.String("out", "", "output file (default stdout)")
	fs.Parse(args)
	p, ok := profileByName(*profile)
	if !ok {
		fatal("unknown profile %q", *profile)
	}
	sc := gen.Generate(*seed, p)
	b, _ := json.MarshalIndent(sc, "", "  ")
	writeOut(*out, b)
}

func cmdSolve(args []string) {
	fs := flag.NewFlagSet("solve", flag.ExitOnError)
	scFile := fs.String("scenario", "", "scenario JSON file")
	profile := fs.String("profile", "", "generate from a profile instead of a file")
	seed := fs.Int64("seed", 1, "seed for -profile")
	cycles := fs.Int("sim", 0, "if >0, run the simulator for this many cycles")
	jsonOut := fs.String("json", "", "write the full viewer payload here")
	fs.Parse(args)
	var sc model.Scenario
	if *scFile != "" {
		b, err := os.ReadFile(*scFile)
		if err != nil {
			fatal("%v", err)
		}
		if err := json.Unmarshal(b, &sc); err != nil {
			fatal("%v", err)
		}
	} else if *profile != "" {
		p, ok := profileByName(*profile)
		if !ok {
			fatal("unknown profile %q", *profile)
		}
		sc = gen.Generate(*seed, p)
	} else {
		fatal("need -scenario or -profile")
	}
	res, err := sched.Solve(sc, sched.Options{MaxRestarts: 8, MaxNodes: 200000})
	if err != nil {
		fatal("%v", err)
	}
	printSummary(os.Stdout, sc, res)
	if *cycles > 0 && res.Feasible {
		simRes, err := sim.Run(sc, res, sim.Options{Cycles: *cycles, Background: true})
		if err != nil {
			fatal("sim: %v", err)
		}
		fmt.Printf("\nsimulator (%d cycles): mismatches=%d deadline-misses=%d overlaps=%d bg-collisions=%d max-jitter=%dns\n",
			*cycles, simRes.Mismatches, simRes.DeadlinesMissed, simRes.ControlOverlaps,
			simRes.BackgroundCollisions, simRes.MaxJitterNs)
		if simRes.FirstMismatch != "" {
			fmt.Printf("  first mismatch: %s\n", simRes.FirstMismatch)
		}
	}
	if *jsonOut != "" {
		p := web.BuildPayload(*profile, *seed, sc, res, nil)
		b, _ := json.MarshalIndent(p, "", "  ")
		writeOut(*jsonOut, b)
	}
}

func printSummary(w io.Writer, sc model.Scenario, res *sched.Result) {
	fmt.Fprintf(w, "hyper-period %d ns, %d flows, feasible=%v\n", res.H, len(res.Flows), res.Feasible)
	if len(res.Unscheduled) > 0 {
		fmt.Fprintf(w, "unscheduled: %v\n", res.Unscheduled)
	}
	fmt.Fprintf(w, "%-10s %10s %10s %10s %10s %10s\n", "flow", "period", "deadline", "offset", "latency", "slack")
	for _, f := range res.Flows {
		fmt.Fprintf(w, "%-10s %10d %10d %10d %10d %10d\n",
			f.ID, f.PeriodNs, f.DeadlineNs, f.OffsetNs, f.LatencyNs, f.SlackNs)
	}
	s := res.Stats
	fmt.Fprintf(w, "ports=%d control=%.2f%% margin=%.2f%% reserved=%.2f%% max-fragments=%d largest-gap=%dns\n",
		s.Ports, 100*float64(s.ControlTxNs)/float64(max64(s.PortNs, 1)),
		100*float64(s.MarginNs)/float64(max64(s.PortNs, 1)),
		s.UtilisationPct, s.MaxFragments, s.LargestGapNs)
}

func cmdVerify(args []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	seeds := fs.Int("seeds", 200, "how many seeds to check")
	profile := fs.String("profile", "brute", "profile")
	simCycles := fs.Int("sim-cycles", 1000, "simulator cycles per seed")
	fs.Parse(args)
	p, ok := profileByName(*profile)
	if !ok {
		fatal("unknown profile %q", *profile)
	}
	fail := 0
	for seed := int64(1); seed <= int64(*seeds); seed++ {
		sc := gen.Generate(seed, p)
		inst, err := verify.BuildInstance(sc)
		if err != nil {
			fmt.Printf("seed %d: build: %v\n", seed, err)
			fail++
			continue
		}
		bf, _, err := verify.ExhaustiveFeasible(inst, 8_000_000)
		if err != nil {
			fmt.Printf("seed %d: exhaustive: %v\n", seed, err)
			fail++
			continue
		}
		res, serr := sched.Solve(sc, sched.Options{MaxRestarts: 8, MaxNodes: 200000})
		solverFeasible := serr == nil && res.Feasible
		if solverFeasible != bf {
			fmt.Printf("seed %d: MISMATCH solver=%v exhaustive=%v\n", seed, solverFeasible, bf)
			fail++
			continue
		}
		if solverFeasible {
			rep := verify.CheckTable(inst, res)
			if !rep.OK {
				fmt.Printf("seed %d: table check: %v\n", seed, rep.Problems)
				fail++
				continue
			}
			sr, err := sim.Run(sc, res, sim.Options{Cycles: *simCycles, Background: true})
			if err != nil {
				fmt.Printf("seed %d: sim: %v\n", seed, err)
				fail++
				continue
			}
			if sr.Mismatches+sr.DeadlinesMissed+sr.ControlOverlaps+sr.BackgroundCollisions != 0 {
				fmt.Printf("seed %d: sim failures m=%d d=%d o=%d c=%d\n",
					seed, sr.Mismatches, sr.DeadlinesMissed, sr.ControlOverlaps, sr.BackgroundCollisions)
				fail++
			}
		}
	}
	if fail > 0 {
		fmt.Printf("FAILED: %d seeds\n", fail)
		os.Exit(1)
	}
	fmt.Printf("OK: %d seeds, exhaustive verdict agrees and every table simulates exactly\n", *seeds)
}

func writeOut(path string, b []byte) {
	if path == "" || path == "-" {
		os.Stdout.Write(b)
		os.Stdout.Write([]byte("\n"))
		return
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		fatal("%v", err)
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
