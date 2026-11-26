package sched

import (
	"sort"
)

// portKey identifies a physical egress port.
type portKey struct{ Node, Toward string }

func (p portKey) String() string { return p.Node + "->" + p.Toward }

// calendarSet is the full set of per-port reservation calendars.
type calendarSet struct {
	H     int64
	cals  map[portKey]*Calendar
	order []portKey
}

func newCalendarSet(H int64) *calendarSet {
	return &calendarSet{H: H, cals: map[portKey]*Calendar{}}
}

func (cs *calendarSet) get(k portKey) *Calendar {
	c, ok := cs.cals[k]
	if !ok {
		c = newCalendar(k.String(), cs.H)
		cs.cals[k] = c
		cs.order = append(cs.order, k)
	}
	return c
}

// sortedKeys returns the port keys in deterministic order.
func (cs *calendarSet) sortedKeys() []portKey {
	out := append([]portKey(nil), cs.order...)
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// tryPlace reserves every stage of f for every cycle, atomically. On failure it
// rolls back and reports the port.
func (cs *calendarSet) tryPlace(f *FlowPlan) (ok bool, confPort string) {
	nCycles := CyclesPerHyper(f, cs.H)
	scratch := map[*Calendar][]Interval{}
	for k := 0; k < nCycles; k++ {
		for i := range f.Stages {
			st := &f.Stages[i]
			cal := cs.get(portKey{st.Node, st.Toward})
			if _, seen := scratch[cal]; !seen {
				scratch[cal] = append([]Interval(nil), cal.items...)
			}
			start := f.StageStartAbs(i, k)
			if !cal.AddReservation(f.ID, i, *st, start) {
				for c, items := range scratch {
					c.items = items
				}
				return false, cal.Port
			}
		}
	}
	return true, ""
}
