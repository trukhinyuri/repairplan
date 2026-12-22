package plan

import (
	"strings"
	"testing"
	"time"

	"github.com/trukhinyuri/repairplan/internal/gate"
)

func TestReadNodeHealthCheck(t *testing.T) {
	p, err := ReadPolicy(strings.NewReader(`
apiVersion: remediation.medik8s.io/v1alpha1
kind: NodeHealthCheck
metadata: {name: workers, uid: x}
spec:
  selector: {matchLabels: {pool: gpu}}
  maxUnhealthy: 1%
  stormCooldownDuration: 10m
  unhealthyConditions:
    - {type: Ready, status: Unknown, duration: 300s}
    - {type: GpuXid79, status: "True", duration: 1m}
  remediationTemplate: {kind: SelfNodeRemediationTemplate, name: x}
status: {phase: Enabled}
`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "workers" || !p.Covers("Ready=Unknown") || !p.Covers("GpuXid79") || p.Rules[0].For != Duration(5*time.Minute) {
		t.Errorf("got %+v", p)
	}
	if !p.Selects(map[string]string{"pool": "gpu"}) || p.Selects(nil) {
		t.Error("the selector is lost")
	}
	l := p.Limits[0]
	if l.Count != "unhealthy" || l.HealthyFor != Duration(10*time.Minute) {
		t.Errorf("limit %+v", l)
	}
	if got := l.Max.Of(150); got != 2 { // the native format would say 1
		t.Errorf("1%% of 150 is %d, NodeHealthCheck rounds up to 2", got)
	}
	fleet := Fleet{Nodes: make([]gate.Node, 1000)}
	if notes, _, _ := p.Check(fleet); len(notes) != 2 {
		t.Errorf("notes %q, want one about the repair time and one about the cooldown", notes)
	}
	p.SetRepair(Duration(time.Minute))
	if notes, _, _ := p.Check(fleet); len(notes) != 1 || p.Rules[1].Repair != Duration(time.Minute) {
		t.Errorf("notes %q after SetRepair, want one about the cooldown", notes)
	}
}

func TestNodeHealthCheckLimits(t *testing.T) {
	read := func(spec string) (*Policy, error) {
		return ReadPolicy(strings.NewReader("kind: NodeHealthCheck\nmetadata: {name: x}\nspec: {" + spec + "}"))
	}
	p, err := read("minHealthy: 51%")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rules) != 2 {
		t.Errorf("rules %+v, want the two defaults of the API", p.Rules)
	}
	// Of 10 nodes, 51% is 5.1, so 6 must stay healthy.
	for size, want := range map[int]int{10: 4, 1000: 490, 1: 0} {
		if got := p.Limits[0].Max.Of(size); got != want {
			t.Errorf("minHealthy 51%% of %d allows %d, want %d", size, got, want)
		}
	}
	for _, value := range []string{"minHealthy: 51%", "maxUnhealthy: 51%"} {
		p, err := read(value)
		if err != nil {
			t.Fatal(err)
		}
		before := *p.Limits[0].Max
		if err := p.Set("limits.fleet.max", before.String()); err != nil || *p.Limits[0].Max != before {
			t.Errorf("%s: %+v became %+v, %v", value, before, *p.Limits[0].Max, err)
		}
	}
	for _, bad := range []string{"", "minHealthy: 3", "minHealthy: 51%, maxUnhealthy: 1", "maxUnhealthy: 1, maxUnhealty: 2", `maxUnhealthy: 1, unhealthyConditions: [{type: Ready, status: "True", duration: 1m}]`} {
		if _, err := read(bad); err == nil {
			t.Errorf("%q must be an error", bad)
		}
	}
}

func TestSelector(t *testing.T) {
	worker, control := map[string]string{"zone": "a"}, map[string]string{controlPlane: ""}
	for _, c := range []struct {
		selector        string
		worker, control bool
	}{
		{"", true, false}, // nobody wants a tool to touch the control plane by accident
		{"selector: {}", true, true},
		{"selector: {matchLabels: {zone: a}}", true, false},
		{"selector: {matchLabels: {zone: b}}", false, false},
		{"selector: {matchExpressions: [{key: zone, operator: In, values: [a, b]}]}", true, false},
		{"selector: {matchExpressions: [{key: zone, operator: NotIn, values: [a]}]}", false, true},
		{"selector: {matchExpressions: [{key: zone, operator: In, values: [b]}]}", false, false},
		{"selector: {matchExpressions: [{key: zone, operator: NotIn, values: [b]}]}", true, true},
		{"selector: {matchExpressions: [{key: zone, operator: Exists}]}", true, false},
		{"selector: {matchExpressions: [{key: zone, operator: DoesNotExist}]}", false, true},
	} {
		p, err := ReadPolicy(strings.NewReader("name: x\nrules: [{name: r, check: A, repair: 1h}]\n" + c.selector))
		if err != nil {
			t.Fatal(err)
		}
		if p.Selects(worker) != c.worker || p.Selects(control) != c.control {
			t.Errorf("%q selects worker %v and control plane %v", c.selector, p.Selects(worker), p.Selects(control))
		}
	}
	for _, bad := range []string{"{key: a, operator: Is}", "{key: a, operator: In}", "{key: a, operator: Exists, values: [b]}", "{operator: Exists}"} {
		if _, err := ReadPolicy(strings.NewReader("name: x\nrules: [{name: r, check: A, repair: 1h}]\nselector: {matchExpressions: [" + bad + "]}")); err == nil {
			t.Errorf("%s must be an error", bad)
		}
	}
}

func TestDataOfOtherNodesIsLeftOut(t *testing.T) {
	h, err := ReadHistory(strings.NewReader(`{"time":"2026-01-01T00:00:00Z","node":"cp","check":"A","status":"unhealthy"}
{"time":"2026-01-01T00:00:00Z","node":"w","check":"A","status":"unhealthy"}
{"time":"2026-01-01T01:00:00Z"}`))
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewData(Fleet{Nodes: []gate.Node{{Name: "cp", Labels: map[string]string{controlPlane: ""}}, {Name: "w"}}}, h)
	if err != nil {
		t.Fatal(err)
	}
	in, err := d.With(&Policy{Rules: []Rule{{Check: "A"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Fleet.Nodes) != 1 || len(in.History.Events) != 1 || in.History.Events[0].Node != "w" || len(d.Fleet.Nodes) != 2 {
		t.Errorf("got %+v", in.Data)
	}
	if _, err := d.With(&Policy{Selector: &Selector{MatchLabels: map[string]string{"a": "b"}}}); err == nil {
		t.Error("a policy for no node must be an error")
	}
	if _, err := d.With(&Policy{Rules: []Rule{{Check: "B"}}}); err == nil || !strings.Contains(err.Error(), "no rule matches") {
		t.Errorf("got %v, want an error: a replay of nothing would pass", err)
	}
}

func TestOutage(t *testing.T) {
	fleet := Fleet{Nodes: []gate.Node{
		{Name: "a1", Labels: map[string]string{"rack": "a"}}, {Name: "b1", Labels: map[string]string{"rack": "b"}},
		{Name: "b2", Labels: map[string]string{"rack": "b"}}, {Name: "x"},
		{Name: "c1", Labels: map[string]string{"rack": "a", controlPlane: ""}}, {Name: "c2", Labels: map[string]string{"rack": "a", controlPlane: ""}},
	}}
	p := &Policy{Name: "p", Rules: []Rule{{Check: "Ready=Unknown"}}}
	h, err := Outage{Label: "rack", For: time.Hour}.History(p, fleet)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Events) != 4 {
		t.Fatalf("got %+v", h.Events)
	}
	for _, e := range h.Events { // rack a is as big, but two of its nodes are not for this policy
		if !strings.HasPrefix(e.Node, "b") {
			t.Errorf("%s is not in the biggest rack", e.Node)
		}
		after := e.Time.Sub(h.From)
		if e.Status == "unhealthy" && after >= 20*time.Second || e.Status == "healthy" && (after < time.Hour || after >= time.Hour+2*time.Minute) {
			t.Errorf("%s is %s after %s", e.Node, e.Status, after)
		}
	}
	for range 20 { // the order of a map must not matter
		p := &Policy{Name: "p", Rules: p.Rules}
		if _, err := (Outage{Label: "rack", For: time.Hour}).History(p, fleet); err != nil || !strings.Contains(p.Notes[0], "2 nodes with rack=b") {
			t.Fatalf("%v %v", p.Notes, err)
		}
	}
	if _, err := (Outage{Label: "rack", For: 19 * time.Second}).History(p, fleet); err == nil {
		t.Error("nodes cannot come back before they are gone")
	}
	nobody := &Policy{Rules: p.Rules, Selector: &Selector{MatchLabels: map[string]string{"a": "b"}}}
	if _, err := (Outage{Label: "rack", For: time.Hour}).History(nobody, fleet); err == nil || !strings.Contains(err.Error(), "no node of the fleet") {
		t.Errorf("got %v, want an error about the selector", err)
	}
	if _, err := (Outage{Label: "zone", For: time.Hour}).History(p, fleet); err == nil {
		t.Error("a label that no node has must be an error")
	}
	if _, err := (Outage{Label: "rack", For: time.Hour}).History(&Policy{Rules: []Rule{{Check: "A"}}}, fleet); err == nil {
		t.Error("a policy without a rule for lost nodes must be an error")
	}
}
