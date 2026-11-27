package model

import (
	"fmt"
	"math/rand"
	"sort"
)

// GenProfile controls the size of generated scenarios.
type GenProfile struct {
	Name        string
	Switches    [2]int // min,max
	HostsPerSw  [2]int
	Flows       [2]int
	Periods     []int64 // ns, chosen per flow
	Sizes       [2]int64
	Rates       []int64
	BgFlows     [2]int
	Margin      int64
	Granularity int64
	DeadlineLo  float64 // deadline = period * U(DeadlineLo, 1.0)
}

var (
	// SmallProfile: tiny hyperperiods so the exhaustive checker can cross-verify.
	SmallProfile = GenProfile{
		Name:        "small",
		Switches:    [2]int{2, 3},
		HostsPerSw:  [2]int{1, 2},
		Flows:       [2]int{2, 4},
		Periods:     []int64{100_000, 200_000},
		Sizes:       [2]int64{64, 128},
		Rates:       []int64{100_000_000, 1_000_000_000},
		BgFlows:     [2]int{1, 3},
		Margin:      1_000,
		Granularity: 1_000,
		DeadlineLo:  0.4,
	}
	// LargeProfile: desalination-plant scale, hyperperiod 1 ms.
	LargeProfile = GenProfile{
		Name:        "large",
		Switches:    [2]int{4, 6},
		HostsPerSw:  [2]int{1, 3},
		Flows:       [2]int{8, 18},
		Periods:     []int64{250_000, 500_000, 1_000_000},
		Sizes:       [2]int64{64, 400},
		Rates:       []int64{100_000_000, 1_000_000_000},
		BgFlows:     [2]int{4, 8},
		Margin:      2_000,
		Granularity: 1_000,
		DeadlineLo:  0.6,
	}
)

// Generate builds a random scenario from a profile with a fixed seed.
func Generate(p GenProfile, seed int64) (*Scenario, error) {
	r := rand.New(rand.NewSource(seed))
	nSw := p.Switches[0] + r.Intn(p.Switches[1]-p.Switches[0]+1)
	sc := &Scenario{
		Name:        fmt.Sprintf("%s-seed%d", p.Name, seed),
		Granularity: p.Granularity,
		ClockMargin: p.Margin,
	}
	// switches
	for i := 0; i < nSw; i++ {
		sc.Nodes = append(sc.Nodes, Node{
			ID:        len(sc.Nodes),
			Name:      fmt.Sprintf("sw%d", i),
			Kind:      SwitchNode,
			ProcDelay: int64(1+r.Intn(4)) * p.Granularity, // 1..4 us
		})
	}
	// switch-switch topology: random spanning tree + a few extra links
	linkRate := func() int64 { return p.Rates[r.Intn(len(p.Rates))] }
	prop := func() int64 { return int64(r.Intn(3)) * 500 } // 0..1 us
	addLink := func(a, b int) {
		sc.Links = append(sc.Links, Link{ID: len(sc.Links), A: a, B: b, RateBps: linkRate(), PropDelay: prop()})
	}
	connected := map[int]bool{0: true}
	for len(connected) < nSw {
		// pick random connected a and unconnected b (sorted for determinism)
		cl := make([]int, 0, len(connected))
		for k := range connected {
			cl = append(cl, k)
		}
		sort.Ints(cl)
		a := cl[r.Intn(len(cl))]
		var b int
		for {
			b = r.Intn(nSw)
			if !connected[b] {
				break
			}
		}
		addLink(a, b)
		connected[b] = true
	}
	extra := r.Intn(nSw)
	for i := 0; i < extra; i++ {
		a, b := r.Intn(nSw), r.Intn(nSw)
		if a == b {
			continue
		}
		dup := false
		for _, l := range sc.Links {
			if (l.A == a && l.B == b) || (l.A == b && l.B == a) {
				dup = true
			}
		}
		if !dup {
			addLink(a, b)
		}
	}
	// hosts
	hosts := []int{}
	for s := 0; s < nSw; s++ {
		n := p.HostsPerSw[0] + r.Intn(p.HostsPerSw[1]-p.HostsPerSw[0]+1)
		for i := 0; i < n; i++ {
			h := len(sc.Nodes)
			sc.Nodes = append(sc.Nodes, Node{ID: h, Name: fmt.Sprintf("h%d", h), Kind: HostNode})
			addLink(s, h)
			hosts = append(hosts, h)
		}
	}
	pickHosts := func() (int, int) {
		for {
			a := hosts[r.Intn(len(hosts))]
			b := hosts[r.Intn(len(hosts))]
			if a != b {
				return a, b
			}
		}
	}
	// control flows
	nF := p.Flows[0] + r.Intn(p.Flows[1]-p.Flows[0]+1)
	for i := 0; i < nF; i++ {
		src, dst := pickHosts()
		per := p.Periods[r.Intn(len(p.Periods))]
		size := p.Sizes[0] + r.Int63n(p.Sizes[1]-p.Sizes[0]+1)
		dl := int64(float64(per) * (p.DeadlineLo + r.Float64()*(1.0-p.DeadlineLo)))
		dl = AlignUp(dl, p.Granularity)
		sc.Flows = append(sc.Flows, Flow{
			ID: i, Name: fmt.Sprintf("ctrl%d", i),
			Src: src, Dst: dst, Period: per, Deadline: dl, Size: size,
		})
	}
	// background flows (video / reports / best effort)
	nB := p.BgFlows[0] + r.Intn(p.BgFlows[1]-p.BgFlows[0]+1)
	for i := 0; i < nB; i++ {
		src, dst := pickHosts()
		rate := linkRate()
		offered := rate / 10 * int64(1+r.Intn(4)) // 10..40% of a link
		sc.BgFlows = append(sc.BgFlows, BgFlow{
			ID: i, Name: fmt.Sprintf("bg%d", i),
			Src: src, Dst: dst, Class: r.Intn(3),
			OfferedBps: offered, MaxSize: 1518,
		})
	}
	if err := sc.Validate(); err != nil {
		return nil, err
	}
	return sc, nil
}
