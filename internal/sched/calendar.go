package sched

import "sort"

// Interval is a half-open reserved interval [Lo,Hi) in the hyper-period.
type Interval struct {
	Lo, Hi int64
	Flow   string
	Stage  int
	// Kind is "tx" for the frame's own transmission slot, "skew" for the
	// clock-skew margin, "bg" for the background guard, or "reserve" when a
	// whole reservation is stored as one piece.
	Kind string
}

// Calendar holds the reservations of one physical egress port within [0,H).
// Entries never overlap and are sorted by Lo.
type Calendar struct {
	H     int64
	Port  string
	items []Interval
}

func newCalendar(port string, H int64) *Calendar { return &Calendar{H: H, Port: port} }

// AddReservation stores a stage's reservation at the given nominal start,
// split into its background guard, skew margins and transmission, so that the
// viewer can attribute every reserved nanosecond. All pieces must fit.
func (c *Calendar) AddReservation(flow string, stage int, st StagePlan, start int64) bool {
	lo, hi := st.Reserve(start)
	// Four contiguous pieces: bg guard, leading skew, tx, trailing skew.
	type piece struct {
		lo, hi int64
		kind   string
	}
	pieces := []piece{
		{lo, start - st.PadNs, "bg"},
		{start - st.PadNs, start, "skew"},
		{start, start + st.TxNs, "tx"},
		{start + st.TxNs, hi, "skew"},
	}
	for _, p := range pieces {
		if p.hi <= p.lo {
			continue
		}
		if !c.AddInterval(p.lo, p.hi, flow, stage, p.kind) {
			return false
		}
	}
	return true
}

// AddInterval inserts [lo,hi) with wraparound. It returns false if it overlaps
// an existing reservation or is wider than H. The insertion is atomic: on
// failure the calendar is unchanged.
func (c *Calendar) AddInterval(lo, hi int64, flow string, stage int, kind string) bool {
	if hi <= lo {
		return true
	}
	if hi-lo > c.H {
		return false
	}
	width := hi - lo
	lo = mod(lo, c.H)
	hi = lo + width
	if hi <= c.H {
		return c.insertPiece(Interval{Lo: lo, Hi: hi, Flow: flow, Stage: stage, Kind: kind})
	}
	if !c.freePieceNoWrap(lo, c.H) || !c.freePieceNoWrap(0, hi-c.H) {
		return false
	}
	c.insertPiece(Interval{Lo: lo, Hi: c.H, Flow: flow, Stage: stage, Kind: kind})
	c.insertPiece(Interval{Lo: 0, Hi: hi - c.H, Flow: flow, Stage: stage, Kind: kind})
	return true
}

// freePieceNoWrap reports whether [lo,hi) is free assuming 0<=lo<=hi<=H.
func (c *Calendar) freePieceNoWrap(lo, hi int64) bool {
	if hi <= lo {
		return true
	}
	i := sort.Search(len(c.items), func(i int) bool { return c.items[i].Hi > lo })
	return i == len(c.items) || c.items[i].Lo >= hi
}

func (c *Calendar) insertPiece(e Interval) bool {
	i := sort.Search(len(c.items), func(i int) bool { return c.items[i].Lo >= e.Lo })
	if i < len(c.items) && c.items[i].Lo < e.Hi {
		return false
	}
	if i > 0 && c.items[i-1].Hi > e.Lo {
		return false
	}
	c.items = append(c.items, Interval{})
	copy(c.items[i+1:], c.items[i:])
	c.items[i] = e
	return true
}

// Free reports whether [lo,hi) is entirely unreserved.
func (c *Calendar) Free(lo, hi int64) bool {
	if hi <= lo {
		return true
	}
	if hi-lo > c.H {
		return false
	}
	width := hi - lo
	lo = mod(lo, c.H)
	hi = lo + width
	if hi <= c.H {
		return c.freePieceNoWrap(lo, hi)
	}
	return c.freePieceNoWrap(lo, c.H) && c.freePieceNoWrap(0, hi-c.H)
}

// BlockDelta reports whether [lo,hi) collides and, if so, the smallest shift
// to the right that clears every interval it currently overlaps. The result is
// the maximum over overlapping entries of (entry.Hi - lo), which is positive.
// Entries wrapped past H are considered at their copy in [0,H).
func (c *Calendar) BlockDelta(lo, hi int64) (bool, int64) {
	if hi <= lo {
		return false, 0
	}
	width := hi - lo
	if width > c.H {
		return true, width
	}
	lo = mod(lo, c.H)
	hi = lo + width
	var delta int64
	blocked := false
	consider := func(entryHi int64) {
		blocked = true
		// The entry ends at entryHi; shift far enough that lo' >= entryHi.
		if s := entryHi - lo; s > delta {
			delta = s
		}
	}
	// Entries in [0,H) can be hit directly, or via their -H/+H copy.
	for _, shift := range []int64{-c.H, 0, c.H} {
		i := sort.Search(len(c.items), func(i int) bool { return c.items[i].Hi+shift > lo })
		for ; i < len(c.items) && c.items[i].Lo+shift < hi; i++ {
			consider(c.items[i].Hi + shift)
		}
	}
	if delta <= 0 && blocked {
		delta = width
	}
	return blocked, delta
}

// ReservedNs returns the total reserved time in [0,H).
func (c *Calendar) ReservedNs() int64 {
	var s int64
	for _, e := range c.items {
		s += e.Hi - e.Lo
	}
	return s
}

// ReservedByKind returns reserved time split by Kind.
func (c *Calendar) ReservedByKind() map[string]int64 {
	m := map[string]int64{}
	for _, e := range c.items {
		m[e.Kind] += e.Hi - e.Lo
	}
	return m
}

// Gaps returns free intervals in [0,H), sorted. Empty gaps are omitted.
func (c *Calendar) Gaps() [][2]int64 {
	var out [][2]int64
	prev := int64(0)
	for _, e := range c.items {
		if e.Lo > prev {
			out = append(out, [2]int64{prev, e.Lo})
		}
		if e.Hi > prev {
			prev = e.Hi
		}
	}
	if prev < c.H {
		out = append(out, [2]int64{prev, c.H})
	}
	return out
}

// Items returns a copy of the reservations.
func (c *Calendar) Items() []Interval { return append([]Interval(nil), c.items...) }

func mod(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}
