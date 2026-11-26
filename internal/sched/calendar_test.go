package sched

import "testing"

func TestCalendarWrap(t *testing.T) {
	c := newCalendar("p", 1000)
	// [900,1100) wraps to [900,1000) and [0,100).
	if !c.AddInterval(900, 1100, "a", 0, "tx") {
		t.Fatal("add wrap failed")
	}
	if c.Free(950, 960) {
		t.Fatal("950-960 should be reserved")
	}
	if c.Free(0, 100) {
		t.Fatal("0-100 should be reserved from wrapped part")
	}
	if !c.Free(100, 110) {
		t.Fatal("100-110 should be free")
	}
	if c.ReservedNs() != 200 {
		t.Fatalf("reserved=%d want 200", c.ReservedNs())
	}
	gaps := c.Gaps()
	if len(gaps) != 1 || gaps[0] != [2]int64{100, 900} {
		t.Fatalf("gaps=%v", gaps)
	}
	// A range that straddles the wrap and hits the reserved head must fail.
	if c.AddInterval(1000, 1050, "b", 0, "tx") {
		t.Fatal("overlap with wrapped [0,50) accepted")
	}
	if c.Free(1000, 1050) {
		t.Fatal("[1000,1050) maps to [0,50) which is reserved")
	}
}

func TestCalendarOverlap(t *testing.T) {
	c := newCalendar("p", 1000)
	if !c.AddInterval(100, 200, "a", 0, "tx") {
		t.Fatal("first add")
	}
	if c.AddInterval(150, 250, "b", 0, "tx") {
		t.Fatal("overlap accepted")
	}
	if c.AddInterval(200, 300, "b", 0, "tx") != true {
		t.Fatal("touching should be allowed")
	}
	if !c.AddInterval(700, 750, "d", 0, "tx") {
		t.Fatal("unrelated range should fit")
	}
}

func TestBlockDelta(t *testing.T) {
	c := newCalendar("p", 1000)
	c.AddInterval(100, 200, "a", 0, "tx")
	c.AddInterval(400, 500, "b", 0, "tx")
	// [150,250) hits the 100-200 entry; the range start must move to 200.
	b, d := c.BlockDelta(150, 250)
	if !b || d != 50 {
		t.Fatalf("b=%v d=%d want true,50", b, d)
	}
	b, _ = c.BlockDelta(200, 400)
	if b {
		t.Fatal("free range flagged blocked")
	}
	// Wrapped query: [990,1010) maps to [990,1000) U [0,10), free here.
	b, _ = c.BlockDelta(990, 1010)
	if b {
		t.Fatal("wrapped free range flagged blocked")
	}
}
