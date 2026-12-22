// Package lab checks that the plan tells the truth. It plays a history against
// the real controller, so its removals can be compared with the replay.
package lab

import (
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

// World is everything that the replay only imagines.
type World interface {
	// Set changes some nodes. All changes happen before it returns.
	Set(changes map[string]*Change)
	// Reconcile lets the controller make one pass. It returns when the
	// controller wants to look again.
	Reconcile(now time.Time) time.Time
	// Removed returns the nodes that the controller took out at this moment,
	// with the reason.
	Removed(now time.Time) map[string]string
	// BreakerTripped reports whether a person must act. ResetBreaker is what
	// this person does.
	BreakerTripped() bool
	ResetBreaker()
}

// Change is what happens to one node at one moment.
type Change struct {
	Conditions    []corev1.NodeCondition
	Unschedulable *bool // nil leaves it as it is
}

// Play moves through the history. It is the health monitor, the repair shop and
// the person who resets the breaker. It returns the removals as "time node" and
// the times when the breaker tripped.
func Play(in *plan.Input, w World) (removals []string, trips []time.Time) {
	p := &player{
		in: in, w: w, events: in.History.Events,
		sick: map[string]map[string]bool{}, healed: map[string]map[string]bool{},
		cordoned: map[string]bool{}, returns: map[string]time.Time{},
	}
	for {
		now := p.next()
		if now.IsZero() || now.After(in.History.To) {
			slices.Sort(removals)
			return removals, trips
		}
		w.Set(p.changes(now))
		if p.reset.Equal(now) {
			w.ResetBreaker()
			p.reset, p.tripped = time.Time{}, false
		}
		p.wake = w.Reconcile(now)
		for node, reason := range w.Removed(now) {
			removals = append(removals, now.UTC().Format(time.RFC3339)+" "+node)
			p.returns[node] = now.Add(p.repairTime(reason))
			p.startRepair(node)
		}
		if !p.tripped && w.BreakerTripped() {
			p.tripped = true
			trips = append(trips, now)
			if after := in.Policy.Breaker.ResetAfter; after > 0 {
				p.reset = now.Add(time.Duration(after))
			}
		}
	}
}

type player struct {
	in       *plan.Input
	w        World
	events   []plan.Event
	sick     map[string]map[string]bool // node -> bad check -> is it a false alarm?
	healed   map[string]map[string]bool // node -> checks that the repair fixes
	cordoned map[string]bool            // by a person
	returns  map[string]time.Time       // nodes in repair
	wake     time.Time
	reset    time.Time
	tripped  bool
}

// next is the earliest moment when something happens.
func (p *player) next() time.Time {
	first := p.wake
	consider := func(t time.Time) {
		if !t.IsZero() && (first.IsZero() || t.Before(first)) {
			first = t
		}
	}
	if len(p.events) > 0 {
		consider(p.events[0].Time)
	}
	for _, t := range p.returns {
		consider(t)
	}
	consider(p.reset)
	return first
}

// startRepair notes what the repair will fix. It cannot fix what is not the
// fault of the node.
func (p *player) startRepair(node string) {
	p.healed[node] = map[string]bool{}
	for check, falseAlarm := range p.sick[node] {
		if !falseAlarm {
			p.healed[node][check] = true
			delete(p.sick[node], check)
		}
	}
}

func (p *player) changes(now time.Time) map[string]*Change {
	out := map[string]*Change{}
	of := func(node string) *Change {
		if out[node] == nil {
			out[node] = &Change{}
		}
		return out[node]
	}
	for len(p.events) > 0 && p.events[0].Time.Equal(now) {
		e := p.events[0]
		p.events = p.events[1:]
		bad := e.Status == "unhealthy"
		_, inRepair := p.returns[e.Node]
		_, known := p.sick[e.Node][e.Check]
		falseAlarm := e.NodeBroken != nil && !*e.NodeBroken
		switch {
		case e.Check == plan.Cordoned:
			p.cordoned[e.Node] = bad
			if !inRepair {
				of(e.Node).Unschedulable = &bad
			}
		case bad == known || inRepair && bad && !falseAlarm:
			// The replay ignores this too.
		default:
			if bad {
				if p.sick[e.Node] == nil {
					p.sick[e.Node] = map[string]bool{}
				}
				p.sick[e.Node][e.Check] = falseAlarm
			} else {
				delete(p.sick[e.Node], e.Check)
			}
			c := of(e.Node)
			c.Conditions = append(c.Conditions, conditionOf(e.Check, bad, now))
		}
	}
	for node, at := range p.returns {
		if !at.Equal(now) {
			continue
		}
		delete(p.returns, node)
		c := of(node)
		for check := range p.healed[node] {
			if _, again := p.sick[node][check]; !again {
				c.Conditions = append(c.Conditions, conditionOf(check, false, now))
			}
		}
		delete(p.healed, node)
		if held := p.cordoned[node]; !held {
			c.Unschedulable = &held
		}
	}
	return out
}

func (p *player) repairTime(reason string) time.Duration {
	name, _, _ := strings.Cut(reason, ": ")
	for _, r := range p.in.Policy.Rules {
		if r.Name == name {
			return time.Duration(r.Repair)
		}
	}
	panic("no rule for the reason " + reason)
}

// conditionOf turns "GpuXid79" or "Ready=Unknown" into a node condition.
func conditionOf(check string, bad bool, now time.Time) corev1.NodeCondition {
	kind, status, ok := strings.Cut(check, "=")
	good := string(corev1.ConditionTrue)
	if !ok {
		status, good = string(corev1.ConditionTrue), string(corev1.ConditionFalse)
	}
	if !bad {
		status = good
	}
	return corev1.NodeCondition{
		Type: corev1.NodeConditionType(kind), Status: corev1.ConditionStatus(status), LastTransitionTime: metav1.NewTime(now),
	}
}
