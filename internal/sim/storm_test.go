package sim

import (
	"fmt"
	"testing"
	"time"

	"github.com/trukhinyuri/repairplan/internal/gate"
	"github.com/trukhinyuri/repairplan/internal/plan"
)

// Six thousand nodes fail together and come back one by one, while the limit
// lets only a few go. Each return could free a place for each waiting node.
func BenchmarkStorm(b *testing.B) {
	const n = 6000
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var fleet plan.Fleet
	h := plan.History{From: start, To: start.Add(24 * time.Hour)}
	for i := range n {
		name := fmt.Sprint("n", i)
		fleet.Nodes = append(fleet.Nodes, gate.Node{Name: name})
		h.Events = append(h.Events, plan.Event{Time: start, Node: name, Check: "A", Status: "unhealthy"})
	}
	for i := range n {
		h.Events = append(h.Events, plan.Event{Time: start.Add(time.Hour + time.Duration(i)*time.Second), Node: fmt.Sprint("n", i), Check: "A", Status: "healthy"})
	}
	data, err := plan.NewData(fleet, h)
	if err != nil {
		b.Fatal(err)
	}
	max := &plan.Amount{N: 5}
	in := &plan.Input{Data: data, Policy: &plan.Policy{
		Rules:  []plan.Rule{{Name: "a", Check: "A", For: plan.Duration(time.Minute), Repair: plan.Duration(time.Hour)}},
		Limits: []plan.Limit{{Max: max}},
	}}
	for b.Loop() {
		if _, err := Run(in); err != nil {
			b.Fatal(err)
		}
	}
}
