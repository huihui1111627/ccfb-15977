// Package web serves an interactive timetable viewer.
package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"

	"tassched/internal/gen"
	"tassched/internal/model"
	"tassched/internal/sched"
	"tassched/internal/sim"
	"tassched/internal/verify"
)

// ---------------------------------------------------------------------------
// JSON payload
// ---------------------------------------------------------------------------

// Payload is everything the browser needs for one scenario.
type Payload struct {
	Name     string              `json:"name"`
	Seed     int64               `json:"seed"`
	Scenario model.Scenario      `json:"scenario"`
	Table    *TablePayload       `json:"table,omitempty"`
	Stats    sched.Stats         `json:"stats"`
	Sim      *sim.Result         `json:"sim,omitempty"`
	Verify   *verify.TableReport `json:"verify,omitempty"`
	Error    string              `json:"error,omitempty"`
	Notes    []string            `json:"notes,omitempty"`
	Change   *ChangeView         `json:"change,omitempty"`
}

// ChangeView is the incremental-edit report shown after an add/delete.
type ChangeView struct {
	Op      string           `json:"op"`
	Flow    string           `json:"flow"`
	Moved   []sched.FlowMove `json:"moved"`
	NewFlow string           `json:"new_flow,omitempty"`
	Note    string           `json:"note,omitempty"`
	Evicted []string         `json:"evicted,omitempty"`
}

// TablePayload is the serialisable schedule.
type TablePayload struct {
	HyperPeriodNs  int64      `json:"hyper_period_ns"`
	TickNs         int64      `json:"tick_ns"`
	Feasible       bool       `json:"feasible"`
	Unscheduled    []string   `json:"unscheduled,omitempty"`
	Flows          []FlowView `json:"flows"`
	Ports          []PortView `json:"ports"`
	GuardNs        int64      `json:"guard_ns"`
	EndpointSkewNs int64      `json:"endpoint_skew_ns"`
}

// FlowView is a flow with absolute nominal times for one hyper-period.
type FlowView struct {
	ID           string      `json:"id"`
	PeriodNs     int64       `json:"period_ns"`
	DeadlineNs   int64       `json:"deadline_ns"`
	OffsetNs     int64       `json:"offset_ns"`
	MinLatencyNs int64       `json:"min_latency_ns"`
	LatencyNs    int64       `json:"latency_ns"`
	SlackNs      int64       `json:"slack_ns"`
	FrameBits    int64       `json:"frame_bits"`
	Stages       []StageView `json:"stages"`
	ArrivalNs    int64       `json:"arrival_ns"`
	CyclesInH    int         `json:"cycles_in_hyper"`
}

// StageView is one hop's timing for the viewer.
type StageView struct {
	Cycle      int    `json:"cycle"`
	Node       string `json:"node"`
	Toward     string `json:"toward"`
	LinkID     string `json:"link_id"`
	Queue      int    `json:"queue"`
	TxNs       int64  `json:"tx_ns"`
	PadNs      int64  `json:"pad_ns"`
	BgGuardNs  int64  `json:"bg_guard_ns"`
	BaseNs     int64  `json:"base_ns"`
	RelStartNs int64  `json:"rel_start_ns"`
	// Absolute times of cycle 0.
	StartNs int64 `json:"start_ns"`
	EndNs   int64 `json:"end_ns"`
	// Window the port is reserved [start-pad-bg, start+tx+pad).
	WinLoNs int64 `json:"win_lo_ns"`
	WinHiNs int64 `json:"win_hi_ns"`
}

// PortView is one physical egress port's timetable.
type PortView struct {
	Key        string         `json:"key"`
	Node       string         `json:"node"`
	Toward     string         `json:"toward"`
	Intervals  []IntervalView `json:"intervals"`
	Gaps       []GapView      `json:"gaps"`
	ControlNs  int64          `json:"control_ns"`
	MarginNs   int64          `json:"margin_ns"`
	ReservedNs int64          `json:"reserved_ns"`
	CapacityNs int64          `json:"capacity_ns"`
	UtilPct    float64        `json:"util_pct"`
	// BackgroundNs is the simulated background service in one hyper-period,
	// if a simulation was run.
	BackgroundNs     int64 `json:"background_ns"`
	BackgroundFrames int   `json:"background_frames"`
}

// IntervalView is a reserved slice of a port's timeline.
type IntervalView struct {
	Lo    int64  `json:"lo"`
	Hi    int64  `json:"hi"`
	Kind  string `json:"kind"`
	Flow  string `json:"flow"`
	Stage int    `json:"stage"`
	Queue int    `json:"queue"`
}

// GapView is free time on a port.
type GapView struct {
	Lo int64 `json:"lo"`
	Hi int64 `json:"hi"`
}

// BuildPayload assembles the full viewer payload from a scenario and its
// solved table.
func BuildPayload(name string, seed int64, sc model.Scenario, res *sched.Result, simRes *sim.Result) *Payload {
	p := &Payload{Name: name, Seed: seed, Scenario: sc}
	if res == nil {
		p.Error = "no table"
		return p
	}
	p.Stats = res.Stats
	p.Sim = simRes
	inst, ierr := verify.BuildInstance(sc)
	if ierr == nil {
		rep := verify.CheckTable(inst, res)
		p.Verify = &rep
	}
	tp := &TablePayload{
		HyperPeriodNs: res.H, TickNs: sc.TickNs, Feasible: res.Feasible,
		Unscheduled: res.Unscheduled, GuardNs: sc.GuardNs,
		EndpointSkewNs: sc.EndpointSkewNs,
	}
	// stage queue keyed by flow id + stage index, so each reserved interval
	// shows the queue actually used by that flow on this port.
	stageQueue := map[string]int{}
	for _, f := range res.Flows {
		fv := FlowView{
			ID: f.ID, PeriodNs: f.PeriodNs, DeadlineNs: f.DeadlineNs,
			OffsetNs: f.OffsetNs, MinLatencyNs: f.MinLatencyNs,
			LatencyNs: f.LatencyNs, SlackNs: f.SlackNs, FrameBits: f.FrameBits,
			CyclesInH: sched.CyclesPerHyper(&f, res.H),
		}
		for i := range f.Stages {
			st := f.Stages[i]
			start := f.StageStartAbs(i, 0)
			lo, hi := f.ReserveAbs(i, 0)
			fv.Stages = append(fv.Stages, StageView{
				Cycle: 0,
				Node:  st.Node, Toward: st.Toward, LinkID: st.LinkID,
				Queue: st.Queue, TxNs: st.TxNs, PadNs: st.PadNs,
				BgGuardNs: st.BgGuardNs, BaseNs: st.BaseNs,
				RelStartNs: f.RelStartNs[i],
				StartNs:    start, EndNs: start + st.TxNs,
				WinLoNs: lo, WinHiNs: hi,
			})
			stageQueue[fmt.Sprintf("%s/%d", f.ID, i)] = st.Queue
		}
		fv.ArrivalNs = f.ArrivalAbs(0)
		tp.Flows = append(tp.Flows, fv)
	}
	portOrder := append([]string(nil), res.PortOrder...)
	sort.Strings(portOrder)
	for _, key := range portOrder {
		cal := res.Ports[key]
		if cal == nil {
			continue
		}
		pv := PortView{Key: key, CapacityNs: res.H}
		pv.Node, pv.Toward = splitPortKey(key)
		for _, it := range cal.Items() {
			pv.Intervals = append(pv.Intervals, IntervalView{
				Lo: it.Lo, Hi: it.Hi, Kind: it.Kind, Flow: it.Flow,
				Stage: it.Stage, Queue: stageQueue[fmt.Sprintf("%s/%d", it.Flow, it.Stage)],
			})
			switch it.Kind {
			case "tx":
				pv.ControlNs += it.Hi - it.Lo
			default:
				pv.MarginNs += it.Hi - it.Lo
			}
		}
		pv.ReservedNs = pv.ControlNs + pv.MarginNs
		if pv.CapacityNs > 0 {
			pv.UtilPct = 100 * float64(pv.ReservedNs) / float64(pv.CapacityNs)
		}
		for _, g := range cal.Gaps() {
			pv.Gaps = append(pv.Gaps, GapView{Lo: g[0], Hi: g[1]})
		}
		if simRes != nil {
			if bg := simRes.Background[key]; bg != nil && simRes.CyclesSimulated > 0 {
				// Background stats cover the whole horizon; scale to one
				// hyper-period worth for display.
				n := int64(simRes.CyclesSimulated)
				pv.BackgroundNs = bg.ServiceNs / n
				pv.BackgroundFrames = bg.Frames / int(n)
			}
		}
		tp.Ports = append(tp.Ports, pv)
	}
	p.Table = tp
	return p
}

func splitPortKey(key string) (node, toward string) {
	for i := 0; i+2 <= len(key); i++ {
		if key[i] == '-' && key[i+1] == '>' {
			return key[:i], key[i+2:]
		}
	}
	return key, ""
}

// ---------------------------------------------------------------------------
// Server
// ---------------------------------------------------------------------------

// Server serves the viewer and the catalogued demo scenarios.
type Server struct {
	// scenarios is the ordered demo catalogue.
	scenarios []demo
}

type demo struct {
	Name string
	Seed int64
	Prof gen.Profile
}

// NewServer builds the demo catalogue.
func NewServer() *Server {
	s := &Server{}
	s.scenarios = []demo{
		{"Desalination plant (medium, seed 1)", 1, gen.Medium()},
		{"Desalination plant (medium, seed 2)", 2, gen.Medium()},
		{"Desalination plant (medium, seed 7)", 7, gen.Medium()},
		{"Industrial backbone (seed 1)", 1, gen.Industrial()},
		{"Industrial backbone (seed 2)", 2, gen.Industrial()},
		{"Industrial backbone (seed 3)", 3, gen.Industrial()},
		{"Tiny network, exhaustive-checked (seed 1)", 1, gen.Brute()},
		{"Tiny network, exhaustive-checked (seed 3)", 3, gen.Brute()},
	}
	return s
}

// Handler returns the HTTP handler tree.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/catalog", s.handleCatalog)
	mux.HandleFunc("/api/scenario", s.handleScenario)
	mux.HandleFunc("/api/simulate", s.handleSimulate)
	mux.HandleFunc("/api/edit", s.handleEdit)
	return mux
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(indexHTML))
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	type item struct {
		Index int    `json:"index"`
		Name  string `json:"name"`
		Seed  int64  `json:"seed"`
	}
	var out []item
	for i, d := range s.scenarios {
		out = append(out, item{i, d.Name, d.Seed})
	}
	writeJSON(w, out)
}

// scenarioResponse is what /api/scenario returns.
type scenarioResponse struct {
	Payload *Payload `json:"payload"`
}

func (s *Server) handleScenario(w http.ResponseWriter, r *http.Request) {
	d, ok := s.pick(r)
	if !ok {
		http.Error(w, "bad scenario index", http.StatusBadRequest)
		return
	}
	sc := gen.Generate(d.Seed, d.Prof)
	res, err := sched.Solve(sc, sched.Options{MaxRestarts: 8, MaxNodes: 200000})
	if err != nil {
		writeJSON(w, &Payload{Name: d.Name, Seed: d.Seed, Scenario: sc, Error: err.Error()})
		return
	}
	p := BuildPayload(d.Name, d.Seed, sc, res, nil)
	writeJSON(w, p)
}

// simulateRequest is the body of /api/simulate.
type simulateRequest struct {
	Index  int  `json:"index"`
	Cycles int  `json:"cycles"`
	Skew   bool `json:"skew"`
}

func (s *Server) handleSimulate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req simulateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Index < 0 || req.Index >= len(s.scenarios) {
		http.Error(w, "bad index", http.StatusBadRequest)
		return
	}
	if req.Cycles <= 0 {
		req.Cycles = 200
	}
	if req.Cycles > 20000 {
		req.Cycles = 20000
	}
	d := s.scenarios[req.Index]
	sc := gen.Generate(d.Seed, d.Prof)
	res, err := sched.Solve(sc, sched.Options{MaxRestarts: 8, MaxNodes: 200000})
	if err != nil || !res.Feasible {
		msg := "solve failed"
		if err != nil {
			msg = err.Error()
		}
		writeJSON(w, map[string]string{"error": msg})
		return
	}
	opt := sim.Options{Cycles: req.Cycles, Background: true}
	if req.Skew {
		opt.SkewNs = worstCaseSkew(sc)
	}
	simRes, err := sim.Run(sc, res, opt)
	if err != nil {
		writeJSON(w, map[string]string{"error": err.Error()})
		return
	}
	p := BuildPayload(d.Name, d.Seed, sc, res, simRes)
	writeJSON(w, p)
}

// editRequest is the body of /api/edit. It adds or removes a flow relative to
// the scenario's solved table and returns the new payload plus the change
// report showing exactly which flows moved.
type editRequest struct {
	Index int    `json:"index"`
	Op    string `json:"op"`   // "add" or "delete"
	Flow  string `json:"flow"` // flow id to add (cloned) or delete
	// For add: the template flow id to clone, or "new" for a synthetic flow.
	Template string `json:"template"`
	// MinMove allows re-placing the fewest contending flows when a strict add
	// does not fit.
	MinMove bool `json:"min_move"`
}

func (s *Server) handleEdit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req editRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Index < 0 || req.Index >= len(s.scenarios) {
		http.Error(w, "bad index", http.StatusBadRequest)
		return
	}
	d := s.scenarios[req.Index]
	sc := gen.Generate(d.Seed, d.Prof)
	prev, err := sched.Solve(sc, sched.Options{MaxRestarts: 8, MaxNodes: 200000})
	if err != nil || !prev.Feasible {
		writeJSON(w, map[string]any{"error": "the base scenario has no feasible table"})
		return
	}
	var change sched.Change
	switch req.Op {
	case sched.OpDelete:
		var victim model.Flow
		found := false
		for _, f := range sc.Flows {
			if f.ID == req.Flow {
				victim = f
				found = true
			}
		}
		if !found {
			writeJSON(w, map[string]any{"error": "no such flow"})
			return
		}
		change = sched.Change{Op: sched.OpDelete, Flow: victim}
	case sched.OpAdd:
		// Clone the requested template (or the first flow) into a new id.
		var tpl model.Flow
		found := false
		for _, f := range sc.Flows {
			if f.ID == req.Template || (req.Template == "" && !found) {
				tpl = f
				found = true
				if f.ID == req.Template {
					break
				}
			}
		}
		if !found {
			writeJSON(w, map[string]any{"error": "no template flow"})
			return
		}
		n := 1
		for {
			tpl.ID = fmt.Sprintf("%s#%d", req.Template, n)
			dup := false
			for _, f := range sc.Flows {
				if f.ID == tpl.ID {
					dup = true
				}
			}
			if !dup {
				break
			}
			n++
		}
		tpl.OffsetNs = 0
		tpl.DeadlineNs = tpl.PeriodNs
		change = sched.Change{Op: sched.OpAdd, Flow: tpl}
	default:
		writeJSON(w, map[string]any{"error": "unknown op"})
		return
	}
	next, rep, err := sched.Update(sc, prev, change, sched.Options{AllowMinMove: req.MinMove})
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	if !rep.Feasible || rep.Undone {
		writeJSON(w, map[string]any{
			"ok": false, "note": rep.Note,
			"moved": rep.Moved, "undone": rep.Undone,
		})
		return
	}
	// Build the new scenario matching the new table for the viewer.
	newSC := sc
	if req.Op == sched.OpDelete {
		var keep []model.Flow
		for _, f := range sc.Flows {
			if f.ID != change.Flow.ID {
				keep = append(keep, f)
			}
		}
		newSC.Flows = keep
	} else {
		newSC.Flows = append(append([]model.Flow(nil), sc.Flows...), change.Flow)
	}
	p := BuildPayload(d.Name, d.Seed, newSC, next, nil)
	p.Change = &ChangeView{
		Op: change.Op, Flow: change.Flow.ID, Moved: rep.Moved,
		NewFlow: rep.NewFlow, Note: rep.Note, Evicted: rep.Evicted,
	}
	writeJSON(w, p)
}

// worstCaseSkew assigns each switch its maximum clock offset, alternating
// sign by node index so neighbouring switches disagree as much as allowed.
func worstCaseSkew(sc model.Scenario) map[string]int64 {
	out := map[string]int64{}
	for i, n := range sc.Topology.Nodes {
		if i%2 == 0 {
			out[n.ID] = n.MaxSkewNs
		} else {
			out[n.ID] = -n.MaxSkewNs
		}
	}
	return out
}

func (s *Server) pick(r *http.Request) (demo, bool) {
	idx := 0
	if v := r.URL.Query().Get("index"); v != "" {
		n := 0
		for _, c := range v {
			if c < '0' || c > '9' {
				return demo{}, false
			}
			n = n*10 + int(c-'0')
		}
		idx = n
	}
	if idx < 0 || idx >= len(s.scenarios) {
		return demo{}, false
	}
	return s.scenarios[idx], true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}
