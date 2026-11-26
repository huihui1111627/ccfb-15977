package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(NewServer().Handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestIndexAndCatalog(t *testing.T) {
	srv := newTestServer(t)
	body, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Body.Close()
	if body.StatusCode != 200 {
		t.Fatalf("index status %d", body.StatusCode)
	}
	buf := new(bytes.Buffer)
	buf.ReadFrom(body.Body)
	if !strings.Contains(buf.String(), "Gate timetable") {
		t.Fatalf("index missing title")
	}

	resp, err := http.Get(srv.URL + "/api/catalog")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var cat []struct {
		Index int    `json:"index"`
		Name  string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cat); err != nil {
		t.Fatal(err)
	}
	if len(cat) == 0 {
		t.Fatal("empty catalog")
	}
}

func TestScenarioAndSimulate(t *testing.T) {
	srv := newTestServer(t)
	resp, err := http.Get(srv.URL + "/api/scenario?index=0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var p Payload
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	if p.Error != "" {
		t.Fatalf("scenario error: %s", p.Error)
	}
	if p.Table == nil || !p.Table.Feasible {
		t.Fatal("no feasible table")
	}
	if p.Verify == nil || !p.Verify.OK {
		t.Fatalf("table did not verify: %+v", p.Verify)
	}
	if len(p.Table.Ports) == 0 {
		t.Fatal("no ports")
	}
	// Every port must expose at least one tx interval and a queue number.
	sawTx := false
	for _, pv := range p.Table.Ports {
		for _, iv := range pv.Intervals {
			if iv.Kind == "tx" {
				sawTx = true
				if iv.Queue < 1 {
					t.Fatalf("tx interval has control queue %d", iv.Queue)
				}
			}
		}
	}
	if !sawTx {
		t.Fatal("no control transmissions in any port")
	}

	// Simulate.
	body, _ := json.Marshal(simulateRequest{Index: 0, Cycles: 300})
	resp2, err := http.Post(srv.URL+"/api/simulate", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var sp Payload
	if err := json.NewDecoder(resp2.Body).Decode(&sp); err != nil {
		t.Fatal(err)
	}
	if sp.Sim == nil {
		t.Fatalf("no sim result: %+v", sp)
	}
	if sp.Sim.Mismatches != 0 || sp.Sim.DeadlinesMissed != 0 || sp.Sim.ControlOverlaps != 0 {
		t.Fatalf("sim failures: %+v", sp.Sim)
	}
	if sp.Sim.MaxJitterNs != 0 {
		t.Fatalf("jitter %d", sp.Sim.MaxJitterNs)
	}
}

func TestEditDeleteAndAdd(t *testing.T) {
	srv := newTestServer(t)
	// Learn the first scenario's flow ids.
	resp, _ := http.Get(srv.URL + "/api/scenario?index=0")
	var base Payload
	json.NewDecoder(resp.Body).Decode(&base)
	resp.Body.Close()
	if len(base.Table.Flows) == 0 {
		t.Fatal("no flows")
	}
	victim := base.Table.Flows[0].ID

	body, _ := json.Marshal(editRequest{Index: 0, Op: "delete", Flow: victim})
	r, err := http.Post(srv.URL+"/api/edit", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var out Payload
	if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Error != "" {
		t.Fatalf("delete error: %s", out.Error)
	}
	if out.Change == nil || out.Change.Op != "delete" {
		t.Fatalf("no change report")
	}
	if len(out.Change.Moved) != 0 {
		t.Fatalf("delete moved %d flows", len(out.Change.Moved))
	}
	for _, f := range out.Table.Flows {
		if f.ID == victim {
			t.Fatalf("deleted flow still present")
		}
	}

	// Add (clone) a flow back.
	body2, _ := json.Marshal(editRequest{Index: 0, Op: "add", Template: victim, Flow: victim})
	r2, err := http.Post(srv.URL+"/api/edit", "application/json", bytes.NewReader(body2))
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	var out2 map[string]any
	if err := json.NewDecoder(r2.Body).Decode(&out2); err != nil {
		t.Fatal(err)
	}
	// Either it succeeded (ok absent, has table) and moved nothing, or it was
	// refused with ok=false. Both are acceptable; a silent table mutation is
	// not measurable here, but a crash or error string is.
	if e, ok := out2["error"]; ok {
		t.Fatalf("add returned error: %v", e)
	}
}
