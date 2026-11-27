// Package sim is a packet-level discrete-event simulator for a network
// running a computed cyclic schedule.
//
// Every egress port has 8 queues: queues 4..7 carry scheduled control
// traffic, queues 0..2 carry background traffic. Gates follow the schedule:
// a control packet becomes eligible exactly at its scheduled window start;
// background frames may only start if they finish before the next occupied
// interval (window +/- clock margin) begins — the frame check that
// guarantees a control packet never waits behind a best-effort frame.
//
// With Skew enabled, each node gets a fixed clock offset within
// +/-ClockMargin and all its gate times shift accordingly; control arrival
// times then differ from the (ideal-clock) table but deadlines must hold.
package sim

import (
	"container/heap"
	"fmt"
	"math"
	"math/rand"

	"tsntool/internal/model"
)

type Config struct {
	Cycles int   // hyperperiods to simulate
	Skew   bool  // apply random per-node clock offsets within +/- margin
	Seed   int64 // RNG seed for background traffic and offsets
	Debug  bool  // log every mismatch with details
	Trace  bool  // log every transmission start
}

type FlowStat struct {
	FlowID     int   `json:"flowId"`
	Count      int   `json:"count"`
	MinE2E     int64 `json:"minE2E"`
	MaxE2E     int64 `json:"maxE2E"`
	Jitter     int64 `json:"jitter"`
	Mismatches int   `json:"mismatches"` // arrivals != scheduled (ideal mode)
	Misses     int   `json:"misses"`     // deadline violations
}

type BgStat struct {
	FlowID      int     `json:"flowId"`
	Delivered   int64   `json:"deliveredBytes"`
	AchievedBps float64 `json:"achievedBps"`
}

type PortStat struct {
	Node           int     `json:"node"`
	Link           int     `json:"link"`
	BgBytes        int64   `json:"bgBytes"`
	BgUtil         float64 `json:"bgUtil"`     // fraction of link capacity used by background
	CtrlUtil       float64 `json:"ctrlUtil"`   // fraction used by control windows
	MarginUtil     float64 `json:"marginUtil"` // fraction blocked by clock margin
	BgBlocks       int     `json:"bgBlocks"`   // number of contiguous bg blocks per hyperperiod
	LargestBgBlock int64   `json:"largestBgBlock"`
}

type Report struct {
	Cycles        int        `json:"cycles"`
	Skew          bool       `json:"skew"`
	SimTime       int64      `json:"simTime"`
	Flows         []FlowStat `json:"flows"`
	Bg            []BgStat   `json:"bg"`
	Ports         []PortStat `json:"ports"`
	TotalMisses   int        `json:"totalMisses"`
	TotalMismatch int        `json:"totalMismatch"`
}

// ---------- event queue ----------

type evKind int

const (
	evGenCtrl evKind = iota
	evGenBg
	evEnqueue // packet becomes available in an egress queue (after proc delay)
	evTxDone
	evWake // port wakeup at a gate boundary
)

type event struct {
	t    int64
	kind evKind
	seq  int64
	// payload
	p    *packet
	port *port
	flow int // for generators
	inst int
	cyc  int
}

type evHeap []event

func (h evHeap) Len() int { return len(h) }
func (h evHeap) Less(i, j int) bool {
	if h[i].t != h[j].t {
		return h[i].t < h[j].t
	}
	return h[i].seq < h[j].seq
}
func (h evHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *evHeap) Push(x any)   { *h = append(*h, x.(event)) }
func (h *evHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	*h = old[:n-1]
	return e
}

// ---------- packets & ports ----------

type packet struct {
	ctrl    bool
	flowID  int
	inst    int
	class   int // bg queue
	size    int64
	release int64 // absolute release time (control)
	hop     int
	path    []int            // link IDs
	wins    []model.HopSched // control: per-hop scheduled windows (hyperperiod-relative)
	cycle   int
	bornAbs int64
}

type port struct {
	node, link int
	rate       int64
	occ        [][2]int64 // occupied intervals incl. margin, hyperperiod-relative, sorted
	wins       []model.Window
	ctrl       []*packet // waiting control packets
	bg         [3][]*packet
	busyUntil  int64
	wakeSet    bool
	wakeAt     int64
}

type Sim struct {
	sc        *model.Scenario
	sch       *model.Schedule
	cfg       Config
	rng       *rand.Rand
	now       int64
	ev        evHeap
	seq       int64
	ports     map[[2]int]*port
	off       []int64 // per-node clock offset
	end       int64   // simulation end time (ns)
	rep       *Report
	flowStats map[int]*FlowStat
	bgStats   map[int]*BgStat
	portStats map[[2]int]*PortStat
}

func New(sc *model.Scenario, sch *model.Schedule, cfg Config) (*Sim, error) {
	if !sch.Feasible {
		return nil, fmt.Errorf("schedule is not feasible")
	}
	s := &Sim{
		sc: sc, sch: sch, cfg: cfg,
		rng:       rand.New(rand.NewSource(cfg.Seed)),
		ports:     map[[2]int]*port{},
		off:       make([]int64, len(sc.Nodes)),
		flowStats: map[int]*FlowStat{},
		bgStats:   map[int]*BgStat{},
		portStats: map[[2]int]*PortStat{},
		rep:       &Report{Cycles: cfg.Cycles, Skew: cfg.Skew},
	}
	if cfg.Skew {
		for i := range s.off {
			M := sc.ClockMargin
			s.off[i] = int64(s.rng.Int63n(2*M+1)) - M
		}
	}
	getPort := func(node, link int) *port {
		k := [2]int{node, link}
		p, ok := s.ports[k]
		if !ok {
			p = &port{node: node, link: link, rate: sc.Link(link).RateBps, busyUntil: math.MinInt64}
			s.ports[k] = p
		}
		return p
	}
	// build ports from schedule
	for _, ps := range sch.Ports {
		p := getPort(ps.Node, ps.Link)
		for _, w := range ps.Windows {
			p.occ = append(p.occ, [2]int64{w.Start - sch.Margin, w.End + sch.Margin})
			p.wins = append(p.wins, w)
		}
	}
	// sort occupied
	for _, p := range s.ports {
		o := p.occ
		for i := 1; i < len(o); i++ {
			for j := i; j > 0 && o[j][0] < o[j-1][0]; j-- {
				o[j], o[j-1] = o[j-1], o[j]
			}
		}
	}
	// bg ports also need to exist
	for i := range sc.BgFlows {
		b := &sc.BgFlows[i]
		seq, err := sc.NodeSeq(b.Src, b.Path)
		if err != nil {
			return nil, err
		}
		for h, lid := range b.Path {
			getPort(seq[h], lid)
		}
	}
	for k := range s.ports {
		s.portStats[k] = &PortStat{Node: k[0], Link: k[1]}
	}
	return s, nil
}

func (s *Sim) push(t int64, kind evKind, p *packet, pt *port, flow, inst, cyc int) {
	s.seq++
	heap.Push(&s.ev, event{t: t, kind: kind, seq: s.seq, p: p, port: pt, flow: flow, inst: inst, cyc: cyc})
}

// occupiedAt reports whether absolute time t falls inside an occupied
// interval (incl. margin, shifted by the port node's clock offset).
func (p *port) occupiedAt(t, H int64, off int64) bool {
	r := (t - off) % H
	if r < 0 {
		r += H
	}
	for _, iv := range p.occ {
		lo := iv[0]
		hi := iv[1]
		if r >= lo && r < hi {
			return true
		}
		// check wrap copies
		if lo < 0 && r >= lo+H {
			return true
		}
		if hi > H && r < hi-H {
			return true
		}
	}
	return false
}

// nextOccStart returns the absolute time of the next occupied-interval
// start strictly after t (in the port node's clock frame).
func (p *port) nextOccStart(t, H int64, off int64) int64 {
	if len(p.occ) == 0 {
		return 1 << 62
	}
	// base cycle in local frame
	lt := t - off
	c := lt / H
	if lt < 0 {
		c--
	}
	best := int64(1 << 62)
	for _, iv := range p.occ {
		for _, cc := range [3]int64{c, c + 1, c + 2} {
			st := (cc)*H + iv[0] + off
			if st > t && st < best {
				best = st
			}
		}
	}
	return best
}

// occEndIfInside returns the end of the occupied interval containing t.
func (p *port) occEndIfInside(t, H int64, off int64) (int64, bool) {
	lt := t - off
	c := lt / H
	if lt < 0 {
		c--
	}
	for _, iv := range p.occ {
		for _, cc := range [3]int64{c - 1, c, c + 1} {
			lo := cc*H + iv[0] + off
			hi := cc*H + iv[1] + off
			if t >= lo && t < hi {
				return hi, true
			}
		}
	}
	return 0, false
}

func (s *Sim) Run() *Report {
	H := s.sch.Hyperperiod
	s.end = int64(s.cfg.Cycles) * H
	// schedule generators
	for i := range s.sc.Flows {
		f := &s.sc.Flows[i]
		for rel := int64(0); rel < H; rel += f.Period {
			s.push(s.off[f.Src]+rel, evGenCtrl, nil, nil, f.ID, int(rel/f.Period), 0)
		}
	}
	for i := range s.sc.BgFlows {
		b := &s.sc.BgFlows[i]
		s.push(s.rng.Int63n(10_000), evGenBg, nil, nil, b.ID, 0, 0)
	}
	for len(s.ev) > 0 {
		e := heap.Pop(&s.ev).(event)
		if e.t >= s.end {
			break
		}
		s.now = e.t
		switch e.kind {
		case evGenCtrl:
			s.genCtrl(e.flow, e.inst, e.cyc)
		case evGenBg:
			s.genBg(e.flow)
		case evEnqueue:
			s.enqueue(e.port, e.p)
		case evTxDone:
			s.txDone(e.port, e.p)
		case evWake:
			if e.port.wakeAt == e.t {
				e.port.wakeSet = false
			}
			if s.cfg.Trace {
				fmt.Printf("WAKE fire port=(%d,%d) t=%d\n", e.port.node, e.port.link, e.t)
			}
			s.tryTx(e.port)
		}
	}
	s.rep.SimTime = s.end
	s.finishStats()
	return s.rep
}

func (s *Sim) genCtrl(flowID, inst, cyc int) {
	f := &s.sc.Flows[flowID]
	H := s.sch.Hyperperiod
	// schedule next cycle's generation
	if cyc+1 < s.cfg.Cycles {
		rel := int64(inst) * f.Period
		s.push(s.off[f.Src]+int64(cyc+1)*H+rel, evGenCtrl, nil, nil, flowID, inst, cyc+1)
	}
	// find scheduled instance
	var fs *model.FlowSched
	for i := range s.sch.Flows {
		if s.sch.Flows[i].FlowID == flowID {
			fs = &s.sch.Flows[i]
		}
	}
	if fs == nil {
		panic("no schedule for flow")
	}
	var is *model.InstanceSched
	for i := range fs.Instances {
		if fs.Instances[i].Instance == inst {
			is = &fs.Instances[i]
		}
	}
	if is == nil {
		panic(fmt.Sprintf("no scheduled instance %d for flow %d", inst, flowID))
	}
	p := &packet{
		ctrl: true, flowID: flowID, inst: inst, size: f.Size,
		path: f.Path, wins: is.Hops, cycle: cyc,
	}
	p.release = int64(cyc)*H + is.Release + s.off[f.Src]
	p.bornAbs = p.release
	// source host has no processing delay: enqueue directly at release
	pt := s.portOf(f.Src, f.Path[0])
	s.enqueue(pt, p)
}

func (s *Sim) genBg(bgID int) {
	b := &s.sc.BgFlows[bgID]
	size := int64(64) + s.rng.Int63n(b.MaxSize-64+1)
	// next packet: inter-arrival from offered load and this packet's size
	if nt := s.now + model.TxTimeNs(size, b.OfferedBps); nt < s.end {
		s.push(nt, evGenBg, nil, nil, bgID, 0, 0)
	}
	p := &packet{
		ctrl: false, flowID: bgID, class: b.Class, size: size,
		path: b.Path, bornAbs: s.now,
	}
	pt := s.portOf(b.Src, b.Path[0])
	s.enqueue(pt, p)
}

func (s *Sim) portOf(node, link int) *port { return s.ports[[2]int{node, link}] }

func (s *Sim) enqueue(pt *port, p *packet) {
	if s.cfg.Trace && p.ctrl {
		fmt.Printf("ENQ ctrl flow=%d inst=%d cyc=%d hop=%d port=(%d,%d) t=%d\n",
			p.flowID, p.inst, p.cycle, p.hop, pt.node, pt.link, s.now)
	}
	if p.ctrl {
		pt.ctrl = append(pt.ctrl, p)
	} else {
		pt.bg[p.class] = append(pt.bg[p.class], p)
	}
	s.tryTx(pt)
}

func (s *Sim) tryTx(pt *port) {
	if pt.busyUntil > s.now {
		return
	}
	H := s.sch.Hyperperiod
	off := s.off[pt.node]
	// control: eligible packet (window started) with smallest window start
	var best *packet
	bestStart := int64(1 << 62)
	for _, p := range pt.ctrl {
		ws := int64(p.cycle)*H + p.wins[p.hop].Start + off
		if s.now >= ws && ws < bestStart {
			best, bestStart = p, ws
		}
	}
	if best != nil {
		s.startTx(pt, best)
		return
	}
	// background, strict priority class 2 > 1 > 0; a head frame that does
	// not fit before the next occupied interval does not block lower classes
	if !pt.occupiedAt(s.now, H, off) {
		for q := 2; q >= 0; q-- {
			if len(pt.bg[q]) == 0 {
				continue
			}
			p := pt.bg[q][0]
			tx := model.TxTimeNs(p.size, pt.rate)
			if s.now+tx <= pt.nextOccStart(s.now, H, off) {
				pt.bg[q] = pt.bg[q][1:]
				s.startTxBg(pt, p, tx)
				return
			}
		}
	}
	s.scheduleWake(pt)
}

func (s *Sim) startTx(pt *port, p *packet) {
	// remove from ctrl list
	for i, q := range pt.ctrl {
		if q == p {
			pt.ctrl = append(pt.ctrl[:i], pt.ctrl[i+1:]...)
			break
		}
	}
	// A control transmission occupies exactly its scheduled window
	// [Start, End): the window length is the grid-padded serialization
	// time, so arrivals match the table exactly.
	ws := int64(p.cycle)*s.sch.Hyperperiod + p.wins[p.hop].Start + s.off[pt.node]
	we := int64(p.cycle)*s.sch.Hyperperiod + p.wins[p.hop].End + s.off[pt.node]
	if s.now != ws {
		if s.cfg.Debug {
			fmt.Printf("TX MISMATCH flow=%d inst=%d cyc=%d hop=%d port=(%d,%d) now=%d ws=%d we=%d\n",
				p.flowID, p.inst, p.cycle, p.hop, pt.node, pt.link, s.now, ws, we)
		}
		fs := s.flowStats[p.flowID]
		if fs == nil {
			fs = &FlowStat{FlowID: p.flowID}
			s.flowStats[p.flowID] = fs
		}
		fs.Mismatches++
		s.rep.TotalMismatch++
	}
	pt.busyUntil = we
	if s.cfg.Trace {
		fmt.Printf("TX ctrl flow=%d inst=%d hop=%d port=(%d,%d) start=%d end=%d\n",
			p.flowID, p.inst, p.hop, pt.node, pt.link, s.now, we)
	}
	s.push(we, evTxDone, p, pt, 0, 0, 0)
}

func (s *Sim) startTxBg(pt *port, p *packet, tx int64) {
	pt.busyUntil = s.now + tx
	if s.cfg.Trace {
		fmt.Printf("TX bg   flow=%d cls=%d size=%d port=(%d,%d) start=%d end=%d\n",
			p.flowID, p.class, p.size, pt.node, pt.link, s.now, s.now+tx)
	}
	s.portStats[[2]int{pt.node, pt.link}].BgBytes += p.size
	s.push(s.now+tx, evTxDone, p, pt, 0, 0, 0)
}

func (s *Sim) scheduleWake(pt *port) {
	H := s.sch.Hyperperiod
	off := s.off[pt.node]
	next := int64(1 << 62)
	// wake at end of current occupied interval
	if end, inside := pt.occEndIfInside(s.now, H, off); inside && end < next {
		next = end
	}
	// wake at next control eligibility
	for _, p := range pt.ctrl {
		ws := int64(p.cycle)*H + p.wins[p.hop].Start + off
		if ws > s.now && ws < next {
			next = ws
		}
	}
	// bg blocked by frame check: wake when the upcoming occupied interval ends
	if next == int64(1<<62) && len(pt.ctrl) == 0 {
		// maybe bg waiting for a future occupied interval to pass
		hasBg := false
		for q := 0; q < 3; q++ {
			if len(pt.bg[q]) > 0 {
				hasBg = true
			}
		}
		if hasBg {
			ns := pt.nextOccStart(s.now, H, off)
			if ns < next {
				// find that interval's end
				if end, inside := pt.occEndIfInside(ns, H, off); inside {
					next = end
				}
			}
		}
	}
	if next == int64(1<<62) {
		return
	}
	// reschedule allowed when the new wake is earlier than the pending one
	if pt.wakeSet && pt.wakeAt <= next {
		return
	}
	pt.wakeSet = true
	pt.wakeAt = next
	if s.cfg.Trace {
		fmt.Printf("WAKE set port=(%d,%d) now=%d at=%d\n", pt.node, pt.link, s.now, next)
	}
	s.push(next, evWake, nil, pt, 0, 0, 0)
}

func (s *Sim) txDone(pt *port, p *packet) {
	link := s.sc.Link(pt.link)
	arr := s.now + link.PropDelay
	// next node
	var seq []int
	var err error
	if p.ctrl {
		f := &s.sc.Flows[p.flowID]
		seq, err = s.sc.NodeSeq(f.Src, f.Path)
	} else {
		b := &s.sc.BgFlows[p.flowID]
		seq, err = s.sc.NodeSeq(b.Src, b.Path)
	}
	if err != nil {
		panic(err)
	}
	nextNode := seq[p.hop+1]
	isLast := p.hop+1 == len(p.path)
	if isLast {
		s.deliver(p, arr)
	} else {
		// processing delay at the switch, then enqueue on next egress port
		proc := s.sc.Node(nextNode).ProcDelay
		p.hop++
		nxt := s.portOf(nextNode, p.path[p.hop])
		s.push(arr+proc, evEnqueue, p, nxt, 0, 0, 0)
	}
	// port is free: serve next packet
	s.tryTx(pt)
}

func (s *Sim) deliver(p *packet, arr int64) {
	if p.ctrl {
		fs := s.flowStats[p.flowID]
		if fs == nil {
			fs = &FlowStat{FlowID: p.flowID}
			s.flowStats[p.flowID] = fs
		}
		f := &s.sc.Flows[p.flowID]
		e2e := arr - p.release
		fs.Count++
		if fs.Count == 1 || e2e < fs.MinE2E {
			fs.MinE2E = e2e
		}
		if fs.Count == 1 || e2e > fs.MaxE2E {
			fs.MaxE2E = e2e
		}
		fs.Jitter = fs.MaxE2E - fs.MinE2E
		if arr-p.release > f.Deadline {
			fs.Misses++
			s.rep.TotalMisses++
		}
		// exact-match check against the table (ideal clocks only)
		if !s.cfg.Skew {
			var schedArr int64 = -1
			for i := range s.sch.Flows {
				if s.sch.Flows[i].FlowID != p.flowID {
					continue
				}
				for _, is := range s.sch.Flows[i].Instances {
					if is.Instance == p.inst {
						schedArr = int64(p.cycle)*s.sch.Hyperperiod + is.Arrival
					}
				}
			}
			if schedArr < 0 || arr != schedArr {
				if s.cfg.Debug {
					fmt.Printf("ARR MISMATCH flow=%d inst=%d cyc=%d arr=%d sched=%d\n",
						p.flowID, p.inst, p.cycle, arr, schedArr)
				}
				fs.Mismatches++
				s.rep.TotalMismatch++
			}
		}
	} else {
		bs := s.bgStats[p.flowID]
		if bs == nil {
			bs = &BgStat{FlowID: p.flowID}
			s.bgStats[p.flowID] = bs
		}
		bs.Delivered += p.size
	}
}

func (s *Sim) finishStats() {
	H := s.sch.Hyperperiod
	M := s.sch.Margin
	simT := float64(s.rep.SimTime)
	for _, fs := range s.flowStats {
		s.rep.Flows = append(s.rep.Flows, *fs)
	}
	for _, bs := range s.bgStats {
		bs.AchievedBps = float64(bs.Delivered*8) / (simT / 1e9)
		s.rep.Bg = append(s.rep.Bg, *bs)
	}
	for k, ps := range s.portStats {
		// control + margin utilization from the schedule
		var ctrl, marg int64
		if psch := s.sch.FindPort(k[0], k[1]); psch != nil {
			for _, w := range psch.Windows {
				ctrl += w.End - w.Start
				marg += 2 * M
			}
		}
		rate := float64(s.sc.Link(k[1]).RateBps)
		ps.CtrlUtil = float64(ctrl) / float64(H)
		ps.MarginUtil = float64(marg) / float64(H)
		ps.BgUtil = float64(ps.BgBytes*8) / (simT / 1e9) / rate
		blocks := s.sch.BgBlocks(k[0], k[1])
		ps.BgBlocks = len(blocks)
		for _, b := range blocks {
			if b[1]-b[0] > ps.LargestBgBlock {
				ps.LargestBgBlock = b[1] - b[0]
			}
		}
		s.rep.Ports = append(s.rep.Ports, *ps)
	}
	// deterministic ordering for output
	sortFlows(s.rep)
}

func sortFlows(r *Report) {
	sort := func(n int, less func(i, j int) bool, swap func(i, j int)) {
		for i := 0; i < n; i++ {
			for j := i + 1; j < n; j++ {
				if less(j, i) {
					swap(i, j)
				}
			}
		}
	}
	sort(len(r.Flows), func(i, j int) bool { return r.Flows[i].FlowID < r.Flows[j].FlowID },
		func(i, j int) { r.Flows[i], r.Flows[j] = r.Flows[j], r.Flows[i] })
	sort(len(r.Bg), func(i, j int) bool { return r.Bg[i].FlowID < r.Bg[j].FlowID },
		func(i, j int) { r.Bg[i], r.Bg[j] = r.Bg[j], r.Bg[i] })
	sort(len(r.Ports), func(i, j int) bool {
		if r.Ports[i].Node != r.Ports[j].Node {
			return r.Ports[i].Node < r.Ports[j].Node
		}
		return r.Ports[i].Link < r.Ports[j].Link
	}, func(i, j int) { r.Ports[i], r.Ports[j] = r.Ports[j], r.Ports[i] })
}
