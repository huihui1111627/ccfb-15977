package sched

import (
	"tsntool/internal/model"
)

// BruteFeasible is an independent, deliberately simple exhaustive search
// over all grid-aligned send times, used to cross-check the main
// scheduler's feasible/infeasible verdict on small scenarios. It shares no
// constraint-checking code with the Scheduler on purpose.
//
// It uses the same scheduling *model* (documented in scheduler.go):
// occupied = [s-M, e+M) disjoint per port (circular), hop slack 2M,
// deadline slack 2M.
//
// Returns (feasible, exhausted); exhausted is false if the node limit
// aborted the search, in which case the verdict is unknown.
func BruteFeasible(sc *model.Scenario, nodeLimit int) (feasible bool, exhausted bool) {
	if err := sc.Validate(); err != nil {
		return false, true
	}
	H := sc.Hyperperiod()
	g := sc.Granularity
	M := sc.ClockMargin

	type port struct{ node, link int }
	occ := map[port][][2]int64{}

	clash := func(p port, lo, hi int64) bool {
		for _, iv := range occ[p] {
			for _, sh := range [3]int64{0, H, -H} {
				if lo < iv[1]+sh && iv[0]+sh < hi {
					return true
				}
			}
		}
		return false
	}

	type jt struct {
		fi  int
		rel int64
		dl  int64
		seq []int
		tx  []int64
		suf []int64
	}
	var jobs []jt
	for fi := range sc.Flows {
		f := &sc.Flows[fi]
		seq, err := sc.NodeSeq(f.Src, f.Path)
		if err != nil {
			return false, true
		}
		n := len(f.Path)
		tx := make([]int64, n)
		suf := make([]int64, n)
		for h := n - 1; h >= 0; h-- {
			tx[h] = model.AlignUp(model.TxTimeNs(f.Size, sc.Link(f.Path[h]).RateBps), g)
			t := tx[h] + sc.Link(f.Path[h]).PropDelay
			if h+1 < n {
				t += sc.Node(seq[h+1]).ProcDelay + 2*M + suf[h+1]
			}
			suf[h] = t
		}
		for rel := int64(0); rel < H; rel += f.Period {
			jobs = append(jobs, jt{fi: fi, rel: rel, dl: rel + f.Deadline, seq: seq, tx: tx, suf: suf})
		}
	}

	nodes := 0
	aborted := false

	// solve places job idx, hop hop; ready is the earliest time the packet
	// may start this hop. On failure everything it placed is undone.
	var solve func(idx, hop int, ready int64) bool
	solve = func(idx, hop int, ready int64) bool {
		if aborted {
			return false
		}
		if idx == len(jobs) {
			return true
		}
		j := &jobs[idx]
		if hop == len(j.tx) {
			return solve(idx+1, 0, 0)
		}
		nodes++
		if nodeLimit > 0 && nodes > nodeLimit {
			aborted = true
			return false
		}
		f := &sc.Flows[j.fi]
		lid := f.Path[hop]
		p := port{j.seq[hop], lid}
		tx := j.tx[hop]
		earliest := ready
		if hop == 0 {
			earliest = j.rel
		}
		latest := j.dl - 2*M - j.suf[hop]
		for s := model.AlignUp(earliest, g); s <= latest; s += g {
			lo, hi := s-M, s+tx+M
			if clash(p, lo, hi) {
				continue
			}
			occ[p] = append(occ[p], [2]int64{lo, hi})
			next := s + tx + sc.Link(lid).PropDelay
			if hop+1 < len(j.tx) {
				next += sc.Node(j.seq[hop+1]).ProcDelay + 2*M
			}
			ok := solve(idx, hop+1, next)
			occ[p] = occ[p][:len(occ[p])-1]
			if ok {
				return true
			}
		}
		return false
	}

	ok := solve(0, 0, 0)
	return ok, !aborted
}
