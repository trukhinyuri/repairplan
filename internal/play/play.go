// Package play is what the web page calls. It replays policies in memory.
package play

import (
	"bytes"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/report"
	"github.com/trukhinyuri/repairplan/internal/sim"
)

// Session is a fleet and a history that a person plays with.
type Session struct {
	fleet plan.Fleet
	data  *plan.Data // nil if there is no history
}

// Open reads a fleet and a history. The history can be nil.
func Open(fleet, history io.Reader) (*Session, error) {
	f, err := plan.ReadFleet(fleet)
	if err != nil {
		return nil, err
	}
	s := &Session{fleet: f}
	if history == nil {
		return s, nil
	}
	h, err := plan.ReadHistory(history)
	if err != nil {
		return nil, err
	}
	s.data, err = plan.NewData(f, h)
	return s, err
}

// Labels lists the labels that split the fleet into groups worth an outage:
// more than one group, and more than one node in the biggest.
func (s *Session) Labels() []string {
	groups := map[string]map[string]int{}
	for _, n := range s.fleet.Nodes {
		for label, value := range n.Labels {
			if groups[label] == nil {
				groups[label] = map[string]int{}
			}
			groups[label][value]++
		}
	}
	out := []string{}
	for label, sizes := range groups {
		if len(sizes) > 1 && slices.Max(slices.Collect(maps.Values(sizes))) > 1 {
			out = append(out, label)
		}
	}
	slices.Sort(out)
	return out
}

// Request asks for one replay.
type Request struct {
	Policy string            `json:"policy"` // YAML
	Set    map[string]string `json:"set"`    // changes by the name of a setting
	// Outage replaces the history if there is none.
	Outage struct {
		Label   string `json:"label"`
		Minutes int    `json:"minutes"`
	} `json:"outage"`
}

// Answer is a replay in the form that the page draws.
type Answer struct {
	Policy   string      `json:"policy"` // YAML with the changes
	Settings []Setting   `json:"settings"`
	Result   *sim.Result `json:"result"` // with the first repairs only
	Repairs  int         `json:"repairs"`
	Timeline Timeline    `json:"timeline"`
	Expects  bool        `json:"expects"`
	Failures []string    `json:"failures"`
	Warnings []string    `json:"warnings"`
}

// Setting is a value that the page shows as a slider.
type Setting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Timeline has the highest number of nodes in each of many equal steps.
type Timeline struct {
	Out  []int `json:"out"`
	Sick []int `json:"sick"`
}

const (
	steps      = 480
	firstShown = 100
)

// Run replays the history against the policy.
func (s *Session) Run(q Request) (*Answer, error) {
	policy, err := plan.ReadPolicy(strings.NewReader(q.Policy))
	if err != nil {
		return nil, err
	}
	a := &Answer{Policy: q.Policy, Expects: policy.Expect != plan.Expect{}}
	for _, name := range slices.Sorted(maps.Keys(q.Set)) {
		if err := policy.Set(name, q.Set[name]); err != nil {
			return nil, err
		}
	}
	if len(q.Set) > 0 {
		text, err := yaml.Marshal(policy)
		if err != nil {
			return nil, err
		}
		a.Policy = string(text)
		// The answer must fit this text. It can differ from the policy, because
		// a NodeHealthCheck rounds its limit up and our own policies round down.
		if policy, err = plan.ReadPolicy(bytes.NewReader(text)); err != nil {
			return nil, err
		}
	}
	for _, x := range policy.Settings() {
		a.Settings = append(a.Settings, Setting{x.Name, x.String()})
	}
	data := s.data
	if data == nil {
		h, err := plan.Outage{Label: q.Outage.Label, For: time.Duration(q.Outage.Minutes) * time.Minute}.History(policy, s.fleet)
		if err != nil {
			return nil, err
		}
		if data, err = plan.NewData(s.fleet, h); err != nil {
			return nil, err
		}
	}
	in, err := data.With(policy)
	if err != nil {
		return nil, err
	}
	if a.Result, err = sim.Run(in); err != nil {
		return nil, err
	}
	a.Failures = report.Failures(in, a.Result)
	a.Warnings = report.Warnings(in, a.Result)
	a.Timeline = timeline(a.Result)
	a.Repairs = len(a.Result.Removals)
	a.Result.Removals = a.Result.Removals[:min(firstShown, a.Repairs)]
	return a, nil
}

// timeline keeps the peaks. An average would hide a short disaster.
func timeline(r *sim.Result) Timeline {
	t := Timeline{Out: make([]int, steps), Sick: make([]int, steps)}
	length := max(r.To.Sub(r.From), 1)
	at := func(m time.Time) int { return min(steps-1, int(steps*float64(m.Sub(r.From))/float64(length))) }
	var before sim.Moment
	next := 0
	for i := range steps {
		out, sick := before.Out, before.Sick // still true when the step begins
		for ; next < len(r.Timeline) && at(r.Timeline[next].Time) == i; next++ {
			before = r.Timeline[next]
			out, sick = max(out, before.Out), max(sick, before.Sick)
		}
		t.Out[i], t.Sick[i] = out, sick
	}
	return t
}
