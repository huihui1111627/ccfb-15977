package verify

import (
	"fmt"
	"sort"

	"tassched/internal/model"
)

// BuildInstance reconstructs the tick-discretised problem from a scenario
// without calling the scheduler. It re-derives the stage chain, the guards and
// the padding from first principles so that the exhaustive checker and the
// scheduler can be compared as two independent implementations of the same
// specification.
func BuildInstance(sc model.Scenario) (Instance, error) {
	idx, err := model.BuildIndex(sc.Topology)
	if err != nil {
		return Instance{}, err
	}
	if sc.TickNs <= 0 {
		return Instance{}, fmt.Errorf("TickNs must be positive")
	}
	H := model.HyperPeriodNs(sc.Flows)
	if H == 0 {
		return Instance{}, fmt.Errorf("bad hyper-period")
	}
	flows := append([]model.Flow(nil), sc.Flows...)
	sort.Slice(flows, func(i, j int) bool { return flows[i].ID < flows[j].ID })
	inst := Instance{H: H, Tick: sc.TickNs}
	for _, f := range flows {
		fi, err := buildFlow(idx, sc, f)
		if err != nil {
			return Instance{}, err
		}
		inst.Flows = append(inst.Flows, fi)
	}
	return inst, nil
}

func buildFlow(idx *model.Index, sc model.Scenario, f model.Flow) (FlowInfo, error) {
	nodes := f.Nodes()
	if len(nodes) < 2 {
		return FlowInfo{}, fmt.Errorf("flow %q: too short", f.ID)
	}
	src := model.Link{Bps: f.SrcBps, PropNs: f.SrcPropNs}
	dst := model.Link{Bps: f.DstBps, PropNs: f.DstPropNs}
	// Time until the frame is ready to start on each switch egress.
	var bases []int64
	var nodesOut, toward []string
	ready := src.TxTimeNs(f.FrameBits) + src.PropNs + idx.Nodes[f.Start].ProcessNs
	cumSkew := sc.GuardNs + sc.EndpointSkewNs
	var pads, bgs, txs []int64
	for i := 0; i+1 < len(nodes); i++ {
		l, ok := idx.Link(nodes[i], nodes[i+1])
		if !ok {
			return FlowInfo{}, fmt.Errorf("flow %q: no link %s->%s", f.ID, nodes[i], nodes[i+1])
		}
		cumSkew += idx.Nodes[nodes[i]].MaxSkewNs
		bases = append(bases, ready)
		nodesOut = append(nodesOut, nodes[i])
		toward = append(toward, nodes[i+1])
		pads = append(pads, ceilTo(cumSkew, sc.TickNs))
		bgs = append(bgs, ceilTo(bgGuard(sc, l), sc.TickNs))
		txs = append(txs, l.TxTimeNs(f.FrameBits))
		ready += l.TxTimeNs(f.FrameBits) + l.PropNs + idx.Nodes[nodes[i+1]].ProcessNs
	}
	// Listener access transmission out of the End switch.
	cumSkew += idx.Nodes[f.End].MaxSkewNs
	bases = append(bases, ready)
	nodesOut = append(nodesOut, f.End)
	toward = append(toward, "lis:"+f.ID)
	pads = append(pads, ceilTo(cumSkew, sc.TickNs))
	bgs = append(bgs, ceilTo(bgGuard(sc, dst), sc.TickNs))
	txs = append(txs, dst.TxTimeNs(f.FrameBits))

	var stages []StageInfo
	for i := range bases {
		stages = append(stages, StageInfo{
			Node: nodesOut[i], Toward: toward[i],
			TxSlotNs: txs[i], PadNs: pads[i], BgGuardNs: bgs[i], BaseNs: bases[i],
		})
	}
	minLat := minLatencyRef(idx, f)
	// The last stage's clock-skew padding is held back as deadline headroom,
	// so the placement bound is the raw slack minus that padding. The
	// exhaustive checker and the solver must agree on this.
	lastPad := pads[len(pads)-1]
	return FlowInfo{
		ID: f.ID, PeriodNs: f.PeriodNs, SlackNs: f.DeadlineNs - minLat - lastPad,
		Stages: stages,
	}, nil
}

func bgGuard(sc model.Scenario, l model.Link) int64 {
	if sc.BackdropBits <= 0 {
		return 0
	}
	return l.TxTimeNs(sc.BackdropBits)
}

func minLatencyRef(idx *model.Index, f model.Flow) int64 {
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
