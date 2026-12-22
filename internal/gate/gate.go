// Package gate decides whether one more node may be taken out of service now.
//
// It is the only place that knows about safety limits. It has no clock and no
// I/O: the caller passes the time in, so the same code can run in a replay or
// in a live controller.
package gate

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Amount is a number of nodes ("3") or a share of a group ("5%").
type Amount struct {
	N       int
	Percent bool
	// Up rounds a percentage up. Some controllers do that.
	Up bool
}

// ParseAmount reads "3" or "5%".
func ParseAmount(s string) (Amount, error) {
	digits, percent := strings.CutSuffix(strings.TrimSpace(s), "%")
	n, err := strconv.Atoi(digits)
	if err != nil {
		return Amount{}, fmt.Errorf("%q is not a whole number or a whole percentage", s)
	}
	if n < 0 || (percent && n > 100) {
		return Amount{}, fmt.Errorf("%q is out of range", s)
	}
	return Amount{N: n, Percent: percent}, nil
}

// Of returns the number of nodes this amount means in a group of the given
// size. It rounds down unless told otherwise, so a limit never allows more than
// it says.
func (a Amount) Of(size int) int {
	switch {
	case !a.Percent:
		return a.N
	case a.Up:
		return (size*a.N + 99) / 100
	default:
		return size * a.N / 100
	}
}

func (a Amount) String() string {
	if a.Percent {
		return strconv.Itoa(a.N) + "%"
	}
	return strconv.Itoa(a.N)
}

// Node is a server and the groups it belongs to, for example rack or job.
type Node struct {
	Name   string
	Labels map[string]string
}

// Limit caps how many nodes of one group may be unavailable at the same time.
type Limit struct {
	// Label selects the grouping. Empty means the whole fleet is one group.
	// Nodes without the label are a group too, so a missing label makes the
	// limit stricter and never switches it off.
	Label string
	Max   Amount
	// CountUnhealthy also counts nodes that are in service but report a
	// problem. A rack that fails all at once then blocks its own repair.
	CountUnhealthy bool
	// HealthyFor keeps counting a node until it has been healthy for this
	// long. The last nodes to come back after an outage then do not look like
	// single failures. It needs CountUnhealthy.
	HealthyFor time.Duration
}

// Breaker stops all removals after too many of them in a short time. It stays
// open until a person looks at it.
type Breaker struct {
	Max    Amount
	Window time.Duration
}

// Config is the full set of safety limits. Breaker is optional.
type Config struct {
	Limits  []Limit
	Breaker *Breaker
}

// Decision is the answer for one node. Reason is empty if Allowed is true.
type Decision struct {
	Allowed bool
	Reason  string
}

// ErrUnknownNode means the node is not part of the fleet.
var ErrUnknownNode = errors.New("unknown node")

type status struct {
	unhealthy    bool
	out          bool
	healthySince time.Time // zero if the node never had a problem
	limits       []place   // same order as Config.Limits
}

// place is the group of a node under one limit.
type place struct {
	*usage
	counted bool // the node uses up the limit
}

type usage struct{ size, taken int }

// Gate tracks which nodes are unavailable and applies the limits. Calls must
// come in order of time.
type Gate struct {
	cfg      Config
	nodes    map[string]*status
	limits   []limitState // same order as cfg.Limits
	removals []time.Time  // recent removals, oldest first
	tripped  bool
}

// limitState lists the nodes that will stop using up a limit.
type limitState struct {
	settling []recovery // oldest first
}

type recovery struct {
	node  *status
	since time.Time
}

// New builds a gate for a fleet in which every node is healthy and in service.
func New(cfg Config, nodes []Node) (*Gate, error) {
	g := &Gate{
		cfg:    cfg,
		nodes:  make(map[string]*status, len(nodes)),
		limits: make([]limitState, len(cfg.Limits)),
	}
	groups := make([]map[string]*usage, len(cfg.Limits))
	for i := range cfg.Limits {
		groups[i] = map[string]*usage{}
	}
	for _, n := range nodes {
		if _, ok := g.nodes[n.Name]; ok {
			return nil, fmt.Errorf("node %q is listed twice", n.Name)
		}
		s := &status{}
		g.nodes[n.Name] = s
		for i, l := range cfg.Limits {
			value := n.Labels[l.Label]
			if groups[i][value] == nil {
				groups[i][value] = &usage{}
			}
			groups[i][value].size++
			s.limits = append(s.limits, place{usage: groups[i][value]})
		}
	}
	return g, nil
}

// Ask says whether the node may be removed at the given time. The answer does
// not remove it. Ask can trip the breaker.
func (g *Gate) Ask(now time.Time, name string) (Decision, error) {
	s, err := g.find(name)
	if err != nil {
		return Decision{}, err
	}
	if s.out {
		return deny("already out of service"), nil
	}
	if g.Tripped() {
		return deny("breaker"), nil
	}
	for i, l := range g.cfg.Limits {
		if !g.fits(now, i, s) {
			return deny(limitName(l)), nil
		}
	}
	if b := g.cfg.Breaker; b != nil {
		g.forgetBefore(now.Add(-b.Window))
		if len(g.removals)+1 > b.Max.Of(len(g.nodes)) {
			g.tripped = true
			return deny("breaker"), nil
		}
	}
	return Decision{Allowed: true}, nil
}

// fits reports whether removing s keeps its group within limit i.
func (g *Gate) fits(now time.Time, i int, s *status) bool {
	g.settle(now, i)
	p := s.limits[i]
	unavailable := p.taken
	if !p.counted {
		unavailable++ // the node itself
	}
	return unavailable <= g.cfg.Limits[i].Max.Of(p.size)
}

// Remove records that the node left service at the given time.
func (g *Gate) Remove(now time.Time, name string) error {
	if err := g.MarkOut(now, name); err != nil {
		return err
	}
	g.RecordRemoval(now)
	return nil
}

// MarkOut records that the node is out of service, but does not count it as a
// removal. Use it for nodes that somebody else took out.
func (g *Gate) MarkOut(now time.Time, name string) error {
	s, err := g.find(name)
	if err != nil {
		return err
	}
	if s.out {
		return fmt.Errorf("node %s is already out of service", name)
	}
	s.out = true
	g.recount(now, s)
	return nil
}

// RecordRemoval tells the breaker about a removal.
func (g *Gate) RecordRemoval(t time.Time) {
	if g.cfg.Breaker != nil {
		g.removals = append(g.removals, t)
	}
}

// Return records that the node is back in service. Call SetHealthy or
// SetUnhealthy next to say how it feels.
func (g *Gate) Return(now time.Time, name string) error {
	s, err := g.find(name)
	if err != nil {
		return err
	}
	if !s.out {
		return fmt.Errorf("node %s is not out of service", name)
	}
	s.out = false
	g.recount(now, s)
	return nil
}

// SetUnhealthy records that an in-service node reports a problem.
func (g *Gate) SetUnhealthy(now time.Time, name string) error {
	s, err := g.find(name)
	if err != nil {
		return err
	}
	s.unhealthy = true
	g.recount(now, s)
	return nil
}

// SetHealthy records that the node has had no problem since the given time.
func (g *Gate) SetHealthy(now time.Time, name string, since time.Time) error {
	s, err := g.find(name)
	if err != nil {
		return err
	}
	s.unhealthy, s.healthySince = false, since
	g.recount(now, s)
	for i, l := range g.cfg.Limits {
		if l.HealthyFor > 0 {
			queue := g.limits[i].settling
			at, _ := slices.BinarySearchFunc(queue, since, func(r recovery, t time.Time) int { return r.since.Compare(t) })
			g.limits[i].settling = slices.Insert(queue, at, recovery{s, since})
		}
	}
	return nil
}

// recount decides for each limit whether the node uses it up.
func (g *Gate) recount(now time.Time, s *status) {
	for i, l := range g.cfg.Limits {
		settling := now.Before(s.healthySince.Add(l.HealthyFor))
		counted := s.out || l.CountUnhealthy && (s.unhealthy || settling)
		p := &s.limits[i]
		switch {
		case counted && !p.counted:
			p.taken++
		case !counted && p.counted:
			p.taken--
		}
		p.counted = counted
	}
}

// settle frees the places of nodes that have now been healthy for long enough.
func (g *Gate) settle(now time.Time, i int) {
	state, wait := &g.limits[i], g.cfg.Limits[i].HealthyFor
	for len(state.settling) > 0 && !now.Before(state.settling[0].since.Add(wait)) {
		g.recount(now, state.settling[0].node)
		state.settling = state.settling[1:]
	}
}

// NextFree returns the moment when the next recovered node stops counting. A
// node that was held may be allowed then. Zero means there is no such moment.
func (g *Gate) NextFree(now time.Time) time.Time {
	var next time.Time
	for i, l := range g.cfg.Limits {
		g.settle(now, i)
		if len(g.limits[i].settling) == 0 {
			continue
		}
		if t := g.limits[i].settling[0].since.Add(l.HealthyFor); next.IsZero() || t.Before(next) {
			next = t
		}
	}
	return next
}

func (g *Gate) find(name string) (*status, error) {
	s, ok := g.nodes[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownNode, name)
	}
	return s, nil
}

// Tripped reports whether the breaker has stopped all removals.
func (g *Gate) Tripped() bool { return g.tripped }

// Reset is what a person does after looking at the cause of a trip. The
// breaker starts to count again from zero.
func (g *Gate) Reset() { g.tripped, g.removals = false, nil }

func (g *Gate) forgetBefore(t time.Time) {
	i := 0
	for i < len(g.removals) && !g.removals[i].After(t) {
		i++
	}
	g.removals = g.removals[i:]
}

func limitName(l Limit) string {
	if l.Label == "" {
		return "fleet limit"
	}
	return l.Label + " limit"
}

func deny(reason string) Decision { return Decision{Reason: reason} }
