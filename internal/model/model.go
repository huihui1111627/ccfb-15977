// Package model defines the network and traffic model shared by the
// scheduler, the cycle-accurate packet simulator and the web viewer.
//
// All times are integer nanoseconds (int64). Link rates are bits per second.
// Every arithmetic step in the scheduler and the simulator is integer, so a
// schedule and the packet trace it produces are exactly reproducible.
package model

import "fmt"

// Node is a store-and-forward Ethernet switch. Talkers and listeners are not
// nodes; each Flow names an entry switch, an exit switch, and the access-link
// parameters on both sides.
type Node struct {
	ID string `json:"id"`
	// ProcessNs is the fixed internal forwarding latency of the switch. It is
	// charged once per hop: after the frame is fully received the switch
	// waits ProcessNs, then the frame becomes eligible for transmission on
	// the egress port.
	ProcessNs int64 `json:"process_ns"`
	// Queues is the number of egress queues per port. Queue 0 carries
	// time-triggered control traffic; queue 1 carries background traffic.
	// Remaining queues exist on the hardware but stay closed in the table.
	Queues int `json:"queues"`
	// MaxSkewNs is the worst-case clock difference between this switch's
	// local time and the reference clock. The scheduler pads every gate open
	// and close instant for a switch by this amount, so a frame that arrives
	// at the edge of its window on either side is still covered.
	MaxSkewNs int64 `json:"max_skew_ns"`
}

// Link is a full-duplex physical link. Only From->To is stored; BuildIndex
// synthesises the reverse direction with the same capacity and propagation.
type Link struct {
	ID   string `json:"id"`
	From string `json:"from"`
	To   string `json:"to"`
	// Bps is the link capacity in bits per second.
	Bps int64 `json:"bps"`
	// PropNs is the one-way propagation delay.
	PropNs int64 `json:"prop_ns"`
	// OverheadBits is added to every frame's length on this link (preamble,
	// inter-frame gap, VLAN tag, ...).
	OverheadBits int64 `json:"overhead_bits"`
}

// Port identifies an egress queue on a switch port. A switch port faces one
// neighbour (a switch or, for access stages, "lis:<flow>"), so two flows only
// contend when both Node and Toward match.
type Port struct {
	Node   string `json:"node"`
	Toward string `json:"toward"`
	Queue  int    `json:"queue"`
}

func (p Port) String() string { return fmt.Sprintf("%s->%s/q%d", p.Node, p.Toward, p.Queue) }

// PhysPort is the port identity without the queue.
type PhysPort struct{ Node, Toward string }

func (p Port) Phys() PhysPort { return PhysPort{p.Node, p.Toward} }

// Flow is one periodic time-triggered control flow.
//
//	A frame visits Start, Path[0..n-1], End, then the listener:
//
//	talker --src--> Start --l0--> Path[0] ... Path[n-1] --ln--> End --dst--> listener
//
// Cycle k is emitted by the talker at OffsetNs + k*PeriodNs and must be
// delivered to the listener by OffsetNs + k*PeriodNs + DeadlineNs. The
// schedule is a single table that repeats every hyper-period, so every cycle
// of the flow uses the same relative timings; the deadline is therefore
// enforced on the cycle's own window and jitter is exactly zero by
// construction.
type Flow struct {
	ID        string   `json:"id"`
	Start     string   `json:"start"` // first switch (uplink from talker)
	End       string   `json:"end"`   // last switch (downlink to listener)
	Path      []string `json:"path"`  // intermediate switches, in order
	SrcBps    int64    `json:"src_bps"`
	SrcPropNs int64    `json:"src_prop_ns"`
	DstBps    int64    `json:"dst_bps"`
	DstPropNs int64    `json:"dst_prop_ns"`
	// FrameBits is the L2 frame length in bits including FCS.
	FrameBits  int64 `json:"frame_bits"`
	PeriodNs   int64 `json:"period_ns"`
	DeadlineNs int64 `json:"deadline_ns"`
	// OffsetNs is the phase of the flow within the hyper-period. The
	// scheduler may shift it (it records DeliveredOffsetNs) to make a table
	// feasible or to preserve existing reservations; the talker reads the
	// computed offset from the table.
	OffsetNs int64 `json:"offset_ns"`
	// JitterBudgetNs is the maximum allowed (max-min) end-to-end delay over
	// cycles. The schedule design keeps it at 0; it is validated against the
	// measured value.
	JitterBudgetNs int64 `json:"jitter_budget_ns"`
}

// Nodes returns Start, intermediates, End in order. len >= 2.
func (f Flow) Nodes() []string {
	out := make([]string, 0, len(f.Path)+2)
	out = append(out, f.Start)
	out = append(out, f.Path...)
	out = append(out, f.End)
	return out
}

// HopEgress returns the switch IDs whose egress port carries each hop.
// len == len(Path)+1. A flow with Path=[A] between S and E queues at S on hop
// 0 (S->A) and at A on hop 1 (A->E); the final switch E only forwards onto
// the listener access link and does not queue for this flow.
func (f Flow) HopEgress() []string {
	out := make([]string, 0, len(f.Path)+1)
	out = append(out, f.Start)
	out = append(out, f.Path...)
	return out
}

// Topology is the full network description.
type Topology struct {
	Nodes []Node `json:"nodes"`
	Links []Link `json:"links"`
}

type linkKey struct{ From, To string }

// Index provides fast, validated lookups over a Topology.
type Index struct {
	Topo  Topology
	Nodes map[string]Node
	// Links maps a directed (from,to) pair to its descriptor.
	Links map[linkKey]Link
	// Ports lists every egress queue in deterministic order.
	Ports []Port
}

// BuildIndex validates the topology and returns lookup tables.
func BuildIndex(t Topology) (*Index, error) {
	idx := &Index{Topo: t, Nodes: map[string]Node{}, Links: map[linkKey]Link{}}
	for _, n := range t.Nodes {
		if n.ID == "" {
			return nil, fmt.Errorf("topology: node with empty id")
		}
		if _, dup := idx.Nodes[n.ID]; dup {
			return nil, fmt.Errorf("topology: duplicate node %q", n.ID)
		}
		if n.Queues < 2 {
			// One queue for background traffic and at least one for
			// time-triggered control traffic.
			return nil, fmt.Errorf("topology: node %q has %d queues, need at least 2", n.ID, n.Queues)
		}
		if n.ProcessNs < 0 || n.MaxSkewNs < 0 {
			return nil, fmt.Errorf("topology: node %q has negative delay", n.ID)
		}
		idx.Nodes[n.ID] = n
	}
	for _, l := range t.Links {
		if l.Bps <= 0 {
			return nil, fmt.Errorf("topology: link %q has non-positive rate", l.ID)
		}
		if l.PropNs < 0 || l.OverheadBits < 0 {
			return nil, fmt.Errorf("topology: link %q has negative delay/overhead", l.ID)
		}
		if _, ok := idx.Nodes[l.From]; !ok {
			return nil, fmt.Errorf("topology: link %q references unknown node %q", l.ID, l.From)
		}
		if _, ok := idx.Nodes[l.To]; !ok {
			return nil, fmt.Errorf("topology: link %q references unknown node %q", l.ID, l.To)
		}
		if l.From == l.To {
			return nil, fmt.Errorf("topology: link %q is a self loop", l.ID)
		}
		if _, dup := idx.Links[linkKey{l.From, l.To}]; dup {
			return nil, fmt.Errorf("topology: link %q duplicates node pair", l.ID)
		}
		if _, dup := idx.Links[linkKey{l.To, l.From}]; dup {
			return nil, fmt.Errorf("topology: link %q duplicates node pair", l.ID)
		}
		idx.Links[linkKey{l.From, l.To}] = l
		rev := l
		rev.From, rev.To = l.To, l.From
		idx.Links[linkKey{l.To, l.From}] = rev
	}
	for _, n := range t.Nodes {
		for q := 0; q < n.Queues; q++ {
			idx.Ports = append(idx.Ports, Port{Node: n.ID, Queue: q})
		}
	}
	return idx, nil
}

// Link returns the directed link u->v.
func (idx *Index) Link(u, v string) (Link, bool) {
	l, ok := idx.Links[linkKey{u, v}]
	return l, ok
}

// TxTimeNs returns the time to serialise nbits over the directed link,
// including per-frame overhead, rounded up. A frame cannot leave before it is
// fully clocked out.
func (l Link) TxTimeNs(nbits int64) int64 {
	bits := nbits + l.OverheadBits
	v := bits * 1_000_000_000
	if v%l.Bps == 0 {
		return v / l.Bps
	}
	return v/l.Bps + 1
}

// Scenario bundles a network and its traffic.
type Scenario struct {
	Topology Topology `json:"topology"`
	Flows    []Flow   `json:"flows"`
	// BackdropBits is the length of a background packet offered to the
	// background queue. The table must never have a control frame's
	// transmission interval overlap a background packet on the same port, so
	// every control reservation keeps a guard of BackdropBits' serialisation
	// time on its leading edge.
	BackdropBits int64 `json:"backdrop_bits"`
	// BackdropBps is the sustained offered background rate per port used by
	// the simulator and the viewer's utilisation panels.
	BackdropBps int64 `json:"backdrop_bps"`
	// GuardNs is extra slack added on top of the per-switch clock skew and
	// the background guard at every gate boundary.
	GuardNs int64 `json:"guard_ns"`
	// EndpointSkewNs is the worst-case clock error of the talkers and
	// listeners relative to the reference clock.
	EndpointSkewNs int64 `json:"endpoint_skew_ns"`
	// TickNs is the gate-control event granularity. Offsets and per-hop start
	// times are multiples of it, as are the rounded guard widths.
	TickNs int64 `json:"tick_ns"`
}

// HyperPeriodNs returns the least common multiple of all flow periods, which
// is the table's repeat length. Returns 0 if the LCM overflows or a period is
// invalid.
func HyperPeriodNs(flows []Flow) int64 {
	if len(flows) == 0 {
		return 0
	}
	l := int64(1)
	for _, f := range flows {
		if f.PeriodNs <= 0 {
			return 0
		}
		p := l / gcd(l, f.PeriodNs)
		if p > (1<<62)/f.PeriodNs {
			return 0
		}
		l = p * f.PeriodNs
	}
	return l
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
