// Package gen creates deterministic random scenarios for testing and the demo
// corpus. Every scenario is fully determined by its seed, so the acceptance
// corpus can be regenerated bit-for-bit.
package gen

import (
	"fmt"
	"math/rand"

	"tassched/internal/model"
)

// Profile selects a family of scenario shapes.
type Profile struct {
	Name string
	// Nodes is the switch count range.
	MinNodes, MaxNodes int
	// Flows is the control-flow count range.
	MinFlows, MaxFlows int
	// PeriodsNs is the pool flow periods are drawn from.
	PeriodsNs []int64
	// FrameBits is the pool of frame sizes.
	FrameBits []int64
	// LinkBpsChoices is the pool of link rates.
	LinkBpsChoices []int64
	// QueueCount is the per-port queue count.
	Queues int
	// MaxHops bounds switch hops; 0 means use the graph diameter.
	MaxHops int
	// DeadlineSlack [min,max] multiplier applied to the minimum latency.
	MinDeadlineMult, MaxDeadlineMult float64
	// SkewNs is the maximum per-switch clock skew.
	SkewNs int64
	// TickNs is the gate granularity.
	TickNs int64
	// BackdropBits is the background packet size.
	BackdropBits int64
	BackdropBps  int64
	// Tree makes the topology a tree (unique paths) instead of a random
	// connected graph.
	Tree bool
	// ExtraLinks is the number of random extra links in non-tree topologies.
	ExtraLinks int
}

// Small is the profile used for brute-force cross-checks: tiny, few flows,
// short periods so exhaustive search is tractable.
func Small() Profile {
	return Profile{
		Name: "small", MinNodes: 2, MaxNodes: 4, MinFlows: 1, MaxFlows: 3,
		PeriodsNs:      []int64{100_000, 200_000},
		FrameBits:      []int64{1000, 1500},
		LinkBpsChoices: []int64{1_000_000_000},
		Queues:         2, MaxHops: 3,
		MinDeadlineMult: 1.0, MaxDeadlineMult: 1.6,
		SkewNs: 200, TickNs: 1000, BackdropBits: 12000, BackdropBps: 2_000_000,
		Tree: false, ExtraLinks: 1,
	}
}

// Medium is the acceptance profile: a few dozen topologies and flow sets.
func Medium() Profile {
	return Profile{
		Name: "medium", MinNodes: 4, MaxNodes: 9, MinFlows: 4, MaxFlows: 9,
		PeriodsNs:      []int64{100_000, 200_000, 400_000},
		FrameBits:      []int64{1000, 1500, 2000},
		LinkBpsChoices: []int64{1_000_000_000},
		Queues:         4, MaxHops: 5,
		MinDeadlineMult: 1.05, MaxDeadlineMult: 1.8,
		SkewNs: 500, TickNs: 1000, BackdropBits: 12000, BackdropBps: 10_000_000,
		Tree: false, ExtraLinks: 3,
	}
}

// Industrial is a plausible desalination-plant automation network: a
// ring/backbone of switches, long frames, tight periods.
func Industrial() Profile {
	return Profile{
		Name: "industrial", MinNodes: 6, MaxNodes: 12, MinFlows: 6, MaxFlows: 14,
		PeriodsNs:      []int64{125_000, 250_000, 500_000, 1_000_000},
		FrameBits:      []int64{1000, 1500},
		LinkBpsChoices: []int64{1_000_000_000},
		Queues:         4, MaxHops: 6,
		MinDeadlineMult: 1.1, MaxDeadlineMult: 2.2,
		SkewNs: 1000, TickNs: 1000, BackdropBits: 12000, BackdropBps: 50_000_000,
		Tree: false, ExtraLinks: 4,
	}
}

// Generate makes one scenario from a seed.
func Generate(seed int64, p Profile) model.Scenario {
	r := rand.New(rand.NewSource(seed))
	nNodes := p.MinNodes
	if p.MaxNodes > p.MinNodes {
		nNodes += r.Intn(p.MaxNodes - p.MinNodes + 1)
	}
	nodes := make([]model.Node, nNodes)
	for i := range nodes {
		nodes[i] = model.Node{
			ID:        fmt.Sprintf("sw%d", i),
			ProcessNs: int64(2+r.Intn(6)) * 1000,
			Queues:    p.Queues,
			MaxSkewNs: p.SkewNs,
		}
	}
	links := buildTopology(r, nodes, p)
	sc := model.Scenario{
		Topology:     model.Topology{Nodes: nodes, Links: links},
		BackdropBits: p.BackdropBits, BackdropBps: p.BackdropBps,
		GuardNs: 100, EndpointSkewNs: 100, TickNs: p.TickNs,
	}
	sc.Flows = buildFlows(r, sc, p)
	return sc
}

func buildTopology(r *rand.Rand, nodes []model.Node, p Profile) []model.Link {
	var links []model.Link
	seen := map[[2]int]bool{}
	add := func(a, b int) {
		if a == b || seen[[2]int{a, b}] || seen[[2]int{b, a}] {
			return
		}
		seen[[2]int{a, b}] = true
		bps := p.LinkBpsChoices[r.Intn(len(p.LinkBpsChoices))]
		links = append(links, model.Link{
			ID: fmt.Sprintf("L%d-%d", a, b), From: nodes[a].ID, To: nodes[b].ID,
			Bps: bps, PropNs: int64(200 + r.Intn(5)*100),
			OverheadBits: 160,
		})
	}
	// A tree over a random node order guarantees connectivity.
	perm := r.Perm(len(nodes))
	for i := 1; i < len(perm); i++ {
		parent := perm[r.Intn(i)]
		add(perm[i], parent)
	}
	if !p.Tree {
		for k := 0; k < p.ExtraLinks; k++ {
			a, b := r.Intn(len(nodes)), r.Intn(len(nodes))
			add(a, b)
		}
	}
	return links
}

func buildFlows(r *rand.Rand, sc model.Scenario, p Profile) []model.Flow {
	idx, err := model.BuildIndex(sc.Topology)
	if err != nil {
		panic(err)
	}
	adj := map[string][]string{}
	for _, l := range sc.Topology.Links {
		adj[l.From] = append(adj[l.From], l.To)
		adj[l.To] = append(adj[l.To], l.From)
	}
	nFlows := p.MinFlows
	if p.MaxFlows > p.MinFlows {
		nFlows += r.Intn(p.MaxFlows - p.MinFlows + 1)
	}
	var flows []model.Flow
	used := map[string]int{}
	// Bound the retry loop: a 2-switch topology has very few distinct paths,
	// so a tight profile can otherwise retry for ever.
	attempts := 0
	for len(flows) < nFlows && attempts < 4000 {
		attempts++
		start := fmt.Sprintf("sw%d", r.Intn(len(sc.Topology.Nodes)))
		end := fmt.Sprintf("sw%d", r.Intn(len(sc.Topology.Nodes)))
		if start == end {
			continue
		}
		path, ok := shortestPath(adj, start, end)
		if !ok || len(path) < 2 {
			continue
		}
		// Truncate to at most MaxHops switch hops by picking a prefix.
		maxLen := len(path)
		if p.MaxHops > 0 && maxLen > p.MaxHops+1 {
			maxLen = p.MaxHops + 1
		}
		nodes := path[:maxLen]
		start, end = nodes[0], nodes[len(nodes)-1]
		// Allow at most 3 flows per identical (src,dst) pair, so overlapping
		// flows exercise contention without the generator stalling.
		key := start + ">" + end
		if used[key] >= 3 {
			continue
		}
		period := p.PeriodsNs[r.Intn(len(p.PeriodsNs))]
		id := fmt.Sprintf("f%d", len(flows))
		f := model.Flow{
			ID: id, Start: start, End: end, Path: append([]string(nil), nodes[1:len(nodes)-1]...),
			SrcBps: 1_000_000_000, SrcPropNs: 1000, DstBps: 1_000_000_000, DstPropNs: 1000,
			FrameBits:      p.FrameBits[r.Intn(len(p.FrameBits))],
			PeriodNs:       period,
			OffsetNs:       int64(r.Intn(int(period/p.TickNs))) * p.TickNs,
			JitterBudgetNs: 0,
		}
		// Deadline must be >= the minimum latency the gate grid can realise,
		// which is the raw minimum rounded up hop by hop, plus the final
		// hop's clock-skew padding that is held back as deadline headroom.
		lat := gridMinLatency(idx, f, p.TickNs)
		pad := pathPad(idx, f, sc.GuardNs, sc.EndpointSkewNs, p.TickNs)
		base := lat + pad
		mult := p.MinDeadlineMult + r.Float64()*(p.MaxDeadlineMult-p.MinDeadlineMult)
		d := int64(float64(base) * mult)
		d = roundUpLocal(d, p.TickNs)
		if d < base {
			d = roundUpLocal(base, p.TickNs)
		}
		if d > period {
			continue
		}
		f.DeadlineNs = d
		flows = append(flows, f)
	}
	return flows
}

// gridMinLatency is the smallest end-to-end latency achievable when every
// stage start must be a multiple of tick. It mirrors the scheduler's greedy
// chain so the generated deadlines are physically realisable.
func gridMinLatency(idx *model.Index, f model.Flow, tick int64) int64 {
	nodes := f.Nodes()
	src := model.Link{Bps: f.SrcBps, PropNs: f.SrcPropNs}
	dst := model.Link{Bps: f.DstBps, PropNs: f.DstPropNs}
	// base times, matching model.resolveOne.
	var bases []int64
	ready := src.TxTimeNs(f.FrameBits) + src.PropNs + idx.Nodes[f.Start].ProcessNs
	for i := 0; i+1 < len(nodes); i++ {
		l, _ := idx.Link(nodes[i], nodes[i+1])
		bases = append(bases, ready)
		ready += l.TxTimeNs(f.FrameBits) + l.PropNs + idx.Nodes[nodes[i+1]].ProcessNs
	}
	bases = append(bases, ready)
	var prevRel int64
	for i := range bases {
		lower := bases[i]
		if i > 0 {
			lower = prevRel + (bases[i] - bases[i-1])
		}
		prevRel = roundUpLocal(lower, tick)
	}
	last := bases[len(bases)-1]
	tail := dst.TxTimeNs(f.FrameBits) + dst.PropNs
	return prevRel + tail + (minLatency(idx, f) - (last + tail))
}

// pathPad is the clock-skew padding of a flow's final stage, matching the
// scheduler: cumulative skew over every switch the frame crosses, rounded up
// to the gate grid.
func pathPad(idx *model.Index, f model.Flow, guard, endpointSkew, tick int64) int64 {
	cum := guard + endpointSkew
	for _, n := range f.Nodes() {
		cum += idx.Nodes[n].MaxSkewNs
	}
	return roundUpLocal(cum, tick)
}

func roundUpLocal(v, step int64) int64 {
	if step <= 1 || v%step == 0 {
		return v
	}
	return v + (step - v%step)
}

func minLatency(idx *model.Index, f model.Flow) int64 {
	nodes := f.Nodes()
	src := model.Link{Bps: f.SrcBps, PropNs: f.SrcPropNs}
	dst := model.Link{Bps: f.DstBps, PropNs: f.DstPropNs}
	total := src.TxTimeNs(f.FrameBits) + src.PropNs + idx.Nodes[f.Start].ProcessNs
	for i := 0; i+1 < len(nodes); i++ {
		l, _ := idx.Link(nodes[i], nodes[i+1])
		total += l.TxTimeNs(f.FrameBits) + l.PropNs + idx.Nodes[nodes[i+1]].ProcessNs
	}
	total += dst.TxTimeNs(f.FrameBits) + dst.PropNs
	return total
}

func shortestPath(adj map[string][]string, s, t string) ([]string, bool) {
	prev := map[string]string{s: ""}
	queue := []string{s}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		if u == t {
			break
		}
		nbrs := append([]string(nil), adj[u]...)
		// Sort for determinism.
		for i := 1; i < len(nbrs); i++ {
			for j := i; j > 0 && nbrs[j] < nbrs[j-1]; j-- {
				nbrs[j], nbrs[j-1] = nbrs[j-1], nbrs[j]
			}
		}
		for _, v := range nbrs {
			if _, ok := prev[v]; !ok {
				prev[v] = u
				queue = append(queue, v)
			}
		}
	}
	if _, ok := prev[t]; !ok {
		return nil, false
	}
	var path []string
	for u := t; u != ""; u = prev[u] {
		path = append(path, u)
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	return path, true
}

// Brute is the profile for exhaustive cross-checking: a 2-switch network, 2-3
// flows, a small hyper-period and a coarse gate grid, so a complete search
// over all offsets and stage starts is tractable. Deadlines are tight enough
// that a good fraction of seeds are genuinely infeasible.
func Brute() Profile {
	return Profile{
		Name: "brute", MinNodes: 2, MaxNodes: 3, MinFlows: 2, MaxFlows: 3,
		PeriodsNs:      []int64{50_000, 100_000},
		FrameBits:      []int64{4000, 8000},
		LinkBpsChoices: []int64{1_000_000_000},
		Queues:         2, MaxHops: 2,
		MinDeadlineMult: 1.0, MaxDeadlineMult: 1.25,
		SkewNs: 200, TickNs: 10_000, BackdropBits: 2000, BackdropBps: 2_000_000,
		Tree: false, ExtraLinks: 1,
	}
}

// Stress pushes control load near saturation: many flows sharing few ports,
// tight deadlines and a coarser grid. Many seeds are infeasible; it exists to
// confirm the solver never reports a table that is not one.
func Stress() Profile {
	return Profile{
		Name: "stress", MinNodes: 3, MaxNodes: 6, MinFlows: 6, MaxFlows: 11,
		PeriodsNs:      []int64{100_000, 200_000},
		FrameBits:      []int64{2000, 4000, 8000},
		LinkBpsChoices: []int64{1_000_000_000},
		Queues:         4, MaxHops: 3,
		MinDeadlineMult: 1.0, MaxDeadlineMult: 1.5,
		SkewNs: 500, TickNs: 2000, BackdropBits: 4000, BackdropBps: 100_000_000,
		Tree: true,
	}
}
