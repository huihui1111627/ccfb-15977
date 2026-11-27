// Package sched computes a cyclic (hyperperiod) transmission schedule for
// periodic control flows over a switched Ethernet network.
//
// Scheduling model (all times in ns, send times aligned to Granularity):
//
//   - Hyperperiod H = lcm of all flow periods; the schedule repeats every H.
//   - A control window [s, e) on an egress port occupies, including the
//     configurable clock margin M, the interval [s-M, e+M). Occupied
//     intervals on one port are pairwise disjoint, also across the
//     hyperperiod boundary (circular).
//   - Hop chaining: s_{h+1} >= e_h + prop_h + proc(next) + 2M.
//   - Deadline: arrival + 2M <= release + deadline, where
//     arrival = e_last + prop_last.
//   - Background traffic uses the remaining time; a background frame may
//     only start if it finishes before the next occupied interval begins
//     (frame check, enforced in the simulator), so a control packet never
//     waits behind a best-effort frame.
//
// The scheduler is a complete backtracking search over the discretized
// send-time space (bounded by NodeLimit). Candidate send times are ordered
// to prefer windows adjacent to already-placed windows, which packs control
// traffic together and leaves large contiguous blocks for background
// traffic.
package sched

import (
	"fmt"
	"sort"

	"tsntool/internal/model"
)

type pkey struct{ node, link int }

type interval struct{ lo, hi int64 }

type job struct {
	flow    int
	inst    int
	release int64
	dlAbs   int64 // release + deadline
}

// Scheduler holds the search state. Create with New, then call Schedule.
type Scheduler struct {
	sc *model.Scenario
	H  int64
	g  int64
	M  int64

	occ       map[pkey][]interval     // occupied incl. margin, per port
	wins      map[pkey][]model.Window // scheduled windows, per port
	flowSched map[int]*model.FlowSched

	NodeLimit int
	nodes     int
	hitLimit  bool

	// precomputed per flow ID
	flows map[int]*model.Flow
	seqs  map[int][]int   // flow -> node sequence
	txs   map[int][]int64 // flow -> per-hop tx time (grid aligned)
	suf   map[int][]int64 // flow -> per-hop min time from s_h to arrival
}

// New creates a scheduler for sc. If existing is non-nil, its windows are
// kept fixed: only flows not present in existing are scheduled (incremental
// scheduling; requirement 7).
func New(sc *model.Scenario, existing *model.Schedule) (*Scheduler, error) {
	if err := sc.Validate(); err != nil {
		return nil, err
	}
	s := &Scheduler{
		sc:        sc,
		H:         sc.Hyperperiod(),
		g:         sc.Granularity,
		M:         sc.ClockMargin,
		occ:       map[pkey][]interval{},
		wins:      map[pkey][]model.Window{},
		flowSched: map[int]*model.FlowSched{},
		NodeLimit: 4_000_000,
	}
	if existing != nil {
		if existing.Hyperperiod != s.H {
			return nil, fmt.Errorf("existing schedule hyperperiod %d != %d", existing.Hyperperiod, s.H)
		}
		for _, ps := range existing.Ports {
			k := pkey{ps.Node, ps.Link}
			for _, w := range ps.Windows {
				s.occ[k] = append(s.occ[k], interval{w.Start - s.M, w.End + s.M})
				s.wins[k] = append(s.wins[k], w)
			}
		}
		for i := range existing.Flows {
			fs := existing.Flows[i]
			cp := fs
			s.flowSched[fs.FlowID] = &cp
		}
	}
	// precompute routes, tx times, suffix minima
	s.flows = map[int]*model.Flow{}
	s.seqs = map[int][]int{}
	s.txs = map[int][]int64{}
	s.suf = map[int][]int64{}
	for i := range sc.Flows {
		f := &sc.Flows[i]
		s.flows[f.ID] = f
		seq, err := sc.NodeSeq(f.Src, f.Path)
		if err != nil {
			return nil, err
		}
		s.seqs[f.ID] = seq
		nHop := len(f.Path)
		tx := make([]int64, nHop)
		for h, lid := range f.Path {
			tx[h] = model.AlignUp(model.TxTimeNs(f.Size, sc.Link(lid).RateBps), s.g)
		}
		s.txs[f.ID] = tx
		// suf[h] = min time from s_h to arrival at dst:
		//   suf[h] = tx_h + prop_h (+ proc(v_{h+1}) + 2M + suf[h+1] if h+1 < n)
		suf := make([]int64, nHop)
		for h := nHop - 1; h >= 0; h-- {
			t := tx[h] + sc.Link(f.Path[h]).PropDelay
			if h+1 < nHop {
				next := seq[h+1]
				t += sc.Node(next).ProcDelay + 2*s.M + suf[h+1]
			}
			suf[h] = t
		}
		s.suf[f.ID] = suf
	}
	return s, nil
}

// free reports whether [lo,hi) collides with occupied intervals on port k,
// checking circular wrap-around at the hyperperiod boundary.
func (s *Scheduler) free(k pkey, lo, hi int64) bool {
	for _, iv := range s.occ[k] {
		for _, sh := range []int64{0, s.H, -s.H} {
			a, b := iv.lo+sh, iv.hi+sh
			if lo < b && a < hi {
				return false
			}
		}
	}
	return true
}

func (s *Scheduler) occupy(k pkey, iv interval) { s.occ[k] = append(s.occ[k], iv) }

func (s *Scheduler) release(k pkey, iv interval) {
	lst := s.occ[k]
	for i, x := range lst {
		if x == iv {
			s.occ[k] = append(lst[:i], lst[i+1:]...)
			return
		}
	}
	panic("release of unknown interval")
}

// candidates returns the feasible send times for a window of length tx on
// port k within [earliest, latest], ordered adjacency-first then earliest.
func (s *Scheduler) candidates(k pkey, earliest, latest, tx int64) []int64 {
	earliest = model.AlignUp(earliest, s.g)
	var adj, rest []int64
	for t := earliest; t <= latest; t += s.g {
		lo, hi := t-s.M, t+tx+s.M
		if !s.free(k, lo, hi) {
			continue
		}
		touch := lo == 0 || lo == s.H || hi == s.H
		if !touch {
			for _, iv := range s.occ[k] {
				for _, sh := range []int64{0, s.H, -s.H} {
					if iv.hi+sh == lo || iv.lo+sh == hi {
						touch = true
					}
				}
			}
		}
		if touch {
			adj = append(adj, t)
		} else {
			rest = append(rest, t)
		}
	}
	return append(adj, rest...)
}

// placeHop places hop `hop` of job jobs[idx] (and recursively the rest of
// the job and all later jobs). acc accumulates the current job's hops.
// On success the placements stay in the state; on failure everything this
// call placed is undone.
func (s *Scheduler) placeHop(jobs []job, idx, hop int, acc []model.HopSched) bool {
	if s.hitLimit {
		return false
	}
	s.nodes++
	if s.NodeLimit > 0 && s.nodes > s.NodeLimit {
		s.hitLimit = true
		return false
	}
	j := jobs[idx]
	f := s.flows[j.flow]
	nHop := len(f.Path)
	if hop == nHop {
		s.commitJob(j, acc)
		if s.solveJobs(jobs, idx+1) {
			return true
		}
		s.uncommitJob(j)
		for _, hs := range acc {
			s.release(pkey{hs.Node, hs.Link}, interval{hs.Start - s.M, hs.End + s.M})
		}
		return false
	}
	lid := f.Path[hop]
	node := s.seqs[j.flow][hop]
	k := pkey{node, lid}
	tx := s.txs[j.flow][hop]

	earliest := j.release
	if hop > 0 {
		prev := acc[hop-1]
		earliest = prev.ArriveNext + s.sc.Node(node).ProcDelay + 2*s.M
	}
	latest := j.dlAbs - 2*s.M - s.suf[j.flow][hop] // s_h + suf[h] + 2M <= dlAbs
	if latest < 0 || model.AlignUp(earliest, s.g) > latest {
		return false
	}
	for _, t := range s.candidates(k, earliest, latest, tx) {
		iv := interval{t - s.M, t + tx + s.M}
		s.occupy(k, iv)
		hs := model.HopSched{
			Node: node, Link: lid, Start: t, End: t + tx,
			ArriveNext: t + tx + s.sc.Link(lid).PropDelay,
		}
		if s.placeHop(jobs, idx, hop+1, append(acc, hs)) {
			return true
		}
		s.release(k, iv)
	}
	return false
}

func (s *Scheduler) commitJob(j job, hops []model.HopSched) {
	q := 4 + j.flow%4 // control queues 4..7
	fs, ok := s.flowSched[j.flow]
	if !ok {
		fs = &model.FlowSched{FlowID: j.flow}
		s.flowSched[j.flow] = fs
	}
	is := model.InstanceSched{Instance: j.inst, Release: j.release, Hops: hops}
	is.Arrival = hops[len(hops)-1].ArriveNext
	is.E2E = is.Arrival - j.release
	fs.Instances = append(fs.Instances, is)
	for h, hs := range hops {
		k := pkey{hs.Node, hs.Link}
		s.wins[k] = append(s.wins[k], model.Window{
			FlowID: j.flow, Instance: j.inst, Hop: h,
			Start: hs.Start, End: hs.End, Queue: q,
		})
	}
}

// Schedule runs the search and returns the schedule and feasibility.
// Flows already present (from an existing schedule) are left untouched.
func (s *Scheduler) Schedule() (*model.Schedule, bool) {
	var jobs []job
	for i := range s.sc.Flows {
		f := &s.sc.Flows[i]
		if _, done := s.flowSched[f.ID]; done {
			continue
		}
		for inst := int64(0); inst*f.Period < s.H; inst++ {
			rel := inst * f.Period
			jobs = append(jobs, job{flow: f.ID, inst: int(inst), release: rel, dlAbs: rel + f.Deadline})
		}
	}
	// most constrained first: earliest absolute deadline, then more hops
	sort.Slice(jobs, func(a, b int) bool {
		if jobs[a].dlAbs != jobs[b].dlAbs {
			return jobs[a].dlAbs < jobs[b].dlAbs
		}
		ha := len(s.flows[jobs[a].flow].Path)
		hb := len(s.flows[jobs[b].flow].Path)
		if ha != hb {
			return ha > hb
		}
		return jobs[a].flow < jobs[b].flow
	})
	ok := s.solveJobs(jobs, 0)
	sch := s.assemble()
	sch.Feasible = ok
	if !ok {
		if s.hitLimit {
			sch.Message = "search node limit exceeded"
		} else {
			sch.Message = "no feasible schedule exists (on the chosen time grid)"
		}
	}
	return sch, ok
}

func (s *Scheduler) solveJobs(jobs []job, idx int) bool {
	if idx == len(jobs) {
		return true
	}
	return s.placeHop(jobs, idx, 0, nil)
}

func (s *Scheduler) uncommitJob(j job) {
	fs := s.flowSched[j.flow]
	for i := range fs.Instances {
		if fs.Instances[i].Instance == j.inst {
			fs.Instances = append(fs.Instances[:i], fs.Instances[i+1:]...)
			break
		}
	}
	if len(fs.Instances) == 0 {
		delete(s.flowSched, j.flow)
	}
	for k, lst := range s.wins {
		keep := lst[:0]
		for _, w := range lst {
			if !(w.FlowID == j.flow && w.Instance == j.inst) {
				keep = append(keep, w)
			}
		}
		if len(keep) == 0 {
			delete(s.wins, k)
		} else {
			s.wins[k] = keep
		}
	}
}

func (s *Scheduler) assemble() *model.Schedule {
	sch := &model.Schedule{
		Hyperperiod: s.H,
		Margin:      s.M,
		Granularity: s.g,
	}
	for k, ws := range s.wins {
		sort.Slice(ws, func(a, b int) bool { return ws[a].Start < ws[b].Start })
		sch.Ports = append(sch.Ports, model.PortSchedule{Node: k.node, Link: k.link, Windows: ws})
	}
	sort.Slice(sch.Ports, func(a, b int) bool {
		if sch.Ports[a].Node != sch.Ports[b].Node {
			return sch.Ports[a].Node < sch.Ports[b].Node
		}
		return sch.Ports[a].Link < sch.Ports[b].Link
	})
	for _, fs := range s.flowSched {
		sort.Slice(fs.Instances, func(a, b int) bool { return fs.Instances[a].Release < fs.Instances[b].Release })
		var mn, mx int64
		for i, is := range fs.Instances {
			if i == 0 || is.E2E < mn {
				mn = is.E2E
			}
			if i == 0 || is.E2E > mx {
				mx = is.E2E
			}
		}
		fs.Jitter = mx - mn
		sch.Flows = append(sch.Flows, *fs)
	}
	sort.Slice(sch.Flows, func(a, b int) bool { return sch.Flows[a].FlowID < sch.Flows[b].FlowID })
	return sch
}

// RemoveFlow returns a copy of sch without flowID's windows (the other
// flows' times are untouched).
func RemoveFlow(sch *model.Schedule, flowID int) *model.Schedule {
	out := &model.Schedule{
		Hyperperiod: sch.Hyperperiod, Margin: sch.Margin,
		Granularity: sch.Granularity, Feasible: sch.Feasible,
	}
	for _, ps := range sch.Ports {
		nps := model.PortSchedule{Node: ps.Node, Link: ps.Link}
		for _, w := range ps.Windows {
			if w.FlowID != flowID {
				nps.Windows = append(nps.Windows, w)
			}
		}
		if len(nps.Windows) > 0 {
			out.Ports = append(out.Ports, nps)
		}
	}
	for _, fs := range sch.Flows {
		if fs.FlowID != flowID {
			out.Flows = append(out.Flows, fs)
		}
	}
	return out
}
