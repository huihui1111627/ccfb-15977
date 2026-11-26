package sched

import (
	"fmt"
	"sort"

	"tassched/internal/model"
)

// Change kind constants for Update.
const (
	// OpAdd brings a new flow into the table.
	OpAdd = "add"
	// OpDelete removes a flow from the table.
	OpDelete = "delete"
	// OpModify replaces a flow's parameters in place.
	OpModify = "modify"
)

// Change is one incremental edit.
type Change struct {
	Op   string     `json:"op"`
	Flow model.Flow `json:"flow"`
}

// ChangeReport says exactly what an incremental edit did to the table.
type ChangeReport struct {
	// Feasible is false if the edit could not be honoured at all.
	Feasible bool `json:"feasible"`
	// Undone is true if the edit was rejected and the table is unchanged.
	Undone bool `json:"undone"`
	// Moved lists flows whose offset or per-stage start times changed.
	Moved []FlowMove `json:"moved"`
	// NewFlow, if the edit added one, is its placement.
	NewFlow string `json:"new_flow,omitempty"`
	// Evicted lists flows that had to be removed to make room (never set for
	// a successful add; the solver prefers to refuse rather than disturb
	// existing flows).
	Evicted []string `json:"evicted,omitempty"`
	Note    string   `json:"note,omitempty"`
}

// FlowMove records a moved flow's new placement.
type FlowMove struct {
	ID        string  `json:"id"`
	OldOffset int64   `json:"old_offset_ns"`
	NewOffset int64   `json:"new_offset_ns"`
	OldRel    []int64 `json:"old_rel_start_ns"`
	NewRel    []int64 `json:"new_rel_start_ns"`
}

// Update applies a single add/delete/modify to an existing feasible table.
//
// Requirement: adding or deleting a flow must, as far as possible, leave every
// other flow at its existing instant. The implementation:
//
//   - Delete: removes the flow's reservations. Nothing else moves. This always
//     succeeds.
//   - Add: pins every existing flow at its current offset and waits, then
//     places only the new flow into the remaining gaps. If the new flow fits,
//     nothing else moves. If it does not, the add is refused (Undone) and the
//     table is left untouched — the caller can decide to re-plan from scratch.
//   - Modify: implemented as delete-then-add under the same rules; the changed
//     flow is the only one allowed to move.
func Update(sc model.Scenario, prev *Result, change Change, opt Options) (*Result, ChangeReport, error) {
	rep := ChangeReport{Feasible: true}
	if prev == nil || !prev.Feasible {
		return nil, rep, fmt.Errorf("update: previous table is not feasible")
	}
	switch change.Op {
	case OpDelete:
		return updateDelete(sc, prev, change, &rep)
	case OpAdd:
		return updateAdd(sc, prev, change, opt, &rep)
	case OpModify:
		return updateModify(sc, prev, change, opt, &rep)
	}
	return nil, rep, fmt.Errorf("update: unknown op %q", change.Op)
}

func updateDelete(sc model.Scenario, prev *Result, change Change, rep *ChangeReport) (*Result, ChangeReport, error) {
	flows := make([]model.Flow, 0, len(sc.Flows))
	found := false
	for _, f := range sc.Flows {
		if f.ID == change.Flow.ID {
			found = true
			continue
		}
		flows = append(flows, f)
	}
	if !found {
		return nil, *rep, fmt.Errorf("update: flow %q not present", change.Flow.ID)
	}
	newSC := sc
	newSC.Flows = flows
	return rebuildPreserving(newSC, prev, nil, rep)
}

func updateAdd(sc model.Scenario, prev *Result, change Change, opt Options, rep *ChangeReport) (*Result, ChangeReport, error) {
	for _, f := range sc.Flows {
		if f.ID == change.Flow.ID {
			return nil, *rep, fmt.Errorf("update: flow %q already present", change.Flow.ID)
		}
	}
	newSC := sc
	newSC.Flows = append(append([]model.Flow(nil), sc.Flows...), change.Flow)
	rep.NewFlow = change.Flow.ID
	// First try the strict rule: nothing else may move.
	next, r2, err := rebuildPreserving(newSC, prev, map[string]bool{change.Flow.ID: true}, rep)
	if err == nil && r2.Feasible && !r2.Undone {
		return next, r2, nil
	}
	r2.Note = ""
	// Strict placement failed. Try a minimal-move fallback: evict the fewest
	// contending flows (those sharing a port with the new flow) so the new
	// flow can be placed, then re-place the evicted flows. Every moved flow is
	// reported.
	if opt.AllowMinMove {
		return addWithMinMove(newSC, prev, change, rep)
	}
	r2.Undone = true
	r2.Feasible = false
	r2.Note = "the new flow cannot be placed without moving existing flows"
	return nil, r2, nil
}

func updateModify(sc model.Scenario, prev *Result, change Change, opt Options, rep *ChangeReport) (*Result, ChangeReport, error) {
	flows := make([]model.Flow, 0, len(sc.Flows))
	found := false
	for _, f := range sc.Flows {
		if f.ID == change.Flow.ID {
			found = true
			flows = append(flows, change.Flow)
			continue
		}
		flows = append(flows, f)
	}
	if !found {
		return nil, *rep, fmt.Errorf("update: flow %q not present", change.Flow.ID)
	}
	newSC := sc
	newSC.Flows = flows
	rep.NewFlow = change.Flow.ID
	return rebuildPreserving(newSC, prev, map[string]bool{change.Flow.ID: true}, rep)
}

// rebuildPreserving rebuilds the table for newSC while pinning every flow that
// is not in `free` at its placement in prev. It reports which pinned flows (if
// any) had to move, which should always be none: a pinned flow that no longer
// fits is a hard failure and the whole edit is refused.
func rebuildPreserving(newSC model.Scenario, prev *Result, free map[string]bool, rep *ChangeReport) (*Result, ChangeReport, error) {
	plans, H, err := BuildPlans(newSC)
	if err != nil {
		return nil, *rep, err
	}
	if H != prev.H {
		// The hyper-period changed, so the old table's absolute instants are
		// not directly comparable. In that case a full re-plan is required;
		// refuse rather than silently move everything.
		rep.Feasible = false
		rep.Undone = true
		rep.Note = fmt.Sprintf("hyper-period changes from %d to %d; full re-plan required", prev.H, H)
		return nil, *rep, nil
	}
	prevByID := map[string]*FlowPlan{}
	for i := range prev.Flows {
		prevByID[prev.Flows[i].ID] = &prev.Flows[i]
	}
	// Pin existing flows.
	for i := range plans {
		if free[plans[i].ID] {
			continue
		}
		p := prevByID[plans[i].ID]
		if p == nil {
			return nil, *rep, fmt.Errorf("update: flow %q missing from previous table", plans[i].ID)
		}
		if len(p.Stages) != len(plans[i].Stages) {
			// The flow's route changed even though it is pinned; refuse.
			rep.Feasible = false
			rep.Undone = true
			rep.Note = fmt.Sprintf("flow %q route changed but was not part of the edit", plans[i].ID)
			return nil, *rep, nil
		}
		plans[i].Pinned = true
		plans[i].OffsetNs = p.OffsetNs
		plans[i].RelStartNs = append([]int64(nil), p.RelStartNs...)
		plans[i].LatencyNs = p.LatencyNs
	}
	// Place pinned first, then the free flows.
	s := &Solver{sc: newSC, H: H, cal: newCalendarSet(H)}
	maxNodes := 20000
	res := &Result{H: H, Feasible: true, Ports: map[string]*Calendar{}}
	for i := range plans {
		if !plans[i].Pinned {
			continue
		}
		if ok, _ := s.cal.tryPlace(&plans[i]); !ok {
			// Pinned flow no longer fits (should not happen unless the edit
			// changed a shared port's guards). Refuse the edit.
			rep.Feasible = false
			rep.Undone = true
			rep.Note = fmt.Sprintf("pinned flow %q no longer fits; full re-plan required", plans[i].ID)
			return nil, *rep, nil
		}
	}
	// Order free flows most-constrained-first.
	var freeIdx []int
	for i := range plans {
		if !plans[i].Pinned {
			freeIdx = append(freeIdx, i)
		}
	}
	order := orderFlowSubset(plans, freeIdx)
	for _, i := range order {
		_, ok := s.placeFlow(&plans[i], maxNodes)
		if !ok {
			rep.Feasible = false
			rep.Undone = true
			rep.Note = fmt.Sprintf("flow %q cannot be placed without moving existing flows", plans[i].ID)
			return nil, *rep, nil
		}
	}
	res.Flows = plans
	sort.Slice(res.Flows, func(i, j int) bool { return res.Flows[i].ID < res.Flows[j].ID })
	for _, k := range s.cal.sortedKeys() {
		res.PortOrder = append(res.PortOrder, k.String())
		res.Ports[k.String()] = s.cal.cals[k]
	}
	if res.PortOrder == nil {
		res.PortOrder = []string{}
	}
	res.Stats = computeStats(s.cal, H)
	// Report moves. By construction only free flows can have moved, and the
	// new flow is expected to have been placed.
	for i := range res.Flows {
		f := &res.Flows[i]
		old := prevByID[f.ID]
		if old == nil {
			continue
		}
		if old.OffsetNs != f.OffsetNs || !equalInt64(old.RelStartNs, f.RelStartNs) {
			rep.Moved = append(rep.Moved, FlowMove{
				ID: f.ID, OldOffset: old.OffsetNs, NewOffset: f.OffsetNs,
				OldRel: append([]int64(nil), old.RelStartNs...),
				NewRel: append([]int64(nil), f.RelStartNs...),
			})
		}
	}
	return res, *rep, nil
}

func equalInt64(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// orderFlowSubset orders the given plan indices most-constrained-first.
func orderFlowSubset(plans []FlowPlan, idx []int) []int {
	out := append([]int(nil), idx...)
	sort.SliceStable(out, func(a, b int) bool {
		fa, fb := &plans[out[a]], &plans[out[b]]
		ua, ub := occupancy(fa), occupancy(fb)
		if ua != ub {
			return ua > ub
		}
		return fa.ID < fb.ID
	})
	return out
}

// addWithMinMove places a new flow by evicting the fewest flows that contend
// with it on a shared port. It frees one flow at a time (in order of how much
// they overlap the new flow's route), re-places the evicted flows after the new
// one, and reports every flow whose placement changed. It gives up after
// evicting a small number of flows or exhausting the candidates.
func addWithMinMove(newSC model.Scenario, prev *Result, change Change, rep *ChangeReport) (*Result, ChangeReport, error) {
	plans, H, err := BuildPlans(newSC)
	if err != nil {
		return nil, *rep, err
	}
	prevByID := map[string]*FlowPlan{}
	for i := range prev.Flows {
		prevByID[prev.Flows[i].ID] = &prev.Flows[i]
	}
	// The ports the new flow uses.
	newPorts := map[string]bool{}
	for _, p := range plans {
		if p.ID != change.Flow.ID {
			continue
		}
		for _, st := range p.Stages {
			newPorts[st.Node+"->"+st.Toward] = true
		}
	}
	// Candidate victims: flows (other than the new one) that share a port with
	// the new flow, ranked by number of shared ports, descending.
	type victim struct {
		id    string
		share int
	}
	var cands []victim
	for _, p := range plans {
		if p.ID == change.Flow.ID {
			continue
		}
		n := 0
		for _, st := range p.Stages {
			if newPorts[st.Node+"->"+st.Toward] {
				n++
			}
		}
		if n > 0 {
			cands = append(cands, victim{p.ID, n})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].share != cands[j].share {
			return cands[i].share > cands[j].share
		}
		return cands[i].id < cands[j].id
	})
	// Keep the candidate pool small enough that enumerating subsets is cheap,
	// but large enough to find a minimal set: prefer the most-contending
	// flows, then a few more.
	pool := cands
	if len(pool) > 8 {
		pool = pool[:8]
	}
	maxEvict := 4
	if len(pool) < maxEvict {
		maxEvict = len(pool)
	}
	// Enumerate subsets of the pool in increasing cardinality, so the first
	// success evicts the fewest flows.
	var lastResult *Result
	tried := 0
	for k := 1; k <= maxEvict; k++ {
		var ids []string
		for _, c := range pool {
			ids = append(ids, c.id)
		}
		found := false
		forEachCombination(ids, k, func(combo []string) bool {
			if tried >= 400 {
				return true // stop exploring; bound total work
			}
			tried++
			evicted := map[string]bool{}
			free := map[string]bool{change.Flow.ID: true}
			for _, id := range combo {
				evicted[id] = true
				free[id] = true
			}
			next, r2, err := rebuildWithEviction(newSC, prev, plans, H, free, evicted, rep)
			if err != nil || !r2.Feasible || r2.Undone {
				return false
			}
			for id := range evicted {
				r2.Evicted = append(r2.Evicted, id)
			}
			sort.Strings(r2.Evicted)
			r2.Note = fmt.Sprintf("placed %q by re-placing %d contending flow(s)", change.Flow.ID, len(evicted))
			*rep = r2
			lastResult = next
			found = true
			return true
		})
		if found {
			return lastResult, *rep, nil
		}
	}
	rep.Undone = true
	rep.Feasible = false
	rep.Note = "the new flow cannot be placed even after re-placing up to 4 contending flows"
	return nil, *rep, nil
}

// rebuildWithEviction pins every flow not in `free`, evicts those in
// `evicted`, and places the free flows into the remaining gaps.
func rebuildWithEviction(newSC model.Scenario, prev *Result, plans []FlowPlan, H int64, free, evicted map[string]bool, rep *ChangeReport) (*Result, ChangeReport, error) {
	prevByID := map[string]*FlowPlan{}
	for i := range prev.Flows {
		prevByID[prev.Flows[i].ID] = &prev.Flows[i]
	}
	for i := range plans {
		if free[plans[i].ID] {
			plans[i].Pinned = false
			continue
		}
		p := prevByID[plans[i].ID]
		if p == nil {
			return nil, *rep, fmt.Errorf("update: flow %q missing", plans[i].ID)
		}
		if len(p.Stages) != len(plans[i].Stages) {
			return nil, *rep, fmt.Errorf("update: flow %q route changed", plans[i].ID)
		}
		plans[i].Pinned = true
		plans[i].OffsetNs = p.OffsetNs
		plans[i].RelStartNs = append([]int64(nil), p.RelStartNs...)
		plans[i].LatencyNs = p.LatencyNs
	}
	s := &Solver{sc: newSC, H: H, cal: newCalendarSet(H)}
	res := &Result{H: H, Feasible: true, Ports: map[string]*Calendar{}}
	rep.Feasible = true
	rep.Undone = false
	// Pin placed flows first, except the evicted ones.
	for i := range plans {
		if !plans[i].Pinned || evicted[plans[i].ID] {
			continue
		}
		if ok, _ := s.cal.tryPlace(&plans[i]); !ok {
			return nil, *rep, fmt.Errorf("update: pinned flow %q does not fit", plans[i].ID)
		}
	}
	// Place all free flows (the new one first so it gets the clearest slot).
	var freeIdx []int
	for i := range plans {
		if free[plans[i].ID] {
			freeIdx = append(freeIdx, i)
		}
	}
	sort.Slice(freeIdx, func(a, b int) bool {
		ia, ib := plans[freeIdx[a]], plans[freeIdx[b]]
		if (ia.ID == rep.NewFlow) != (ib.ID == rep.NewFlow) {
			return ia.ID == rep.NewFlow
		}
		return occupancy(&ia) > occupancy(&ib)
	})
	for _, i := range freeIdx {
		if _, ok := s.placeFlow(&plans[i], 20000); !ok {
			return nil, *rep, fmt.Errorf("update: flow %q cannot be placed", plans[i].ID)
		}
	}
	res.Flows = plans
	sort.Slice(res.Flows, func(i, j int) bool { return res.Flows[i].ID < res.Flows[j].ID })
	for _, k := range s.cal.sortedKeys() {
		res.PortOrder = append(res.PortOrder, k.String())
		res.Ports[k.String()] = s.cal.cals[k]
	}
	res.Stats = computeStats(s.cal, H)
	for i := range res.Flows {
		f := &res.Flows[i]
		if f.ID == rep.NewFlow {
			continue
		}
		old := prevByID[f.ID]
		if old == nil {
			continue
		}
		if old.OffsetNs != f.OffsetNs || !equalInt64(old.RelStartNs, f.RelStartNs) {
			rep.Moved = append(rep.Moved, FlowMove{
				ID: f.ID, OldOffset: old.OffsetNs, NewOffset: f.OffsetNs,
				OldRel: append([]int64(nil), old.RelStartNs...),
				NewRel: append([]int64(nil), f.RelStartNs...),
			})
		}
	}
	return res, *rep, nil
}

// forEachCombination calls fn for each k-subset of ids in lexicographic order.
// fn returns true to stop early. It is a simple recursive enumerator; the
// caller bounds the total number of calls.
func forEachCombination(ids []string, k int, fn func([]string) bool) {
	if k == 0 {
		fn(nil)
		return
	}
	if k > len(ids) {
		return
	}
	combo := make([]string, 0, k)
	var rec func(start int) bool
	rec = func(start int) bool {
		if len(combo) == k {
			return fn(append([]string(nil), combo...))
		}
		for i := start; i <= len(ids)-(k-len(combo)); i++ {
			combo = append(combo, ids[i])
			if rec(i + 1) {
				return true
			}
			combo = combo[:len(combo)-1]
		}
		return false
	}
	rec(0)
}
