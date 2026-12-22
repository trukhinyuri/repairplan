// Package sim replays a history of health events against a repair policy.
package sim

import (
	"cmp"
	"container/heap"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/trukhinyuri/repairplan/internal/engine"
	"github.com/trukhinyuri/repairplan/internal/gate"
	"github.com/trukhinyuri/repairplan/internal/plan"
)

// Removal is one node taken out of service.
type Removal struct {
	Time  time.Time `json:"time"`
	Node  string    `json:"node"`
	Rule  string    `json:"rule"`
	Check string    `json:"check"`
	// Waited is how long the limits held the node after the rule was due.
	Waited Seconds `json:"waited_seconds"`
	// NodeBroken comes from the history. Nil means nobody investigated.
	NodeBroken *bool `json:"node_broken,omitempty"`
	// BackAfter is set if the node became healthy in the history before the
	// repair would have finished, and nobody had cordoned it to work on it.
	BackAfter *Seconds `json:"back_after_seconds,omitempty"`
}

// Needed reports whether the repair made sense. What an investigation found
// counts most. Without it, a node that came back sooner needed no repair.
func (r Removal) Needed() bool {
	if r.NodeBroken != nil {
		return *r.NodeBroken
	}
	return r.BackAfter == nil
}

// Seconds is a duration that JSON shows in seconds.
type Seconds time.Duration

// MarshalJSON implements json.Marshaler.
func (s Seconds) MarshalJSON() ([]byte, error) {
	return strconv.AppendFloat(nil, time.Duration(s).Seconds(), 'f', -1, 64), nil
}

// Peak is the moment when the policy had the most nodes of one group in repair.
type Peak struct {
	Label string    `json:"label,omitempty"`
	Group string    `json:"group,omitempty"`
	Out   int       `json:"out"`
	Size  int       `json:"size"`
	Time  time.Time `json:"time"`
}

// Moment is how many nodes were in repair or sick after something happened.
type Moment struct {
	Time time.Time
	// Sick nodes report a problem but are still in service.
	Out, Sick int
}

// Result is everything the replay found out.
type Result struct {
	Policy    string    `json:"policy"`
	Nodes     int       `json:"nodes"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Events    int       `json:"events"`
	Removals  []Removal `json:"removals"`
	NotNeeded int       `json:"not_needed"`
	// Waiting are the nodes that the limits still hold at the end.
	Waiting []string `json:"waiting"`
	// Lost is the time that all nodes together were sick or in repair. Both a
	// useless repair and a long wait make it bigger.
	Lost       Seconds        `json:"lost_seconds"`
	Sick       Seconds        `json:"sick_seconds"`
	InRepair   Seconds        `json:"in_repair_seconds"`
	FleetPeak  Peak           `json:"fleet_peak"`
	LabelPeaks []Peak         `json:"label_peaks"` // for labels with a limit
	Held       map[string]int `json:"held"`
	// LongestWait is how long the limits held one node after its rule was due.
	LongestWait     Seconds     `json:"longest_wait_seconds"`
	BreakerTrips    []time.Time `json:"breaker_trips"`
	UnmatchedChecks []string    `json:"unmatched_checks"`
	Timeline        []Moment    `json:"-"` // for charts
}

// group is all nodes with one value of a label. The empty label is the fleet.
type group struct{ label, value string }

type nodeState struct {
	history      []plan.Event       // everything known about this node, by time
	conditions   []engine.Condition // active problems, oldest first
	healthySince time.Time
	countedTo    time.Time // Result.Sick is up to date until here
	repair       bool      // the policy took the node out
	lastRepair   time.Time // when it did so last, zero if never
	fixes        bool      // the repair has something to fix
	cordoned     bool      // a person took the node out
	returned     time.Time // when it was last put back into service
}

// waited is how long the limits have held the node. The time when it was out of
// service does not count.
func (n *nodeState) waited(r engine.Request, now time.Time) Seconds {
	if n.returned.After(r.Due) {
		return Seconds(now.Sub(n.returned))
	}
	return Seconds(now.Sub(r.Due))
}

// problems lists the conditions without known false alarms.
func (n *nodeState) problems() []engine.Condition {
	var out []engine.Condition
	for _, c := range n.conditions {
		if !falseAlarm(c.Broken) {
			out = append(out, c)
		}
	}
	return out
}

// falseAlarm reports whether an investigation cleared the node. Nobody may
// have looked, then it says no.
func falseAlarm(broken *bool) bool { return broken != nil && !*broken }

type simulation struct {
	in     *plan.Input
	gate   *gate.Gate
	nodes  map[string]*nodeState
	groups map[string][]group // of a node: the fleet, and one for each limited label
	size   map[group]int
	out    map[group]int   // nodes that the policy took out
	active map[string]bool // in service with at least one condition
	// waiting are the nodes that a rule wants to repair now, most urgent first.
	waiting []engine.Request
	due     map[string]engine.Request // the same, by node
	fresh   map[string]bool           // due since the last decision
	freed   bool                      // a limit may allow more than before

	lookAgain time.Time // the last such moment in the queue
	queue     queue
	held      map[string]map[string]bool // reason -> nodes
	peaks     map[string]Peak
	res       *Result
}

// Run replays the history. The same input always gives the same result.
func Run(in *plan.Input) (*Result, error) {
	g, err := gate.New(in.Policy.Gate(), in.Fleet.Nodes)
	if err != nil {
		return nil, err
	}
	s := &simulation{
		in: in, gate: g,
		nodes:  make(map[string]*nodeState, len(in.Fleet.Nodes)),
		groups: make(map[string][]group, len(in.Fleet.Nodes)),
		size:   map[group]int{},
		out:    map[group]int{},
		active: map[string]bool{},
		due:    map[string]engine.Request{},
		fresh:  map[string]bool{},
		held:   map[string]map[string]bool{},
		peaks:  map[string]Peak{},
		res: &Result{
			Policy: in.Policy.Name, Nodes: len(in.Fleet.Nodes), Events: len(in.History.Events),
			From: in.History.From, To: in.History.To,
			// Lists that are empty and not null in JSON.
			Removals: []Removal{}, Waiting: []string{}, LabelPeaks: []Peak{}, Held: map[string]int{},
			BreakerTrips: []time.Time{}, UnmatchedChecks: []string{},
		},
	}
	labels := []string{""}
	for _, l := range in.Policy.Limits {
		if !slices.Contains(labels, l.Label) {
			labels = append(labels, l.Label)
		}
	}
	for _, n := range in.Fleet.Nodes {
		s.nodes[n.Name] = &nodeState{}
		for _, label := range labels {
			key := group{label, n.Labels[label]}
			s.groups[n.Name] = append(s.groups[n.Name], key)
			s.size[key]++
		}
	}
	for i, e := range in.History.Events {
		n, ok := s.nodes[e.Node]
		if !ok {
			return nil, fmt.Errorf("%w: %s", gate.ErrUnknownNode, e.Node)
		}
		n.history = append(n.history, e)
		s.push(item{at: e.Time, event: &in.History.Events[i]})
	}
	// Every policy is judged over the same time. What happens after the end of
	// the history is unknown, so it does not count.
	for s.queue.Len() > 0 && !s.queue.items[0].at.After(in.History.To) {
		if err := s.step(); err != nil {
			return nil, err
		}
	}
	s.finish()
	return s.res, nil
}

// step handles everything that happens at one moment, and only then decides.
// Twenty nodes that fail in the same second are seen as twenty, not as one.
func (s *simulation) step() error {
	now := s.queue.items[0].at
	for s.queue.Len() > 0 && s.queue.items[0].at.Equal(now) {
		it := heap.Pop(&s.queue).(item)
		var err error
		switch {
		case it.event != nil:
			err = s.apply(*it.event)
		case it.returns != "":
			err = s.giveBack(now, it.returns)
		case it.due != "":
			s.update(now, it.due)
		case it.resetBreaker:
			s.gate.Reset()
			s.freed = true
		default:
			s.freed = true
		}
		if err != nil {
			return err
		}
	}
	if err := s.decide(now); err != nil {
		return err
	}
	s.res.Timeline = append(s.res.Timeline, Moment{Time: now, Out: s.out[group{}], Sick: len(s.active)})
	return nil
}

func (s *simulation) apply(e plan.Event) error {
	n, bad := s.nodes[e.Node], e.Status == "unhealthy"
	if e.Check == plan.Cordoned {
		return s.cordon(e.Time, e.Node, bad)
	}
	if !s.in.Policy.Covers(e.Check) {
		if !slices.Contains(s.res.UnmatchedChecks, e.Check) {
			s.res.UnmatchedChecks = append(s.res.UnmatchedChecks, e.Check)
		}
		return nil
	}
	i := slices.IndexFunc(n.conditions, func(c engine.Condition) bool { return c.Check == e.Check })
	if bad == (i >= 0) {
		return nil // nothing new
	}
	if n.repair && bad && !falseAlarm(e.NodeBroken) {
		return nil // the repair fixes this too
	}
	s.count(e.Time, e.Node)
	if !bad {
		n.conditions = slices.Delete(n.conditions, i, i+1)
		n.healthySince = e.Time
		return s.refresh(e.Time, e.Node)
	}
	n.conditions = append(n.conditions, engine.Condition{Check: e.Check, Since: e.Time, Broken: e.NodeBroken})
	for _, r := range s.in.Policy.Rules {
		if r.Check == e.Check {
			s.push(item{at: e.Time.Add(time.Duration(r.For)), due: e.Node})
		}
	}
	return s.refresh(e.Time, e.Node)
}

// refresh tells the gate how a node feels, after anything about it changed.
func (s *simulation) refresh(now time.Time, name string) error {
	n := s.nodes[name]
	defer s.update(now, name)
	if n.repair || n.cordoned {
		delete(s.active, name)
		return nil
	}
	if len(n.conditions) > 0 {
		s.active[name] = true
		return s.gate.SetUnhealthy(now, name)
	}
	delete(s.active, name)
	s.freed = true
	return s.gate.SetHealthy(now, name, n.healthySince)
}

// update puts the node on the waiting list or takes it off.
func (s *simulation) update(now time.Time, name string) {
	if old, ok := s.due[name]; ok {
		i, _ := slices.BinarySearchFunc(s.waiting, old, engine.Compare)
		s.waiting = slices.Delete(s.waiting, i, i+1)
		delete(s.due, name)
	}
	n := s.nodes[name]
	if n.repair || n.cordoned {
		return
	}
	if r, ok, _ := engine.Pick(s.in.Policy.Rules, name, n.conditions, n.lastRepair, now); ok {
		i, _ := slices.BinarySearchFunc(s.waiting, r, engine.Compare)
		s.waiting = slices.Insert(s.waiting, i, r)
		s.due[name], s.fresh[name] = r, true
	}
}

// cordon handles a person who takes a node out of service or puts it back.
func (s *simulation) cordon(now time.Time, name string, on bool) error {
	n := s.nodes[name]
	if n.cordoned == on {
		return nil
	}
	s.count(now, name)
	n.cordoned = on
	if !on {
		n.returned = now
	}
	if n.repair {
		return nil // it is out already, and stays out
	}
	var err error
	if on {
		err = s.gate.MarkOut(now, name)
	} else {
		err = s.gate.Return(now, name)
		s.freed = true
	}
	if err != nil {
		return err
	}
	return s.refresh(now, name)
}

func (s *simulation) giveBack(now time.Time, name string) error {
	n := s.nodes[name]
	n.repair, n.countedTo, n.returned = false, now, now
	for _, key := range s.groups[name] {
		s.out[key]--
	}
	if n.fixes {
		n.healthySince = now
	}
	if n.cordoned {
		return nil
	}
	if err := s.gate.Return(now, name); err != nil {
		return err
	}
	s.freed = true
	return s.refresh(now, name)
}

func (s *simulation) decide(now time.Time) error {
	for _, r := range s.requests() {
		tripped := s.gate.Tripped()
		d, err := s.gate.Ask(now, r.Node)
		if err != nil {
			return err
		}
		if !tripped && s.gate.Tripped() {
			s.res.BreakerTrips = append(s.res.BreakerTrips, now)
			s.freed = true // not really, but the others now wait for the breaker
			if after := s.in.Policy.Breaker.ResetAfter; after > 0 {
				s.push(item{at: now.Add(time.Duration(after)), resetBreaker: true})
			}
		}
		if !d.Allowed {
			if s.held[d.Reason] == nil {
				s.held[d.Reason] = map[string]bool{}
			}
			s.held[d.Reason][r.Node] = true
			continue
		}
		if err := s.remove(now, r); err != nil {
			return err
		}
	}
	if next := s.gate.NextFree(now); len(s.waiting) > 0 && !next.IsZero() && !next.Equal(s.lookAgain) {
		s.lookAgain = next
		s.push(item{at: next})
	}
	return nil
}

// requests lists the nodes to ask for, most urgent first. A node that was held
// stays held until something frees a place, so there is no need to ask again.
func (s *simulation) requests() []engine.Request {
	var out []engine.Request
	if s.freed {
		out = slices.Clone(s.waiting)
	} else {
		for name := range s.fresh {
			if r, ok := s.due[name]; ok {
				out = append(out, r)
			}
		}
		slices.SortFunc(out, engine.Compare)
	}
	s.freed = false
	clear(s.fresh)
	return out
}

func (s *simulation) remove(now time.Time, r engine.Request) error {
	if err := s.gate.Remove(now, r.Node); err != nil {
		return err
	}
	n := s.nodes[r.Node]
	repaired := now.Add(time.Duration(r.Rule.Repair))
	x := Removal{
		Time: now, Node: r.Node, Rule: r.Rule.Name, Check: r.Cond.Check,
		Waited: n.waited(r, now), NodeBroken: r.Cond.Broken,
	}
	for _, c := range n.conditions {
		if c.Broken != nil && *c.Broken {
			x.NodeBroken = c.Broken // any real fault makes the repair a right one
		}
	}
	if back, ok := s.backAlone(n, now, repaired); ok {
		after := Seconds(back.Sub(now))
		x.BackAfter = &after
	}
	if !x.Needed() {
		s.res.NotNeeded++
	}
	s.res.Removals = append(s.res.Removals, x)
	s.count(now, r.Node)
	inWindow := repaired
	if inWindow.After(s.res.To) {
		inWindow = s.res.To
	}
	s.res.InRepair += Seconds(inWindow.Sub(now))
	// A repair cannot fix what is not the fault of the node.
	before := len(n.conditions)
	n.conditions = slices.DeleteFunc(n.conditions, func(c engine.Condition) bool { return !falseAlarm(c.Broken) })
	n.repair, n.lastRepair, n.fixes = true, now, len(n.conditions) < before
	delete(s.active, r.Node)
	s.update(now, r.Node)
	s.countOut(now, r.Node)
	s.push(item{at: repaired, returns: r.Node})
	return nil
}

// count adds the time that the node was sick in service since the last count,
// and notes how long a limit held it. It reports whether a rule wants the node.
func (s *simulation) count(now time.Time, name string) (due bool) {
	n := s.nodes[name]
	since := n.countedTo
	n.countedTo = now
	problems := n.problems()
	if n.repair || n.cordoned || len(problems) == 0 {
		return false
	}
	if first := problems[0].Since; first.After(since) {
		since = first
	}
	s.res.Sick += Seconds(now.Sub(since))
	r, due, _ := engine.Pick(s.in.Policy.Rules, name, problems, n.lastRepair, now)
	if due {
		s.res.LongestWait = max(s.res.LongestWait, n.waited(r, now))
	}
	return due
}

// backAlone looks into the future: when does the node become healthy without
// help? It gives up at the given time, or when a person cordons the node.
func (s *simulation) backAlone(n *nodeState, now, until time.Time) (time.Time, bool) {
	bad := map[string]bool{}
	for _, c := range n.conditions {
		bad[c.Check] = true
	}
	next, _ := slices.BinarySearchFunc(n.history, now, func(e plan.Event, t time.Time) int {
		if e.Time.After(t) {
			return 1
		}
		return -1
	})
	for i := next; i < len(n.history) && !n.history[i].Time.After(until); i++ {
		e := n.history[i]
		switch {
		case e.Check == plan.Cordoned:
			return time.Time{}, false
		case !s.in.Policy.Covers(e.Check): // it can still be the last event of this moment
		case e.Status == "unhealthy":
			bad[e.Check] = true
		default:
			delete(bad, e.Check)
		}
		// One problem can turn into another at the same moment.
		last := i+1 == len(n.history) || !n.history[i+1].Time.Equal(e.Time)
		if last && len(bad) == 0 {
			return e.Time, true
		}
	}
	return time.Time{}, false
}

// countOut counts a node that the policy has just taken out.
func (s *simulation) countOut(now time.Time, node string) {
	for _, key := range s.groups[node] {
		s.out[key]++
		if s.out[key] > s.peaks[key.label].Out {
			s.peaks[key.label] = Peak{Label: key.label, Group: key.value, Out: s.out[key], Size: s.size[key], Time: now}
		}
	}
}

func (s *simulation) finish() {
	r := s.res
	for name := range s.active {
		if s.count(r.To, name) {
			r.Waiting = append(r.Waiting, name)
		}
	}
	r.Lost = r.Sick + r.InRepair
	slices.Sort(r.Waiting)
	slices.Sort(r.UnmatchedChecks)
	for reason, nodes := range s.held {
		r.Held[reason] = len(nodes)
	}
	r.FleetPeak = s.peaks[""]
	r.FleetPeak.Size = r.Nodes
	delete(s.peaks, "")
	for _, p := range s.peaks {
		r.LabelPeaks = append(r.LabelPeaks, p)
	}
	slices.SortFunc(r.LabelPeaks, func(a, b Peak) int { return cmp.Compare(a.Label, b.Label) })
}

// item is something that happens at a known time: a history event, a node that
// returns from repair, a rule that is due, a reset of the breaker, or a moment to
// look at all waiting nodes again.
type item struct {
	at           time.Time
	seq          int
	event        *plan.Event
	returns      string // a node
	due          string // a node
	resetBreaker bool
}

type queue struct {
	items []item
	next  int
}

func (s *simulation) push(it item) {
	it.seq = s.queue.next
	s.queue.next++
	heap.Push(&s.queue, it)
}

func (q *queue) Len() int { return len(q.items) }
func (q *queue) Less(i, j int) bool {
	a, b := q.items[i], q.items[j]
	return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.seq, b.seq)) < 0
}
func (q *queue) Swap(i, j int) { q.items[i], q.items[j] = q.items[j], q.items[i] }
func (q *queue) Push(x any)    { q.items = append(q.items, x.(item)) }
func (q *queue) Pop() any {
	last := len(q.items) - 1
	it := q.items[last]
	q.items = q.items[:last]
	return it
}
