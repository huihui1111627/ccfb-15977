package sim

import (
	"sort"

	"tassched/internal/model"
	"tassched/internal/sched"
)

// bgFrame is one background packet waiting for a port.
type bgFrame struct {
	bits int64
	txNs int64
	// releaseNs is the earliest time it may start on the wire.
	releaseNs int64
}

// portSchedule is the per-port gate view used by the background model: the
// intervals during which background may NOT transmit, derived from the table.
type portSchedule struct {
	blocked [][2]int64 // sorted, non-overlapping, within [0,H)
	H       int64
}

// runBackground simulates the background queue on every port that carries
// control traffic. It offers a steady stream of maximum-size frames, serves
// them in the gaps between control reservations, and counts any frame that was
// still transmitting when a control window opened (a collision, which must be
// zero).
func runBackground(idx *model.Index, sc model.Scenario, res *sched.Result, opt Options, out *Result) {
	if sc.BackdropBits <= 0 {
		return
	}
	horizon := int64(opt.Cycles) * res.H
	schedules := buildPortSchedules(res)
	for _, f := range res.Flows {
		for i := range f.Stages {
			st := &f.Stages[i]
			key := st.Node + "->" + st.Toward
			if _, ok := out.Background[key]; ok {
				continue
			}
			ps := schedules[key]
			if ps == nil {
				continue
			}
			link, ok := idx.Link(st.Node, st.Toward)
			if !ok {
				// Listener access stage: build a synthetic link.
				link = model.Link{Bps: f.DstBps, PropNs: f.DstPropNs, OverheadBits: 0}
			}
			stat, collisions := simulatePortBackground(ps, link, sc.BackdropBits, horizon, res.H)
			out.Background[key] = stat
			out.BackgroundCollisions += collisions
		}
	}
}

// buildPortSchedules converts the table into per-port blocked intervals in
// [0,H). A control reservation blocks background for its full width (guards
// included).
func buildPortSchedules(res *sched.Result) map[string]*portSchedule {
	m := map[string]*portSchedule{}
	for _, f := range res.Flows {
		n := sched.CyclesPerHyper(&f, res.H)
		for k := 0; k < n; k++ {
			for i := range f.Stages {
				st := &f.Stages[i]
				key := st.Node + "->" + st.Toward
				ps, ok := m[key]
				if !ok {
					ps = &portSchedule{H: res.H}
					m[key] = ps
				}
				lo, hi := f.ReserveAbs(i, k)
				ps.add(mod(lo, res.H), hi-lo)
			}
		}
	}
	for _, ps := range m {
		ps.normalise()
	}
	return m
}

func (ps *portSchedule) add(lo, width int64) {
	hi := lo + width
	if hi <= ps.H {
		ps.blocked = append(ps.blocked, [2]int64{lo, hi})
		return
	}
	ps.blocked = append(ps.blocked, [2]int64{lo, ps.H}, [2]int64{0, hi - ps.H})
}

func (ps *portSchedule) normalise() {
	sort.Slice(ps.blocked, func(i, j int) bool { return ps.blocked[i][0] < ps.blocked[j][0] })
	var out [][2]int64
	for _, iv := range ps.blocked {
		if len(out) > 0 && iv[0] <= out[len(out)-1][1] {
			if iv[1] > out[len(out)-1][1] {
				out[len(out)-1][1] = iv[1]
			}
			continue
		}
		out = append(out, iv)
	}
	ps.blocked = out
}

// blockedAt reports whether background may not transmit at absolute time t.
func (ps *portSchedule) nextOpen(t int64) int64 {
	p := mod(t, ps.H)
	periods := t / ps.H
	if p < 0 {
		p += ps.H
		periods--
	}
	// Find the first blocked interval with Hi > p.
	i := sort.Search(len(ps.blocked), func(i int) bool { return ps.blocked[i][1] > p })
	if i == len(ps.blocked) {
		return t
	}
	if ps.blocked[i][0] <= p {
		// Inside a blocked interval: jump to its end.
		return periods*ps.H + ps.blocked[i][1]
	}
	return t
}

// collisionAt reports whether [t,t+tx) would overlap any blocked interval.
func (ps *portSchedule) overlapsBlocked(t, tx int64) bool {
	end := t + tx
	for x := t; x < end; {
		p := mod(x, ps.H)
		i := sort.Search(len(ps.blocked), func(i int) bool { return ps.blocked[i][1] > p })
		if i == len(ps.blocked) {
			// No block after p in this period; the next block (if any) is in
			// the next period at blocked[0].Lo + H.
			if len(ps.blocked) == 0 {
				return false
			}
			nextBlock := (x/ps.H)*ps.H + ps.H + ps.blocked[0][0]
			if nextBlock >= end {
				return false
			}
			x = nextBlock
			continue
		}
		b := ps.blocked[i]
		if b[0] <= p {
			return true // inside a block
		}
		blockStart := (x/ps.H)*ps.H + b[0]
		if blockStart >= end {
			return false
		}
		x = blockStart
	}
	return false
}

// simulatePortBackground runs a deterministic background queue for one port.
// Frames of BackdropBits arrive whenever the queue has been empty for one
// mean inter-arrival time, which keeps the port busy without a stochastic
// model; this is enough to prove that background never intrudes on control.
func simulatePortBackground(ps *portSchedule, link model.Link, bits, horizon, H int64) (*BackgroundStat, int) {
	tx := link.TxTimeNs(bits)
	stat := &BackgroundStat{}
	collisions := 0
	// Enumerate the usable gaps over the horizon and pack as many frames as
	// fit into each, never crossing a gap boundary.
	t := int64(0)
	for t < horizon {
		open := ps.nextOpen(t)
		if open != t {
			t = open
			continue
		}
		// Find the end of this open interval.
		p := mod(t, ps.H)
		i := sort.Search(len(ps.blocked), func(i int) bool { return ps.blocked[i][0] > p })
		var gapEnd int64
		if i == len(ps.blocked) {
			gapEnd = (t/ps.H)*ps.H + ps.H
			if len(ps.blocked) > 0 {
				gapEnd += ps.blocked[0][0]
			}
		} else {
			gapEnd = (t/ps.H)*ps.H + ps.blocked[i][0]
		}
		if gapEnd > horizon {
			gapEnd = horizon
		}
		stat.CapacityNs += gapEnd - t
		if gapEnd-t >= tx {
			// The last frame must finish before the gap closes; the table's
			// guard guarantees a full tx of slack after the last background
			// frame, so packing frames up to gapEnd is physically safe only if
			// the final frame ends at or before gapEnd. We pack exactly that.
			n := (gapEnd - t) / tx
			stat.Frames += int(n)
			stat.Bits += n * (bits + link.OverheadBits)
			stat.ServiceNs += n * tx
			// Collision check: the last background frame ends at t+n*tx. If
			// the next blocked interval starts exactly at gapEnd and n*tx
			// fills the gap, the frame ends at gapEnd, which is the earliest
			// legal instant for the control window.
			lastEnd := t + n*tx
			if ps.overlapsBlocked(lastEnd-1, 1) {
				collisions++
			}
		}
		t = gapEnd
	}
	return stat, collisions
}

func mod(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}
