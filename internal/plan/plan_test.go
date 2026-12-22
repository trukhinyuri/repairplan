package plan

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/trukhinyuri/repairplan/internal/gate"
)

const rule = "name: p\nrules: [{name: a, check: GpuXid79, for: 1m, repair: 1h}]\n"

func TestReadPolicyRejectsMistakes(t *testing.T) {
	if _, err := ReadPolicy(strings.NewReader(rule + "limits: [{label: rack, max: 5%, count: unhealthy}, {max: 2, count: out}]\nbreaker: {max: 2, window: 5m}\n")); err != nil {
		t.Fatalf("a good policy was rejected: %v", err)
	}
	for name, c := range map[string]struct{ in, want string }{
		"empty":             {"", "empty"},
		"typo in a field":   {rule + "limitz: []", "limitz"},
		"no rules":          {"name: p", "no rules"},
		"no repair time":    {"name: p\nrules: [{name: a, check: x}]", "repair"},
		"same rule twice":   {"name: p\nrules: [{name: a, check: x, repair: 1h}, {name: a, check: y, repair: 1h}]", "twice"},
		"a good status":     {"name: p\nrules: [{name: a, check: Ready, repair: 1h}]", "Ready=Unknown"},
		"a good status 2":   {"name: p\nrules: [{name: a, check: KernelReady=True, repair: 1h}]", "KernelReady=False"},
		"a wrong status":    {"name: p\nrules: [{name: a, check: Ready=unknown, repair: 1h}]", "True, False or Unknown"},
		"kubectl's words":   {"name: p\nrules: [{name: a, check: NotReady, repair: 1h}]", "write Ready=False"},
		"another object":    {"kind: MachineHealthCheck\nmetadata: {name: x}", "MachineHealthCheck is not supported"},
		"two policies":      {rule + "---\n" + rule, "more than one document"},
		"bad duration":      {"name: p\nrules: [{name: a, check: x, repair: soon}]", "soon"},
		"negative duration": {"name: p\nrules: [{name: a, check: x, for: -1m, repair: 1h}]", "negative"},
		"limit without max": {rule + "limits: [{label: rack}]", "no max"},
		"bad percentage":    {rule + "limits: [{max: 500%}]", "out of range"},
		"bad count":         {rule + "limits: [{max: 1, count: all}]", "count"},
		"useless wait":      {rule + "limits: [{max: 1, healthyFor: 5m}]", "count: unhealthy"},
		"breaker no window": {rule + "breaker: {max: 1}", "window"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadPolicy(strings.NewReader(c.in))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want an error about %q", err, c.want)
			}
		})
	}
}

func TestChecksHaveOneSpelling(t *testing.T) {
	p, err := ReadPolicy(strings.NewReader("name: p\nrules: [{name: a, check: GpuXid79=True, repair: 1h}, {name: b, check: Ready=Unknown, repair: 1h}]"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := ReadHistory(strings.NewReader(`{"time":"2026-01-01T00:00:00Z","node":"a","check":"GpuXid79=True","status":"healthy"}`))
	if err != nil {
		t.Fatal(err)
	}
	if h.Events[0].Check != "GpuXid79" || !p.Covers("GpuXid79") || !p.Covers("Ready=Unknown") || p.Covers("Ready=False") {
		t.Errorf("check %q, rules %+v", h.Events[0].Check, p.Rules)
	}
}

// kubectl get nodes -o json, and the same as YAML.
func TestReadFleetFromKubectl(t *testing.T) {
	for _, in := range []string{
		`{"apiVersion":"v1","kind":"List","items":[
			{"apiVersion":"v1","kind":"Node","metadata":{"name":"a","labels":{"zone":"z1"}},"spec":{},"status":{"capacity":{"cpu":"4"}}},
			{"apiVersion":"v1","kind":"Node","metadata":{"name":"b"}}]}`,
		"apiVersion: v1\nkind: NodeList\nitems:\n- metadata: {name: a, labels: {zone: z1}}\n  status: {capacity: {cpu: \"4\"}}\n- metadata: {name: b}\n",
	} {
		f, err := ReadFleet(strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Nodes) != 2 || f.Nodes[0].Name != "a" || f.Nodes[0].Labels["zone"] != "z1" || f.Nodes[1].Name != "b" {
			t.Errorf("got %+v", f.Nodes)
		}
	}
	for _, bad := range []string{
		`{"kind":"List","items":[]}`,
		`{"apiVersion":"v1","kind":"Node","metadata":{"name":"a"}}`,
		`{"kind":"List","items":[{"metadata":{"name":"a"}}]}` + "\n" + `{"kind":"List","items":[{"metadata":{"name":"b"}}]}`,
		"kind: List\nitems: [{metadata: {name: a}}]\n---\nkind: List\nitems: [{metadata: {name: b}}]\n",
	} {
		if f, err := ReadFleet(strings.NewReader(bad)); err == nil {
			t.Errorf("%s: got %d nodes, want an error", bad, len(f.Nodes))
		}
	}
}

func TestReadFleetExpandsGroups(t *testing.T) {
	f, err := ReadFleet(strings.NewReader("groups: [{name: g, count: 5, labels: {pool: x}, every: {rack: 2}}]\nnodes: [{name: extra}]"))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Nodes) != 6 || f.Nodes[4].Name != "g-0005" || f.Nodes[4].Labels["rack"] != "g-rack-03" || f.Nodes[4].Labels["pool"] != "x" {
		t.Errorf("got %+v", f.Nodes)
	}
	for _, in := range []string{"groups: []", "groups: [{name: g}]", "groups: [{name: g, count: 2, every: {rack: 0}}]", "nodes: [{labels: {}}]"} {
		if _, err := ReadFleet(strings.NewReader(in)); err == nil {
			t.Errorf("%s: want an error", in)
		}
	}
}

func TestReadHistory(t *testing.T) {
	h, err := ReadHistory(strings.NewReader(`
{"time":"2026-01-01T00:02:00.7Z","node":"b","check":"c","status":"healthy"}
{"time":"2026-01-01T06:00:00Z"}
{"time":"2026-01-01T00:02:00.1Z","node":"b","check":"c","status":"unhealthy"}
{"time":"2026-01-01T00:01:00Z","node":"a","check":"c","status":"unhealthy","node_broken":true}
`))
	if err != nil {
		t.Fatal(err)
	}
	at := func(hour, minute int) time.Time { return time.Date(2026, 1, 1, hour, minute, 0, 0, time.UTC) }
	if len(h.Events) != 3 || h.Events[0].Node != "a" || !*h.Events[0].NodeBroken || h.Events[1].Status != "unhealthy" || h.Events[2].Status != "healthy" {
		t.Errorf("events are not sorted or not read: %+v", h.Events)
	}
	if !h.Events[1].Time.Equal(at(0, 2)) || !h.From.Equal(at(0, 1)) || !h.To.Equal(at(6, 0)) {
		t.Errorf("second event at %v, history from %v to %v", h.Events[1].Time, h.From, h.To)
	}
	var out bytes.Buffer
	if err := h.Write(&out); err != nil {
		t.Fatal(err)
	}
	if again, err := ReadHistory(&out); err != nil || !reflect.DeepEqual(h, again) {
		t.Errorf("the history changed after writing: %+v, %v", again, err)
	}
	good := `{"time":"2026-01-01T00:00:00Z","node":"a","check":"c","status":"healthy"}` + "\n"
	for name, bad := range map[string]string{
		"not JSON": "oops", "unknown field": `{"when":"now"}`,
		"no time":                  `{"node":"a","check":"c","status":"healthy"}`,
		"no node":                  `{"time":"2026-01-01T00:00:00Z","check":"c","status":"healthy"}`,
		"bad status":               `{"time":"2026-01-01T00:00:00Z","node":"a","check":"c","status":"meh"}`,
		"a healthy node is broken": `{"time":"2026-01-01T00:00:00Z","node":"a","check":"c","status":"healthy","node_broken":true}`,
	} {
		if _, err := ReadHistory(strings.NewReader(good + bad)); err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%s: got %v, want an error that names line 2", name, err)
		}
	}
	for _, quiet := range []string{"\n", `{"time":"2026-01-01T00:00:00Z"}`} {
		if _, err := ReadHistory(strings.NewReader(quiet)); err == nil {
			t.Errorf("%q: a history without events must be an error", quiet)
		}
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	event := func(node string) string {
		return `{"time":"2026-01-01T00:00:00Z","node":"` + node + `","check":"GpuXid79","status":"unhealthy"}` + "\n"
	}
	const end = `{"time":"2026-01-02T00:00:00Z"}` + "\n"
	fleet, policy := write("fleet", "nodes: [{name: a}]"), write("policy", rule)

	d, err := LoadData(fleet, write("history", event("gone")+event("a")+event("gone")+event("old")+end))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.History.Events) != 1 || !slices.Equal(d.UnknownNodes, []string{"gone", "old"}) || d.UnknownEvents != 3 {
		t.Errorf("got %+v", d)
	}
	p, err := LoadPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.With(p); err != nil {
		t.Error(err)
	}
	healthy, err := LoadData(fleet, write("healthy", strings.ReplaceAll(event("a"), "unhealthy", "healthy")+end))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := healthy.With(p); err == nil {
		t.Error("no node ever had a problem: want an error")
	}
	if p, err = LoadPolicy(write("rack", rule+"limits: [{label: rack, max: 1}]")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.With(p); err == nil {
		t.Error("no node has the label rack: want an error")
	}

	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	if _, err := w.Write([]byte(event("a") + end)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if d, err := LoadData(fleet, write("history.gz", z.String())); err != nil || len(d.History.Events) != 1 {
		t.Errorf("compressed: %+v, %v", d, err)
	}

	for name, file := range map[string]string{
		"history of another fleet": write("other", event("gone")+end),
		"one moment":               write("moment", event("a")),
		"broken gzip":              write("broken", "\x1f\x8b"),
		"no file":                  filepath.Join(dir, "nothing"),
	} {
		if _, err := LoadData(fleet, file); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestSet(t *testing.T) {
	read := func() *Policy {
		p, err := ReadPolicy(strings.NewReader(rule + `
limits: [{max: 5%}, {label: topology.kubernetes.io/zone, max: 1, count: unhealthy}, {label: rack, max: 1}, {label: rack, max: 9, count: unhealthy}]
breaker: {max: 2, window: 5m}
`))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for setting, c := range map[string]struct {
		value string
		get   func(*Policy) any
		want  any
	}{
		"rules.a.for":      {"7m", func(p *Policy) any { return p.Rules[0].For }, Duration(7 * time.Minute)},
		"rules.a.repair":   {"2h", func(p *Policy) any { return p.Rules[0].Repair }, Duration(2 * time.Hour)},
		"limits.fleet.max": {"7%", func(p *Policy) any { return p.Limits[0].Max.Amount }, gate.Amount{N: 7, Percent: true}},
		"limits.topology.kubernetes.io/zone.healthyFor": {"3m", func(p *Policy) any { return p.Limits[1].HealthyFor }, Duration(3 * time.Minute)},
		"breaker.max":        {"4", func(p *Policy) any { return p.Breaker.Max.Amount }, gate.Amount{N: 4}},
		"breaker.window":     {"1h", func(p *Policy) any { return p.Breaker.Window }, Duration(time.Hour)},
		"breaker.resetAfter": {"2d", func(p *Policy) any { return p.Breaker.ResetAfter }, Duration(48 * time.Hour)},
	} {
		p := read()
		if err := p.Set(setting, c.value); err != nil {
			t.Errorf("%s: %v", setting, err)
		} else if got := c.get(p); got != c.want || p.SHA256 != "" {
			t.Errorf("%s: got %v, want %v", setting, got, c.want)
		}
	}
	for setting, want := range map[string]string{
		"rules.b.for":             "rules.a.for", // names what exists
		"limits.rack.max":         "ambiguous",
		"limits.fleet.max":        "many",
		"limits.fleet.healthyFor": "no setting", // this limit does not count sick nodes
		"rules.a.repair":          "longer than zero",
	} {
		value := "0s"
		if setting == "limits.fleet.max" {
			value = "many"
		}
		if err := read().Set(setting, value); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want an error about %q", setting, err, want)
		}
	}
}

// The web page changes a policy and shows it as YAML again.
func TestAPolicySurvivesWriting(t *testing.T) {
	want, err := ReadPolicy(strings.NewReader(rule + `
limits: [{max: 5%}, {label: rack, max: 1, count: unhealthy, healthyFor: 90s}]
breaker: {max: 2, window: 1h30m, resetAfter: 1h}
expect: {maxOut: 0, maxNotNeeded: 10%, maxWait: 4h}
`))
	if err != nil {
		t.Fatal(err)
	}
	text, err := yaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadPolicy(bytes.NewReader(text))
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	got.SHA256, want.SHA256 = "", "" // the text is another one
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the policy changed:\n%s", text)
	}
}

func TestCheck(t *testing.T) {
	f, err := ReadFleet(strings.NewReader("groups: [{name: g, count: 40, every: {rack: 10}}]\nnodes: [{name: extra}]"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ limits, want string }{
		{"limits: [{max: 5%}, {label: rack, max: 1}]", "without the label \"rack\": 1"},
		{"limits: [{max: 2%}]", "the fleet limit 2% is less than one node"},
		{"limits: [{label: rack, max: 10%}]", "the limit 10% per rack is less than one node in 1 of 5 groups"},
		{"breaker: {max: 1%, window: 1h}", "the breaker limit 1% is less than one node"},
		{"limits: [{label: power, max: 1}]", `no node has the label "power"`},
	} {
		p, err := ReadPolicy(strings.NewReader("name: p\nrules: [{name: r, check: Bad, repair: 1h}]\n" + c.limits))
		if err != nil {
			t.Fatal(err)
		}
		notes, _, err := p.Check(f)
		got := strings.Join(notes, "\n")
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.limits, got, c.want)
		}
	}
}
