package model

import "testing"

func TestTxTime(t *testing.T) {
	l := Link{Bps: 1_000_000_000, OverheadBits: 0}
	if got := l.TxTimeNs(1000); got != 1000 {
		t.Fatalf("1kbit over 1Gbps = %d ns, want 1000", got)
	}
	l.OverheadBits = 160
	if got := l.TxTimeNs(1000); got != 1160 {
		t.Fatalf("with overhead = %d, want 1160", got)
	}
	// Rounding up for a rate that does not divide evenly.
	l2 := Link{Bps: 1_100_000_000}
	if got := l2.TxTimeNs(1500); got != 1364 { // ceil(1500e9/1.1e9)=1364
		t.Fatalf("got %d, want 1364", got)
	}
}

func TestHyperPeriod(t *testing.T) {
	flows := []Flow{{PeriodNs: 100_000}, {PeriodNs: 200_000}, {PeriodNs: 300_000}}
	if got := HyperPeriodNs(flows); got != 600_000 {
		t.Fatalf("H = %d, want 600000", got)
	}
	if got := HyperPeriodNs(nil); got != 0 {
		t.Fatalf("empty H = %d, want 0", got)
	}
}

func TestBuildIndexRejectsBad(t *testing.T) {
	cases := []Topology{
		{Nodes: []Node{{ID: "a", Queues: 2}, {ID: "a", Queues: 2}}},
		{Nodes: []Node{{ID: "a", Queues: 1}}},
		{Nodes: []Node{{ID: "a", Queues: 2}}, Links: []Link{{ID: "l", From: "a", To: "b", Bps: 1}}},
		{Nodes: []Node{{ID: "a", Queues: 2}, {ID: "b", Queues: 2}},
			Links: []Link{{ID: "l", From: "a", To: "b", Bps: 1}, {ID: "m", From: "b", To: "a", Bps: 1}}},
	}
	for i, topo := range cases {
		if _, err := BuildIndex(topo); err == nil {
			t.Fatalf("case %d: expected error", i)
		}
	}
}

func TestResolveRoutes(t *testing.T) {
	topo := Topology{
		Nodes: []Node{{ID: "a", Queues: 2}, {ID: "b", Queues: 2}, {ID: "c", Queues: 2}},
		Links: []Link{
			{ID: "ab", From: "a", To: "b", Bps: 1_000_000_000, OverheadBits: 0},
			{ID: "bc", From: "b", To: "c", Bps: 1_000_000_000, OverheadBits: 0},
		},
	}
	idx, err := BuildIndex(topo)
	if err != nil {
		t.Fatal(err)
	}
	f := Flow{
		ID: "f", Start: "a", End: "c", Path: []string{"b"},
		SrcBps: 1_000_000_000, DstBps: 1_000_000_000,
		FrameBits: 1000, PeriodNs: 1_000_000, DeadlineNs: 1_000_000, OffsetNs: 0,
	}
	routes, err := ResolveRoutes(idx, []Flow{f})
	if err != nil {
		t.Fatal(err)
	}
	if len(routes[0].Stages) != 3 {
		t.Fatalf("want 3 stages, got %d", len(routes[0].Stages))
	}
	// Reverse link should exist.
	if _, ok := idx.Link("c", "b"); !ok {
		t.Fatal("reverse link missing")
	}
	// Unknown link rejected.
	bad := f
	bad.Path = []string{"x"}
	if _, err := ResolveRoutes(idx, []Flow{bad}); err == nil {
		t.Fatal("expected error for unknown node")
	}
}
