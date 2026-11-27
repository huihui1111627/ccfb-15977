// Package web serves the schedule-timeline viewer.
package web

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"

	"tsntool/internal/model"
	"tsntool/internal/sim"
)

//go:embed index.html
var indexHTML []byte

type PortView struct {
	Node           int            `json:"node"`
	Link           int            `json:"link"`
	Windows        []model.Window `json:"windows"`
	BgBlocks       [][2]int64     `json:"bgBlocks"`
	CtrlUtil       float64        `json:"ctrlUtil"`
	MarginUtil     float64        `json:"marginUtil"`
	BgUtil         float64        `json:"bgUtil"`
	BgBlockCount   int            `json:"bgBlockCount"`
	LargestBgBlock int64          `json:"largestBgBlock"`
}

type Data struct {
	Scenario *model.Scenario `json:"scenario"`
	Schedule *model.Schedule `json:"schedule"`
	Report   *sim.Report     `json:"report"`
	Ports    []PortView      `json:"ports"`
}

func buildData(sc *model.Scenario, sch *model.Schedule, rep *sim.Report) *Data {
	d := &Data{Scenario: sc, Schedule: sch, Report: rep}
	stat := map[[2]int]sim.PortStat{}
	for _, p := range rep.Ports {
		stat[[2]int{p.Node, p.Link}] = p
	}
	seen := map[[2]int]bool{}
	for _, ps := range sch.Ports {
		k := [2]int{ps.Node, ps.Link}
		seen[k] = true
		st := stat[k]
		blocks := sch.BgBlocks(ps.Node, ps.Link)
		var largest int64
		for _, b := range blocks {
			if b[1]-b[0] > largest {
				largest = b[1] - b[0]
			}
		}
		d.Ports = append(d.Ports, PortView{
			Node: ps.Node, Link: ps.Link, Windows: ps.Windows,
			BgBlocks: blocks, CtrlUtil: st.CtrlUtil, MarginUtil: st.MarginUtil,
			BgUtil: st.BgUtil, BgBlockCount: len(blocks), LargestBgBlock: largest,
		})
	}
	// ports that carry only background traffic
	for _, p := range rep.Ports {
		k := [2]int{p.Node, p.Link}
		if seen[k] {
			continue
		}
		d.Ports = append(d.Ports, PortView{
			Node: p.Node, Link: p.Link,
			BgBlocks: [][2]int64{{0, sch.Hyperperiod}},
			BgUtil:   p.BgUtil, BgBlockCount: 1, LargestBgBlock: sch.Hyperperiod,
		})
	}
	return d
}

// Serve starts the web UI on addr.
func Serve(addr string, sc *model.Scenario, sch *model.Schedule, rep *sim.Report) error {
	data := buildData(sc, sch, rep)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	mux.HandleFunc("/api/data", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(data)
	})
	fmt.Printf("timeline viewer: http://%s/\n", addr)
	return http.ListenAndServe(addr, mux)
}
