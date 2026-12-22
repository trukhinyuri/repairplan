// Package plan reads the three inputs of a replay: fleet, policy and history.
package plan

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/trukhinyuri/repairplan/internal/gate"
)

// Duration is a time.Duration written as "5m" in YAML.
type Duration time.Duration

// Set parses the value. Besides Go durations it knows whole days, such as 30d.
func (d *Duration) Set(s string) error {
	v, err := time.ParseDuration(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		v = time.Duration(n) * 24 * time.Hour
	}
	if err != nil {
		return fmt.Errorf("%q is not a duration such as 90s, 5m, 2h or 30d", s)
	}
	if v < 0 {
		return fmt.Errorf("duration %q is negative", s)
	}
	*d = Duration(v)
	return nil
}

// String drops the zero units: 2h and not 2h0m0s.
func (d Duration) String() string {
	s := time.Duration(d).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error { return setFrom(n, d) }

// MarshalYAML implements yaml.Marshaler.
func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

// Amount is a gate.Amount written as 3 or "5%" in YAML.
type Amount struct{ gate.Amount }

// Set parses the value.
func (a *Amount) Set(s string) error {
	v, err := gate.ParseAmount(s)
	if err != nil {
		return err
	}
	v.Up = a.Up // how to round belongs to the policy and not to the value
	a.Amount = v
	return nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (a *Amount) UnmarshalYAML(n *yaml.Node) error { return setFrom(n, a) }

// MarshalYAML implements yaml.Marshaler.
func (a Amount) MarshalYAML() (any, error) {
	if a.Percent {
		return a.String(), nil
	}
	return a.N, nil
}

func setFrom(n *yaml.Node, v flag.Value) error {
	if err := v.Set(n.Value); err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	return nil
}

// Rule says when a node needs repair and how long the repair takes.
type Rule struct {
	Name string `yaml:"name"`
	// Check is the name of the check. For a Kubernetes node condition it is the
	// type if True is bad, such as GpuXid79, or the type and the bad status,
	// such as Ready=Unknown.
	Check string `yaml:"check"`
	// For is how long the check must stay unhealthy before the rule acts.
	For Duration `yaml:"for,omitempty"`
	// Repair is how long the node stays out of service.
	Repair Duration `yaml:"repair"`
}

// Limit is the YAML form of gate.Limit.
type Limit struct {
	Label string  `yaml:"label,omitempty"`
	Max   *Amount `yaml:"max"`
	Count string  `yaml:"count,omitempty"`
	// HealthyFor is how long a node must be healthy before it stops counting.
	HealthyFor Duration `yaml:"healthyFor,omitempty"`
}

// Breaker is the YAML form of gate.Breaker.
type Breaker struct {
	Max    *Amount  `yaml:"max"`
	Window Duration `yaml:"window"`
	// ResetAfter is how long a person needs to find the cause and reset the
	// breaker. Only the replay uses it: the controller never resets by itself.
	// Zero means that nobody comes.
	ResetAfter Duration `yaml:"resetAfter,omitempty"`
}

// Expect is what must be true after the replay. An unset field is not checked.
type Expect struct {
	MaxOut *Amount `yaml:"maxOut,omitempty"`
	// MaxNotNeeded is a number of repairs or a share of all repairs.
	MaxNotNeeded *Amount `yaml:"maxNotNeeded,omitempty"`
	// MaxWait is how long the limits may hold a node that a rule wants. It
	// catches a policy that is safe but too slow.
	MaxWait *Duration `yaml:"maxWait,omitempty"`
}

// Policy is a repair policy: rules, safety limits and expectations.
type Policy struct {
	Name     string    `yaml:"name"`
	Selector *Selector `yaml:"selector,omitempty"`
	Rules    []Rule    `yaml:"rules"`
	Limits   []Limit   `yaml:"limits,omitempty"`
	Breaker  *Breaker  `yaml:"breaker,omitempty"`
	Expect   Expect    `yaml:"expect,omitempty"`
	// Notes say what was lost when the policy came from another format.
	Notes []string `yaml:"-"`
	// SHA256 is the hash of the file. It is empty after a change.
	SHA256 string `yaml:"-"`
	// Medik8s is set if the policy came from a NodeHealthCheck.
	Medik8s bool `yaml:"-"`
	// guessed is set if the other format does not say how long a repair takes.
	guessed bool
}

// SetRepair changes how long every repair takes.
func (p *Policy) SetRepair(d Duration) {
	for i := range p.Rules {
		p.Rules[i].Repair = d
	}
	p.guessed, p.SHA256 = false, ""
}

// Covers reports whether a rule acts on the check. Other checks do not count
// as problems: the policy says nothing about them.
func (p *Policy) Covers(check string) bool {
	return slices.ContainsFunc(p.Rules, func(r Rule) bool { return r.Check == check })
}

// Gate converts the limits for the gate package.
func (p *Policy) Gate() gate.Config {
	var c gate.Config
	for _, l := range p.Limits {
		c.Limits = append(c.Limits, gate.Limit{
			Label: l.Label, Max: l.Max.Amount, CountUnhealthy: l.Count == "unhealthy",
			HealthyFor: time.Duration(l.HealthyFor),
		})
	}
	if p.Breaker != nil {
		c.Breaker = &gate.Breaker{Max: p.Breaker.Max.Amount, Window: time.Duration(p.Breaker.Window)}
	}
	return c
}

// Setting is one value of a policy that has a name of its own.
type Setting struct {
	Name string
	flag.Value
}

// Settings lists the values that Set can change: rules.NAME.for,
// rules.NAME.repair, limits.LABEL.max, limits.LABEL.healthyFor, breaker.max,
// breaker.window and breaker.resetAfter. The limit without a label is called
// limits.fleet.
func (p *Policy) Settings() []Setting {
	var out []Setting
	for i := range p.Rules {
		r := &p.Rules[i]
		out = append(out, Setting{"rules." + r.Name + ".for", &r.For}, Setting{"rules." + r.Name + ".repair", &r.Repair})
	}
	for i := range p.Limits {
		l := &p.Limits[i]
		name := "limits." + cmp.Or(l.Label, "fleet")
		out = append(out, Setting{name + ".max", l.Max})
		if l.Count == "unhealthy" {
			out = append(out, Setting{name + ".healthyFor", &l.HealthyFor})
		}
	}
	if b := p.Breaker; b != nil {
		out = append(out, Setting{"breaker.max", b.Max}, Setting{"breaker.window", &b.Window}, Setting{"breaker.resetAfter", &b.ResetAfter})
	}
	return out
}

// Set changes one setting by its name.
func (p *Policy) Set(name, value string) error {
	var found []Setting
	var names []string
	for _, s := range p.Settings() {
		names = append(names, s.Name)
		if s.Name == name {
			found = append(found, s)
		}
	}
	switch len(found) {
	case 0:
		return fmt.Errorf("no setting %q, the policy has: %s", name, strings.Join(names, ", "))
	case 1:
		if err := found[0].Set(value); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		p.SHA256 = ""
		return p.validate()
	default:
		return fmt.Errorf("%s is ambiguous: %d limits have this label", name, len(found))
	}
}

// Check compares the policy with the nodes it is for. A limit that cannot work
// is an error. The notes are about limits that do something else than their
// author may expect.
//
// blocked describes a limit that never allows any repair.
func (p *Policy) Check(f Fleet) (notes []string, blocked string, err error) {
	notes = slices.Clone(p.Notes)
	note := func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) }
	if p.guessed {
		note("The policy does not say how long a repair takes. The replay assumes %s. Change it with -repair.", assumedRepair)
	}
	for _, l := range p.Limits {
		if l.Label == "" {
			if l.Max.Of(len(f.Nodes)) == 0 {
				blocked = fmt.Sprintf("the fleet limit %s is less than one node, so nothing is ever repaired", l.Max)
				note("%s", blocked)
			}
			continue
		}
		groups, missing := map[string]int{}, 0
		for _, n := range f.Nodes {
			value, ok := n.Labels[l.Label]
			groups[value]++
			if !ok {
				missing++
			}
		}
		if missing == len(f.Nodes) {
			return nil, "", fmt.Errorf("policy %s: no node has the label %q, so its limit would do nothing", p.Name, l.Label)
		}
		if missing > 0 {
			note("nodes without the label %q: %d. They share one limit", l.Label, missing)
		}
		small := 0
		for _, size := range groups {
			if l.Max.Of(size) == 0 {
				small++
			}
		}
		if small > 0 {
			text := fmt.Sprintf("the limit %s per %s is less than one node in %d of %d groups, so nothing is repaired there", l.Max, l.Label, small, len(groups))
			note("%s", text)
			if small == len(groups) {
				blocked = text
			}
		}
	}
	if b := p.Breaker; b != nil && b.Max.Of(len(f.Nodes)) == 0 {
		note("the breaker limit %s is less than one node, so the first repair trips it", b.Max)
	}
	return notes, blocked, nil
}

func (p *Policy) validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if p.Name == "" {
		fail("name is empty")
	}
	if p.Selector != nil {
		if err := p.Selector.validate(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(p.Rules) == 0 {
		fail("no rules")
	}
	seen := map[string]bool{}
	for i, r := range p.Rules {
		if r.Name == "" {
			fail("rule %d has no name", i+1)
		} else if seen[r.Name] {
			fail("rule %q is listed twice", r.Name)
		}
		seen[r.Name] = true
		_, status, hasStatus := strings.Cut(r.Check, "=")
		switch {
		case r.Check == "":
			fail("rule %q has no check", r.Name)
		case hasStatus && status != "False" && status != "Unknown":
			fail("rule %q: check %s: the status must be True, False or Unknown", r.Name, r.Check)
		case r.Check == "NotReady":
			fail("rule %q: write Ready=False or Ready=Unknown, no node has the condition NotReady", r.Name)
		case strings.HasSuffix(r.Check, "Ready"):
			// Without a status the check means "Ready is True": every good node.
			fail("rule %q: write %s=False or %s=Unknown, because %s=True is healthy", r.Name, r.Check, r.Check, r.Check)
		}
		if r.Repair <= 0 {
			fail("rule %q: repair must be longer than zero", r.Name)
		}
	}
	for i, l := range p.Limits {
		if l.Max == nil {
			fail("limit %d has no max", i+1)
		}
		if !slices.Contains([]string{"", "out", "unhealthy"}, l.Count) {
			fail(`limit %d: count is %q, want "out" or "unhealthy"`, i+1, l.Count)
		}
		if l.HealthyFor > 0 && l.Count != "unhealthy" {
			fail("limit %d: healthyFor works only with count: unhealthy", i+1)
		}
	}
	if b := p.Breaker; b != nil {
		if b.Max == nil {
			fail("breaker has no max")
		}
		if b.Window <= 0 {
			fail("breaker window must be longer than zero")
		}
	}
	return errors.Join(errs...)
}

// Group describes many similar nodes.
type Group struct {
	Name   string            `yaml:"name"`
	Count  int               `yaml:"count"`
	Labels map[string]string `yaml:"labels"`
	// Every puts each run of N neighbours into one group: {rack: 20} makes
	// nodes 1-20 share a rack, 21-40 the next one, and so on.
	Every map[string]int `yaml:"every"`
}

type fleetFile struct {
	Groups []Group `yaml:"groups"`
	Nodes  []node  `yaml:"nodes"`
}

type node struct {
	Name   string            `yaml:"name" json:"name"`
	Labels map[string]string `yaml:"labels" json:"labels"`
}

// nodeList is what "kubectl get nodes" prints. Most fields are ignored.
type nodeList struct {
	Kind  string `yaml:"kind" json:"kind"`
	Items []struct {
		Metadata node `yaml:"metadata" json:"metadata"`
	} `yaml:"items" json:"items"`
}

// Fleet is the list of nodes.
type Fleet struct{ Nodes []gate.Node }

// Cordoned is a check with a special meaning: "unhealthy" says that a person
// took the node out of service, for example for maintenance.
const Cordoned = "Cordoned"

// Event is one line of history: a check on a node changed its state.
type Event struct {
	Time   time.Time `json:"time"`
	Node   string    `json:"node"`
	Check  string    `json:"check"`
	Status string    `json:"status"` // "healthy" or "unhealthy"
	// NodeBroken is what the investigation found later: was it really the
	// node? Leave it out if nobody knows.
	NodeBroken *bool `json:"node_broken,omitempty"`
}

// History is what happened between two moments.
type History struct {
	From, To time.Time
	Events   []Event // by time
}

// Data is the past that a policy is replayed on.
type Data struct {
	Fleet   Fleet
	History History
	// UnknownNodes are in the history but not in the fleet. Their events are
	// not in History.
	UnknownNodes  []string
	UnknownEvents int
}

// Input is everything one replay needs.
type Input struct {
	*Data
	Policy *Policy
}

// LoadData reads a fleet and a history. Both files can be gzipped.
func LoadData(fleetPath, historyPath string) (*Data, error) {
	fleet, err := LoadFleet(fleetPath)
	if err != nil {
		return nil, err
	}
	history, err := loadFile(historyPath, ReadHistory)
	if err != nil {
		return nil, err
	}
	return NewData(fleet, history)
}

// LoadFleet reads a fleet.
func LoadFleet(path string) (Fleet, error) { return loadFile(path, ReadFleet) }

// LoadPolicy reads a policy file.
func LoadPolicy(path string) (*Policy, error) { return loadFile(path, ReadPolicy) }

// NewData puts a fleet and a history together. Real fleets change, so a node
// that is gone today can still be in the history. Its events are dropped.
func NewData(fleet Fleet, history History) (*Data, error) {
	known := make(map[string]bool, len(fleet.Nodes))
	for _, n := range fleet.Nodes {
		known[n.Name] = true
	}
	d := &Data{Fleet: fleet, History: History{From: history.From, To: history.To}}
	unknown := map[string]bool{}
	for _, e := range history.Events {
		if known[e.Node] {
			d.History.Events = append(d.History.Events, e)
			continue
		}
		d.UnknownEvents++
		if !unknown[e.Node] {
			unknown[e.Node] = true
			d.UnknownNodes = append(d.UnknownNodes, e.Node)
		}
	}
	if !history.From.Before(history.To) {
		return nil, errors.New("the history has only one moment. Add a last line with the time when it ends, such as {\"time\":\"2026-03-02T18:00:00Z\"}")
	}
	if len(d.History.Events) == 0 {
		return nil, fmt.Errorf("no node in the history is in the fleet: the fleet has %q, the history has %q. Nodes that were replaced under a new name do not match", fleet.Nodes[0].Name, d.UnknownNodes[0])
	}
	return d, nil
}

// With takes the nodes that the policy is for, and checks that it fits them and
// has something to do.
func (d *Data) With(p *Policy) (*Input, error) {
	own := *d
	own.Fleet.Nodes = nil
	names := map[string]bool{}
	for _, n := range d.Fleet.Nodes {
		if p.Selects(n.Labels) {
			own.Fleet.Nodes = append(own.Fleet.Nodes, n)
			names[n.Name] = true
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("policy %s selects no node of the fleet", p.Name)
	}
	if _, _, err := p.Check(own.Fleet); err != nil {
		return nil, err
	}
	if len(names) < len(d.Fleet.Nodes) {
		own.History.Events = nil
		for _, e := range d.History.Events {
			if names[e.Node] {
				own.History.Events = append(own.History.Events, e)
			}
		}
	}
	if !slices.ContainsFunc(own.History.Events, func(e Event) bool { return e.Status == "unhealthy" && p.Covers(e.Check) }) {
		return nil, fmt.Errorf("policy %s: no rule matches any problem of its %d nodes, so the replay would prove nothing", p.Name, len(names))
	}
	return &Input{Data: &own, Policy: p}, nil
}

func loadFile[T any](name string, read func(io.Reader) (T, error)) (T, error) {
	var zero T
	f, err := os.Open(name)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	v, err := read(f)
	if err != nil {
		return zero, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

// unzip looks at the first bytes, so the name of a file does not matter.
func unzip(r io.Reader) (io.Reader, error) {
	b := bufio.NewReader(r)
	if magic, _ := b.Peek(2); !bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		return b, nil
	}
	return gzip.NewReader(b)
}

// ReadPolicy parses a policy. Unknown fields are errors, so a typo in a limit
// cannot silently switch the limit off.
//
// It also reads a NodeHealthCheck of Medik8s.
func ReadPolicy(r io.Reader) (*Policy, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var object struct {
		Kind string `yaml:"kind"`
	}
	_ = yaml.Unmarshal(data, &object) // an error here comes again below
	p := &Policy{}
	switch object.Kind {
	case "NodeHealthCheck":
		check := &nodeHealthCheck{}
		if err := decode(data, check, true); err != nil {
			return nil, err
		}
		if p, err = check.policy(); err != nil {
			return nil, err
		}
	case "":
		if err := decode(data, p, true); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("kind %s is not supported, want a repairplan policy or one NodeHealthCheck", object.Kind)
	}
	p.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	for i := range p.Rules {
		p.Rules[i].Check = checkName(p.Rules[i].Check)
	}
	return p, p.validate()
}

// ReadFleet parses a fleet and expands its groups. It also reads the output of
// "kubectl get nodes" in JSON or YAML.
func ReadFleet(r io.Reader) (Fleet, error) {
	r, err := unzip(r)
	if err != nil {
		return Fleet{}, err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return Fleet{}, err
	}
	var (
		file fleetFile
		list nodeList
	)
	if json.Unmarshal(data, &list) != nil { // JSON is YAML too, but reads faster
		err = decode(data, &list, false)
	}
	if list.Kind != "" {
		if err != nil {
			return Fleet{}, err
		}
		if !strings.HasSuffix(list.Kind, "List") {
			return Fleet{}, fmt.Errorf("this is a %s. A fleet is the output of \"kubectl get nodes -o json\" or a repairplan file", list.Kind)
		}
		for _, n := range list.Items {
			file.Nodes = append(file.Nodes, n.Metadata)
		}
	} else if err := decode(data, &file, true); err != nil {
		return Fleet{}, err
	}
	var fleet Fleet
	for _, g := range file.Groups {
		if g.Name == "" || g.Count <= 0 {
			return Fleet{}, fmt.Errorf("group %q needs a name and a count above zero", g.Name)
		}
		for label, n := range g.Every {
			if n <= 0 {
				return Fleet{}, fmt.Errorf("group %q: every.%s must be above zero", g.Name, label)
			}
		}
		for i := range g.Count {
			labels := make(map[string]string, len(g.Labels)+len(g.Every))
			maps.Copy(labels, g.Labels)
			for label, n := range g.Every {
				labels[label] = fmt.Sprintf("%s-%s-%02d", g.Name, label, i/n+1)
			}
			fleet.Nodes = append(fleet.Nodes, gate.Node{Name: fmt.Sprintf("%s-%04d", g.Name, i+1), Labels: labels})
		}
	}
	for _, n := range file.Nodes {
		if n.Name == "" {
			return Fleet{}, errors.New("a node has no name")
		}
		fleet.Nodes = append(fleet.Nodes, gate.Node{Name: n.Name, Labels: n.Labels})
	}
	if len(fleet.Nodes) == 0 {
		return Fleet{}, errors.New("the fleet has no nodes")
	}
	return fleet, nil
}

// ReadHistory parses JSON Lines and sorts the events by time. A line with only
// a time says that the history covers this moment too, although nothing
// happened. All times become whole seconds, as in Kubernetes.
func ReadHistory(r io.Reader) (History, error) {
	var h History
	r, err := unzip(r)
	if err != nil {
		return h, err
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for line := 1; sc.Scan(); line++ {
		text := bytes.TrimSpace(sc.Bytes())
		if len(text) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(text))
		dec.DisallowUnknownFields()
		var e Event
		if err := dec.Decode(&e); err != nil {
			return h, fmt.Errorf("line %d: %w", line, err)
		}
		if dec.More() {
			return h, fmt.Errorf("line %d: more than one event", line)
		}
		if e.Time.IsZero() {
			return h, fmt.Errorf("line %d: no time", line)
		}
		if h.From.IsZero() || e.Time.Before(h.From) {
			h.From = e.Time
		}
		if e.Time.After(h.To) {
			h.To = e.Time
		}
		switch {
		case e == Event{Time: e.Time}:
			continue
		case e.Node == "" || e.Check == "":
			return h, fmt.Errorf("line %d: node and check are required", line)
		case e.Status != "healthy" && e.Status != "unhealthy":
			return h, fmt.Errorf(`line %d: status is %q, want "healthy" or "unhealthy"`, line, e.Status)
		case e.NodeBroken != nil && e.Status == "healthy":
			return h, fmt.Errorf(`line %d: node_broken belongs to the line with "unhealthy"`, line)
		}
		e.Check = checkName(e.Check)
		h.Events = append(h.Events, e)
	}
	if err := sc.Err(); err != nil {
		return h, err
	}
	if len(h.Events) == 0 {
		return h, errors.New("nothing happened in this history, so there is nothing to replay")
	}
	slices.SortStableFunc(h.Events, func(a, b Event) int { return a.Time.Compare(b.Time) })
	h.From, h.To = h.From.Truncate(time.Second), h.To.Truncate(time.Second)
	for i := range h.Events {
		h.Events[i].Time = h.Events[i].Time.Truncate(time.Second)
	}
	return h, nil
}

// Write writes the format that ReadHistory reads.
func (h History) Write(w io.Writer) error {
	type moment struct {
		Time time.Time `json:"time"`
	}
	enc := json.NewEncoder(w)
	if err := enc.Encode(moment{h.From}); err != nil {
		return err
	}
	for _, e := range h.Events {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	return enc.Encode(moment{h.To})
}

// checkName gives every check one spelling: GpuXid79=True is GpuXid79.
func checkName(s string) string { return strings.TrimSuffix(s, "=True") }

// goType is a part of YAML errors that helps nobody.
var goType = regexp.MustCompile(` in type \S*\w`)

// decode reads the only YAML document of a file.
func decode(data []byte, v any, strict bool) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(strict)
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("the file is empty")
		}
		return errors.New(goType.ReplaceAllString(strings.TrimPrefix(err.Error(), "yaml: "), ""))
	}
	if !errors.Is(dec.Decode(new(yaml.Node)), io.EOF) {
		return errors.New("the file has more than one document")
	}
	return nil
}
