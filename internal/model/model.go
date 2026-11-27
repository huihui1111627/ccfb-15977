// Package model defines the network scenario and the computed schedule.
//
// All times are integer nanoseconds. The scheduler works on a discrete time
// grid (Scenario.Granularity): every scheduled send time is a multiple of the
// granularity. Feasibility is defined with respect to that grid (see README).
package model

import "fmt"

type NodeKind string

const (
	SwitchNode NodeKind = "switch"
	HostNode   NodeKind = "host"
)

type Node struct {
	ID        int      `json:"id"`
	Name      string   `json:"name"`
	Kind      NodeKind `json:"kind"`
	ProcDelay int64    `json:"procDelay"` // switch processing delay, ns (0 for hosts)
}

// Link is full-duplex; an egress port is identified by (node, link).
type Link struct {
	ID        int   `json:"id"`
	A         int   `json:"a"`
	B         int   `json:"b"`
	RateBps   int64 `json:"rateBps"`
	PropDelay int64 `json:"propDelay"` // ns
}

// Flow is a periodic control flow.
type Flow struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Src      int    `json:"src"`
	Dst      int    `json:"dst"`
	Period   int64  `json:"period"`   // ns
	Deadline int64  `json:"deadline"` // ns, relative to release
	Size     int64  `json:"size"`     // bytes per packet
	Path     []int  `json:"path"`     // link IDs, src -> dst
}

// BgFlow is a background (best-effort) traffic flow: video, reports, ...
type BgFlow struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Src        int    `json:"src"`
	Dst        int    `json:"dst"`
	Class      int    `json:"class"` // egress queue 0..2
	OfferedBps int64  `json:"offeredBps"`
	MaxSize    int64  `json:"maxSize"` // bytes
	Path       []int  `json:"path"`
}

type Scenario struct {
	Name        string   `json:"name"`
	Granularity int64    `json:"granularity"` // ns; all send times are multiples of this
	ClockMargin int64    `json:"clockMargin"` // ns; max |clock offset| between any two nodes
	Nodes       []Node   `json:"nodes"`
	Links       []Link   `json:"links"`
	Flows       []Flow   `json:"flows"`
	BgFlows     []BgFlow `json:"bgFlows"`
}

func (sc *Scenario) Node(id int) *Node { return &sc.Nodes[id] }
func (sc *Scenario) Link(id int) *Link { return &sc.Links[id] }

// TxTimeNs returns the serialization time of size bytes at rate, in ns.
func TxTimeNs(sizeBytes, rateBps int64) int64 {
	return (sizeBytes*8*1_000_000_000 + rateBps - 1) / rateBps
}

func AlignUp(x, g int64) int64 {
	if x%g == 0 {
		return x
	}
	return (x/g + 1) * g
}

// NodeSeq returns the node sequence v0..vn for a path of link IDs starting at src.
func (sc *Scenario) NodeSeq(src int, path []int) ([]int, error) {
	seq := []int{src}
	cur := src
	for _, lid := range path {
		l := sc.Link(lid)
		var next int
		switch cur {
		case l.A:
			next = l.B
		case l.B:
			next = l.A
		default:
			return nil, fmt.Errorf("link %d not incident to node %d", lid, cur)
		}
		seq = append(seq, next)
		cur = next
	}
	return seq, nil
}

// Route computes a shortest (hop-count) path of link IDs from src to dst.
func (sc *Scenario) Route(src, dst int) ([]int, error) {
	if src == dst {
		return nil, fmt.Errorf("src == dst (%d)", src)
	}
	adj := map[int][]int{} // node -> link IDs
	for _, l := range sc.Links {
		adj[l.A] = append(adj[l.A], l.ID)
		adj[l.B] = append(adj[l.B], l.ID)
	}
	prevNode := map[int]int{src: -1}
	prevLink := map[int]int{src: -1}
	queue := []int{src}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == dst {
			var path []int
			for n := dst; n != src; n = prevNode[n] {
				path = append([]int{prevLink[n]}, path...)
			}
			return path, nil
		}
		for _, lid := range adj[cur] {
			l := sc.Link(lid)
			next := l.A
			if next == cur {
				next = l.B
			}
			if _, seen := prevNode[next]; !seen {
				prevNode[next] = cur
				prevLink[next] = lid
				queue = append(queue, next)
			}
		}
	}
	return nil, fmt.Errorf("no route %d -> %d", src, dst)
}

// Hyperperiod is the LCM of all control-flow periods.
func (sc *Scenario) Hyperperiod() int64 {
	h := int64(1)
	for _, f := range sc.Flows {
		h = lcm(h, f.Period)
	}
	return h
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
func lcm(a, b int64) int64 { return a / gcd(a, b) * b }

// Validate checks structural sanity and fills in routes when missing.
func (sc *Scenario) Validate() error {
	for i := range sc.Flows {
		f := &sc.Flows[i]
		if f.Deadline > f.Period {
			return fmt.Errorf("flow %s: deadline > period", f.Name)
		}
		if len(f.Path) == 0 {
			p, err := sc.Route(f.Src, f.Dst)
			if err != nil {
				return fmt.Errorf("flow %s: %v", f.Name, err)
			}
			f.Path = p
		}
	}
	for i := range sc.BgFlows {
		b := &sc.BgFlows[i]
		if len(b.Path) == 0 {
			p, err := sc.Route(b.Src, b.Dst)
			if err != nil {
				return fmt.Errorf("bg %s: %v", b.Name, err)
			}
			b.Path = p
		}
	}
	return nil
}
