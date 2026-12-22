package report

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/sim"
)

func policy(t *testing.T, rest string) *plan.Policy {
	t.Helper()
	p, err := plan.ReadPolicy(strings.NewReader("name: p\nrules: [{name: r, check: c, repair: 1h}]\n" + rest))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFailures(t *testing.T) {
	fleet, err := plan.ReadFleet(strings.NewReader("groups: [{name: g, count: 100, every: {rack: 10}}]"))
	if err != nil {
		t.Fatal(err)
	}
	with := func(rest string) *plan.Input {
		return &plan.Input{Data: &plan.Data{Fleet: fleet}, Policy: policy(t, rest)}
	}
	r := &sim.Result{Nodes: 100, FleetPeak: sim.Peak{Out: 6}, NotNeeded: 3, LongestWait: sim.Seconds(5 * time.Hour)}
	for _, c := range []struct{ meets, fails string }{
		{"maxOut: 6%", "maxOut: 5%"},
		{"maxNotNeeded: 3", "maxNotNeeded: 2"},
		{"maxWait: 5h", "maxWait: 4h"},
	} {
		if got := Failures(with("expect: {"+c.meets+"}"), r); len(got) != 0 {
			t.Errorf("%s: got %v, want no failures", c.meets, got)
		}
		if got := Failures(with("expect: {"+c.fails+"}"), r); len(got) != 1 {
			t.Errorf("%s: got %v, want one failure", c.fails, got)
		}
	}
	if got := Failures(with(""), r); len(got) != 0 {
		t.Errorf("no expectations: got %v", got)
	}
	// A policy that can never repair a node must not pass, however good it looks.
	for _, limits := range []string{"limits: [{max: 0}]", "limits: [{label: rack, max: 5%}]"} {
		in := with(limits + "\nexpect: {maxNotNeeded: 5}")
		if got := Verdict(in, &sim.Result{Nodes: 100}); got != "fail" {
			t.Errorf("%s: got %s, want fail", limits, got)
		}
	}
}

func TestWarnings(t *testing.T) {
	fleet, err := plan.ReadFleet(strings.NewReader("groups: [{name: g, count: 30, every: {rack: 20}}]")) // racks of 20 and 10
	if err != nil {
		t.Fatal(err)
	}
	in := &plan.Input{Data: &plan.Data{Fleet: fleet}, Policy: policy(t, "limits: [{max: 1%}, {label: rack, max: 5%}]\nbreaker: {max: 1%, window: 5m}")}
	got := Warnings(in, &sim.Result{Nodes: 30, UnmatchedChecks: []string{"Disk"}, Removals: []sim.Removal{{}}})
	for _, want := range []string{`"Disk"`, "fleet limit", "1 of 2 groups", "breaker", "really broken"} {
		if !slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, want) }) {
			t.Errorf("no warning about %s in %v", want, got)
		}
	}
	in.Policy = policy(t, "limits: [{max: 10%}, {label: rack, max: 10%}]")
	in.History.Events = []plan.Event{{Node: "g-0001", Check: "c", Status: "unhealthy"}}
	if got := Warnings(in, &sim.Result{Nodes: 30}); len(got) != 0 {
		t.Errorf("a good policy got warnings: %v", got)
	}
}

func TestWarningAboutCordonedNodes(t *testing.T) {
	in := &plan.Input{Data: &plan.Data{}, Policy: policy(t, "")}
	for _, node := range []string{"a", "a", "b"} {
		in.History.Events = append(in.History.Events, plan.Event{Node: node, Check: plan.Cordoned, Status: "unhealthy"})
	}
	got := strings.Join(Warnings(in, &sim.Result{}), "\n")
	if !strings.Contains(got, "cordoned in this time: 2.") || strings.Contains(got, "NodeHealthCheck") {
		t.Errorf("got %q", got)
	}
	in.Policy.Medik8s = true
	if got := strings.Join(Warnings(in, &sim.Result{}), "\n"); !strings.Contains(got, "NodeHealthCheck controller ignores cordons") {
		t.Errorf("got %q", got)
	}
}

func TestShort(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 90 * time.Second: "1m30s", 2 * time.Minute: "2m", 10 * time.Minute: "10m",
		time.Hour: "1h", 20 * time.Hour: "20h", 61 * time.Minute: "1h1m", time.Hour + time.Second: "1h0m1s",
	} {
		if got := short(sim.Seconds(d)); got != want {
			t.Errorf("%d: got %s, want %s", d, got, want)
		}
	}
}

func TestWarningAboutUntestedRules(t *testing.T) {
	in := &plan.Input{Data: &plan.Data{}, Policy: policy(t, "")}
	in.History.Events = []plan.Event{{Node: "a", Check: "c", Status: "healthy"}, {Node: "a", Check: "d", Status: "unhealthy"}}
	if got := strings.Join(Warnings(in, &sim.Result{}), "\n"); !strings.Contains(got, "Rules not tested") || !strings.HasSuffix(got, ": r") {
		t.Errorf("got %q", got)
	}
}

func TestTableSaysWhichRowANoteIsAbout(t *testing.T) {
	fleet, err := plan.ReadFleet(strings.NewReader("groups: [{name: g, count: 30}]"))
	if err != nil {
		t.Fatal(err)
	}
	var table Table
	for _, share := range []string{"1%", "2%", "50%"} {
		in := &plan.Input{Data: &plan.Data{Fleet: fleet}, Policy: policy(t, "limits: [{max: "+share+"}]")}
		table.Add(share, in, &sim.Result{Nodes: 30, UnmatchedChecks: []string{"Disk"}})
	}
	want := []string{
		"1%: the fleet limit 1% is less than one node, so nothing is ever repaired",
		"Rules not tested, because their check never fails in this history: r",
		`no rule covers the check "Disk"`,
		"2%: the fleet limit 2% is less than one node, so nothing is ever repaired",
	}
	if got := table.notes(); !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestMany(t *testing.T) {
	for n, want := range map[int]string{0: "0 nodes", 1: "1 node", 2: "2 nodes"} {
		if got := many(n, "node"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
