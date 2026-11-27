package model

// Window is one scheduled transmission on one egress port.
// The packet occupies the wire during [Start, End); with the clock margin
// the port is considered occupied during [Start-M, End+M).
type Window struct {
	FlowID   int   `json:"flow"`
	Instance int   `json:"instance"`
	Hop      int   `json:"hop"`
	Start    int64 `json:"start"` // ns within hyperperiod
	End      int64 `json:"end"`
	Queue    int   `json:"queue"`
}

type PortSchedule struct {
	Node    int      `json:"node"`
	Link    int      `json:"link"`
	Windows []Window `json:"windows"`
}

type HopSched struct {
	Node       int   `json:"node"` // egress node
	Link       int   `json:"link"`
	Start      int64 `json:"start"`
	End        int64 `json:"end"`
	ArriveNext int64 `json:"arriveNext"` // arrival at next node (End + propDelay)
}

type InstanceSched struct {
	Instance int        `json:"instance"`
	Release  int64      `json:"release"`
	Hops     []HopSched `json:"hops"`
	Arrival  int64      `json:"arrival"` // at destination, within hyperperiod
	E2E      int64      `json:"e2e"`     // Arrival - Release
}

type FlowSched struct {
	FlowID    int             `json:"flowId"`
	Instances []InstanceSched `json:"instances"`
	Jitter    int64           `json:"jitter"` // max E2E - min E2E across instances
}

type Schedule struct {
	Hyperperiod int64          `json:"hyperperiod"`
	Margin      int64          `json:"margin"`
	Granularity int64          `json:"granularity"`
	Feasible    bool           `json:"feasible"`
	Message     string         `json:"message,omitempty"`
	Ports       []PortSchedule `json:"ports"`
	Flows       []FlowSched    `json:"flows"`
}

// FindPort returns the schedule of one egress port, or nil.
func (s *Schedule) FindPort(node, link int) *PortSchedule {
	for i := range s.Ports {
		if s.Ports[i].Node == node && s.Ports[i].Link == link {
			return &s.Ports[i]
		}
	}
	return nil
}

// BgBlocks returns the background-available intervals within [0, H)
// (complement of the occupied intervals incl. margin), merged circularly.
func (s *Schedule) BgBlocks(node, link int) [][2]int64 {
	ps := s.FindPort(node, link)
	H := s.Hyperperiod
	M := s.Margin
	var occ [][2]int64
	if ps != nil {
		for _, w := range ps.Windows {
			occ = append(occ, [2]int64{w.Start - M, w.End + M})
		}
	}
	if len(occ) == 0 {
		return [][2]int64{{0, H}}
	}
	// normalize into [0,H): split out-of-range parts
	var segs [][2]int64
	for _, o := range occ {
		lo, hi := o[0], o[1]
		if hi <= 0 || lo >= H {
			// still affects the cycle via wrap; shift into range
			for hi <= 0 {
				lo += H
				hi += H
			}
			for lo >= H {
				lo -= H
				hi -= H
			}
		}
		if lo < 0 {
			segs = append(segs, [2]int64{0, hi})
			segs = append(segs, [2]int64{lo + H, H})
		} else if hi > H {
			segs = append(segs, [2]int64{lo, H})
			segs = append(segs, [2]int64{0, hi - H})
		} else {
			segs = append(segs, [2]int64{lo, hi})
		}
	}
	// sort & merge
	for i := 0; i < len(segs); i++ {
		for j := i + 1; j < len(segs); j++ {
			if segs[j][0] < segs[i][0] {
				segs[i], segs[j] = segs[j], segs[i]
			}
		}
	}
	var merged [][2]int64
	for _, sg := range segs {
		if len(merged) > 0 && sg[0] <= merged[len(merged)-1][1] {
			if sg[1] > merged[len(merged)-1][1] {
				merged[len(merged)-1][1] = sg[1]
			}
		} else {
			merged = append(merged, sg)
		}
	}
	// complement
	var blocks [][2]int64
	cur := int64(0)
	for _, iv := range merged {
		if iv[0] > cur {
			blocks = append(blocks, [2]int64{cur, iv[0]})
		}
		if iv[1] > cur {
			cur = iv[1]
		}
	}
	if cur < H {
		blocks = append(blocks, [2]int64{cur, H})
	}
	// merge first/last if they touch across the boundary
	if len(blocks) >= 2 && blocks[0][0] == 0 && blocks[len(blocks)-1][1] == H {
		first := blocks[0]
		blocks = append([][2]int64{{blocks[len(blocks)-1][0], first[1] + H}}, blocks[1:len(blocks)-1]...)
	}
	return blocks
}
