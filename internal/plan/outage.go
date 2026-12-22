package plan

import (
	"cmp"
	"fmt"
	"slices"
	"time"
)

// Outage is a question that needs no history: what if all nodes with one value
// of a label lose the network at the same time, and none of them is broken?
type Outage struct {
	Label string
	For   time.Duration
}

// lostNode is what Kubernetes reports for a node that it cannot reach.
const lostNode = "Ready=Unknown"

// dropout is how long it takes until the last node of an outage is gone.
const dropout = 20 * time.Second

// History takes the biggest group of nodes down for a while. The nodes drop out
// within 20 seconds and come back within two minutes, as after a real outage.
// The notes of the policy then say which nodes these were.
func (o Outage) History(p *Policy, f Fleet) (History, error) {
	if !p.Covers(lostNode) {
		return History{}, fmt.Errorf("policy %s has no rule for %s, so it would ignore a network outage. Add one, such as {name: unreachable, check: Ready=Unknown, for: 5m, repair: 1h}", p.Name, lostNode)
	}
	if o.For < dropout {
		return History{}, fmt.Errorf("the outage must last at least %s, because that is how long the nodes take to drop out", Duration(dropout))
	}
	groups, selected := map[string][]string{}, false
	for _, n := range f.Nodes {
		if !p.Selects(n.Labels) {
			continue
		}
		selected = true
		if v, ok := n.Labels[o.Label]; ok {
			groups[v] = append(groups[v], n.Name)
		}
	}
	if !selected {
		return History{}, fmt.Errorf("policy %s selects no node of the fleet", p.Name)
	}
	var name string
	for v, nodes := range groups {
		if d := cmp.Compare(len(nodes), len(groups[name])); d > 0 || d == 0 && v < name {
			name = v
		}
	}
	nodes := groups[name]
	if len(nodes) == 0 {
		return History{}, fmt.Errorf("no node has the label %q", o.Label)
	}
	start := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	h := History{From: start, To: start.Add(o.For + 24*time.Hour)}
	for i, n := range nodes {
		down := start.Add(time.Duration(i) * time.Second % dropout)
		up := start.Add(o.For + 2*time.Minute*time.Duration(i)/time.Duration(len(nodes))).Truncate(time.Second)
		h.Events = append(h.Events,
			Event{Time: down, Node: n, Check: lostNode, Status: "unhealthy", NodeBroken: new(false)},
			Event{Time: up, Node: n, Check: lostNode, Status: "healthy"})
	}
	p.Notes = append(p.Notes, fmt.Sprintf("Simulated outage: %d nodes with %s=%s lose the network for %s. None of them is broken, so this does not show whether broken nodes get repaired.",
		len(nodes), o.Label, name, Duration(o.For)))
	slices.SortStableFunc(h.Events, func(a, b Event) int { return a.Time.Compare(b.Time) })
	return h, nil
}
