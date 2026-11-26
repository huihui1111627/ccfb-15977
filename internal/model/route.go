package model

import (
	"fmt"
	"sort"
)

// Stage is one transmission a flow performs. A flow with k switch-to-switch
// hops has k+1 stages: one per switch egress port along the path, plus a
// final transmission on the listener access link.
//
// Stage i (i<k) is the frame leaving switch Nodes[i] toward Nodes[i+1].
// Stage k is the frame leaving switch Nodes[k] (the flow's End switch) toward
// the listener.
type Stage struct {
	Index int `json:"index"`
	// Port is the egress port the frame uses. Queue is always 0 for control
	// traffic; the scheduler adds the queue index when it builds the GCL.
	Port Port `json:"port"`
	// Link is the physical link this stage transmits on.
	Link   Link   `json:"-"`
	LinkID string `json:"link_id"`
	// TxNs is the frame serialisation time on Link.
	TxNs int64 `json:"tx_ns"`
	// OffsetNs is the earliest time this stage may start, measured from the
	// flow's release at the talker. It is the sum of all serialisation,
	// propagation and processing delays from the talker up to the moment the
	// frame is fully received and processed by this stage's switch.
	OffsetNs int64 `json:"offset_ns"`
}

// Route is the resolved per-hop plan for one flow.
type Route struct {
	FlowID string  `json:"flow_id"`
	Stages []Stage `json:"stages"`
	// LatencyNs is the minimum end-to-end latency: the last stage's offset
	// plus its serialisation and the final propagation to the listener.
	LatencyNs int64 `json:"latency_ns"`
	// ArrivalOffsetNs is the listener arrival time measured from the flow's
	// release: Offset of last stage + TxNs + final propagation.
	ArrivalOffsetNs int64 `json:"arrival_offset_ns"`
}

// ResolveRoutes validates every flow against the topology and computes its
// stage chain. The result is deterministic for a given (topology, flows).
func ResolveRoutes(idx *Index, flows []Flow) ([]Route, error) {
	routes := make([]Route, 0, len(flows))
	seen := map[string]bool{}
	for _, f := range flows {
		if seen[f.ID] {
			return nil, fmt.Errorf("flow %q: duplicate id", f.ID)
		}
		seen[f.ID] = true
		if err := validateFlow(idx, f); err != nil {
			return nil, fmt.Errorf("flow %q: %w", f.ID, err)
		}
		r, err := resolveOne(idx, f)
		if err != nil {
			return nil, fmt.Errorf("flow %q: %w", f.ID, err)
		}
		routes = append(routes, r)
	}
	return routes, nil
}

func resolveOne(idx *Index, f Flow) (Route, error) {
	nodes := f.Nodes()
	srcLink := Link{
		ID: f.ID + ":access-src", From: "talker:" + f.ID, To: f.Start,
		Bps: f.SrcBps, PropNs: f.SrcPropNs,
	}
	dstLink := Link{
		ID: f.ID + ":access-dst", From: f.End, To: "listener:" + f.ID,
		Bps: f.DstBps, PropNs: f.DstPropNs,
	}
	r := Route{FlowID: f.ID}

	// Accumulated time until the frame is ready to be transmitted at the
	// current stage, measured from the talker release.
	ready := srcLink.TxTimeNs(f.FrameBits) + srcLink.PropNs + idx.Nodes[f.Start].ProcessNs

	// Switch-to-switch hops.
	for i := 0; i+1 < len(nodes); i++ {
		l, ok := idx.Link(nodes[i], nodes[i+1])
		if !ok {
			return r, fmt.Errorf("no link %s->%s", nodes[i], nodes[i+1])
		}
		tx := l.TxTimeNs(f.FrameBits)
		r.Stages = append(r.Stages, Stage{
			Index:    i,
			Port:     Port{Node: nodes[i], Toward: nodes[i+1], Queue: 0},
			Link:     l,
			LinkID:   l.ID,
			TxNs:     tx,
			OffsetNs: ready,
		})
		ready += tx + l.PropNs + idx.Nodes[nodes[i+1]].ProcessNs
	}
	// Listener access transmission, out of the last switch.
	dstTx := dstLink.TxTimeNs(f.FrameBits)
	r.Stages = append(r.Stages, Stage{
		Index:    len(r.Stages),
		Port:     Port{Node: f.End, Toward: "lis:" + f.ID, Queue: 0},
		Link:     dstLink,
		LinkID:   dstLink.ID,
		TxNs:     dstTx,
		OffsetNs: ready,
	})
	r.ArrivalOffsetNs = ready + dstTx + dstLink.PropNs
	r.LatencyNs = r.ArrivalOffsetNs
	return r, nil
}

func validateFlow(idx *Index, f Flow) error {
	if f.PeriodNs <= 0 {
		return fmt.Errorf("period must be positive")
	}
	if f.DeadlineNs <= 0 {
		return fmt.Errorf("deadline must be positive")
	}
	if f.FrameBits <= 0 {
		return fmt.Errorf("frame_bits must be positive")
	}
	if f.OffsetNs < 0 || f.OffsetNs >= f.PeriodNs {
		return fmt.Errorf("offset must be in [0, period)")
	}
	if f.SrcBps <= 0 || f.DstBps <= 0 {
		return fmt.Errorf("endpoint access rates must be positive")
	}
	nodes := f.Nodes()
	if len(nodes) < 2 {
		return fmt.Errorf("flow needs at least 2 switches")
	}
	seenNode := map[string]bool{}
	for _, n := range nodes {
		if _, ok := idx.Nodes[n]; !ok {
			return fmt.Errorf("unknown node %q", n)
		}
		if seenNode[n] {
			return fmt.Errorf("path revisits node %q", n)
		}
		seenNode[n] = true
	}
	for i := 0; i+1 < len(nodes); i++ {
		if _, ok := idx.Link(nodes[i], nodes[i+1]); !ok {
			return fmt.Errorf("no link %s->%s", nodes[i], nodes[i+1])
		}
	}
	return nil
}

// SortedPorts returns ports in deterministic order.
func SortedPorts(ports []Port) []Port {
	out := append([]Port(nil), ports...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Node != out[j].Node {
			return out[i].Node < out[j].Node
		}
		if out[i].Toward != out[j].Toward {
			return out[i].Toward < out[j].Toward
		}
		return out[i].Queue < out[j].Queue
	})
	return out
}
