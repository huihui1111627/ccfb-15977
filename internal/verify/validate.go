package verify

// ValidatePlacement checks a concrete placement using the brute-force
// reservation model. It returns a list of problems (empty means valid).
func ValidatePlacement(inst Instance, off map[string]int64, rel map[string][]int64) []string {
	var probs []string
	ports := map[string]*resSet{}
	for _, f := range inst.Flows {
		for _, st := range f.Stages {
			ports[st.Node+"->"+st.Toward] = newResSet(inst.H)
		}
	}
	for _, f := range inst.Flows {
		o := off[f.ID]
		r := rel[f.ID]
		nCycles := int(inst.H / f.PeriodNs)
		if r[len(r)-1]-f.Stages[len(f.Stages)-1].BaseNs > f.SlackNs {
			probs = append(probs, f.ID+": deadline")
		}
		for si, st := range f.Stages {
			if r[si] < st.BaseNs {
				probs = append(probs, f.ID+": before base")
			}
			if si > 0 && r[si]-r[si-1] < st.BaseNs-f.Stages[si-1].BaseNs {
				probs = append(probs, f.ID+": precedence")
			}
			rs := ports[st.Node+"->"+st.Toward]
			if !rs.canPlace(o+r[si], st, f.PeriodNs, nCycles, inst.H) {
				probs = append(probs, f.ID+": port busy "+st.Node+"->"+st.Toward)
				continue
			}
			rs.place(o+r[si], st, f.PeriodNs, nCycles, inst.H)
		}
	}
	return probs
}
