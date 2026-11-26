package verify

import (
	"fmt"

	"tassched/internal/sched"
)

// TableReport is the outcome of independently checking a solver result.
type TableReport struct {
	OK       bool     `json:"ok"`
	Problems []string `json:"problems"`
	// Feasible flows and their latencies.
	LatencyNs map[string]int64 `json:"latency_ns"`
}

// CheckTable validates a solver result against the reference instance. It does
// not trust any intermediate value from the solver: it re-derives every port
// reservation from the raw offsets and relstarts.
func CheckTable(inst Instance, res *sched.Result) TableReport {
	rep := TableReport{OK: true, LatencyNs: map[string]int64{}}
	fail := func(format string, args ...any) {
		rep.OK = false
		rep.Problems = append(rep.Problems, fmt.Sprintf(format, args...))
	}
	if res.H != inst.H {
		fail("hyper-period mismatch: solver %d, reference %d", res.H, inst.H)
		return rep
	}
	byID := map[string]FlowInfo{}
	for _, fi := range inst.Flows {
		byID[fi.ID] = fi
	}
	// Rebuild all reservations.
	type seg struct {
		lo, hi int64
		flow   string
		st     int
	}
	portSegs := map[string][]seg{}
	for _, fp := range res.Flows {
		fi, ok := byID[fp.ID]
		if !ok {
			fail("flow %s not in reference instance", fp.ID)
			continue
		}
		if len(fp.Stages) != len(fi.Stages) {
			fail("flow %s: %d stages, reference %d", fp.ID, len(fp.Stages), len(fi.Stages))
			continue
		}
		if len(fp.RelStartNs) != len(fi.Stages) {
			fail("flow %s: bad relstart count", fp.ID)
			continue
		}
		if fp.OffsetNs%inst.Tick != 0 {
			fail("flow %s: offset %d off grid", fp.ID, fp.OffsetNs)
		}
		nCycles := int(inst.H / fi.PeriodNs)
		for i, st := range fi.Stages {
			ss := fp.Stages[i]
			if ss.Node != st.Node || ss.Toward != st.Toward {
				fail("flow %s stage %d: port %s->%s, reference %s->%s",
					fp.ID, i, ss.Node, ss.Toward, st.Node, st.Toward)
				continue
			}
			if ss.TxNs != st.TxSlotNs {
				fail("flow %s stage %d: tx %d, reference %d", fp.ID, i, ss.TxNs, st.TxSlotNs)
			}
			if ss.PadNs != st.PadNs {
				fail("flow %s stage %d: pad %d, reference %d", fp.ID, i, ss.PadNs, st.PadNs)
			}
			if ss.BgGuardNs != st.BgGuardNs {
				fail("flow %s stage %d: bg %d, reference %d", fp.ID, i, ss.BgGuardNs, st.BgGuardNs)
			}
			rel := fp.RelStartNs[i]
			if rel%inst.Tick != 0 {
				fail("flow %s stage %d: relstart %d off grid", fp.ID, i, rel)
			}
			if rel < st.BaseNs {
				fail("flow %s stage %d: starts %d before base %d", fp.ID, i, rel, st.BaseNs)
			}
			if i > 0 {
				prev := fp.RelStartNs[i-1]
				prevBase := fi.Stages[i-1].BaseNs
				if rel-prev < st.BaseNs-prevBase {
					fail("flow %s stage %d: precedence violated", fp.ID, i)
				}
			}
			for k := 0; k < nCycles; k++ {
				s := fp.OffsetNs + int64(k)*fi.PeriodNs + rel
				lo := s - st.PadNs - st.BgGuardNs
				hi := s + st.TxSlotNs + st.PadNs
				portSegs[st.Node+"->"+st.Toward] = append(portSegs[st.Node+"->"+st.Toward], seg{lo, hi, fp.ID, i})
			}
		}
		// Deadline: last stage start + tail <= offset + period + deadline...
		// The deadline is measured from the release of the same cycle.
		minLat := fp.MinLatencyNs
		lat := minLat + (fp.RelStartNs[len(fp.RelStartNs)-1] - fi.Stages[len(fi.Stages)-1].BaseNs)
		rep.LatencyNs[fp.ID] = lat
		if lat > fp.DeadlineNs {
			fail("flow %s: latency %d exceeds deadline %d", fp.ID, lat, fp.DeadlineNs)
		}
		if fp.LatencyNs != lat {
			fail("flow %s: reported latency %d, re-derived %d", fp.ID, fp.LatencyNs, lat)
		}
	}
	// Disjointness per port, wraparound aware.
	for port, segs := range portSegs {
		var flat [][2]int64
		owner := map[[2]int64]string{}
		for _, s := range segs {
			lo := mod(s.lo, inst.H)
			width := s.hi - s.lo
			hi := lo + width
			if hi > inst.H {
				flat = append(flat, [2]int64{lo, inst.H})
				owner[[2]int64{lo, inst.H}] = s.flow
				flat = append(flat, [2]int64{0, hi - inst.H})
				owner[[2]int64{0, hi - inst.H}] = s.flow
			} else {
				flat = append(flat, [2]int64{lo, hi})
				owner[[2]int64{lo, hi}] = s.flow
			}
		}
		for i := 0; i < len(flat); i++ {
			for j := i + 1; j < len(flat); j++ {
				a, b := flat[i], flat[j]
				if a[0] < b[1] && b[0] < a[1] {
					fail("port %s: %s[%d,%d) overlaps %s[%d,%d)",
						port, owner[a], a[0], a[1], owner[b], b[0], b[1])
				}
			}
		}
	}
	return rep
}
