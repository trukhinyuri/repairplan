package prometheus

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

const (
	// window is the number of points in one query. With it, 5000 nodes stay
	// below the 50 million samples that Prometheus allows by default.
	window = 500
	// memory is how long a healthy node may be out of sight. If it comes back
	// with a problem after a longer time, nobody knows when the problem began.
	memory = time.Hour
)

// The queries. %[1]s is for the matchers of the user. "max" and "count by" merge
// the series that a restarted or second kube-state-metrics writes.
const (
	// problems returns only what is bad, so healthy nodes cost nothing. For a
	// type such as Ready or KernelReady, "true" is good. A result without a
	// condition is a cordoned node.
	problems = `max by (node, condition, status) (` +
		`kube_node_status_condition{condition!~".*Ready",status="true"%[1]s} == 1` +
		` or kube_node_status_condition{condition=~".*Ready",status!="true"%[1]s} == 1` +
		` or kube_node_spec_unschedulable{node!=""%[1]s} == 1)`
	// seen tells a healthy node from one without data.
	seen = `count by (node) (kube_node_status_condition{condition="Ready",status="true",node=~%[2]s%[1]s})`
	// nodeCount has no value if one of the two metrics is missing.
	nodeCount = `count(count by (node) (kube_node_status_condition{condition="Ready",status="true"%[1]s})` +
		` and on (node) count by (node) (kube_node_spec_unschedulable{node!=""%[1]s}))`
)

// suffix makes the name that a rule uses, such as Ready=Unknown or GpuXid79.
var suffix = map[string]string{"false": "=False", "unknown": "=Unknown"}

// Stats say how much a history is worth.
type Stats struct {
	Nodes  int           // the most at one moment
	NoData time.Duration // between the first and the last data
	// Unsure counts starts and ends that come right after a time without data.
	Unsure int
	Checks map[string]*Check
}

// Check is what happened to all nodes together.
type Check struct {
	Problems int             // in the history
	Ended    []time.Duration // how long they took, shortest first
	Open     int             // did not end
	Gone     int             // did not end because the node disappeared
	// LeftOut problems were already there when the data of the node began.
	LeftOut int
}

type key struct{ node, check string }

// state is one check on one node. Every time here is a number of steps since
// 1970, because some servers move other times to this grid.
type state struct {
	bad     bool
	since   int
	unknown bool // nobody knows when the problem began
	last    int  // the last point with data
}

type reader struct {
	client   *Client
	match    string
	step     int // seconds
	memory   int
	first    int // of the range
	from, to int // the first and the last point with data
	points   int // how many have data
	states   map[key]*state
	events   []plan.Event
	stats    Stats
}

// History finds the problems and cordons of all nodes. The matchers pick one
// cluster, such as cluster="prod", and can be empty.
func (c *Client) History(start, end time.Time, step time.Duration, match string) (plan.History, *Stats, error) {
	if match != "" {
		match = "," + match
	}
	r := &reader{client: c, match: match, step: int(step.Seconds()), states: map[key]*state{}, stats: Stats{Checks: map[string]*Check{}}}
	r.memory = int(memory.Seconds()) / r.step
	r.first = int(start.Unix()) / r.step
	last := int(end.Unix()) / r.step
	size := window
	for from := r.first; from <= last; {
		to := min(from+size-1, last)
		err := r.read(from, to)
		if no, ok := errors.AsType[*refusal](err); ok && no.tooMuch() && size > 10 {
			size /= 2
			continue
		}
		if err != nil {
			return plan.History{}, nil, err
		}
		from = to + 1
	}
	if r.points == 0 {
		return plan.History{}, nil, errors.New("no data: the server needs kube_node_status_condition and kube_node_spec_unschedulable from kube-state-metrics, check the address, -match and -last")
	}
	r.stats.NoData = r.duration(r.to - r.from + 1 - r.points)
	for k, s := range r.states {
		if s.leftOut(k) {
			continue
		}
		r.check(k).Open++
		if s.last < r.to {
			r.check(k).Gone++
		}
	}
	for _, check := range r.stats.Checks {
		slices.Sort(check.Ended)
	}
	slices.SortFunc(r.events, func(a, b plan.Event) int {
		return cmp.Or(a.Time.Compare(b.Time), cmp.Compare(a.Node, b.Node), cmp.Compare(a.Check, b.Check))
	})
	return plan.History{From: r.time(r.from), To: r.time(r.to), Events: r.events}, &r.stats, nil
}

// read moves all states to the point "to". It changes nothing if a query fails,
// so the caller can try a shorter range.
func (r *reader) read(from, to int) error {
	bad, visible := map[key][]bool{}, map[string][]bool{}
	early := max(from-r.memory, r.first)
	add := func(k key) {
		bad[k], visible[k.node] = make([]bool, to-from+1), make([]bool, to-early+1)
	}
	for k := range r.states {
		add(k)
	}
	err := r.query(fmt.Sprintf(problems, r.match), from, to, func(labels map[string]string, i int, _ float64) {
		k := key{labels["node"], cmp.Or(labels["condition"], plan.Cordoned) + suffix[labels["status"]]}
		if bad[k] == nil {
			add(k)
		}
		bad[k][i-from] = true
	})
	if err != nil {
		return err
	}
	// VictoriaMetrics reads queries of up to 16 KiB. 100 usual names fit.
	for names := range slices.Chunk(slices.Sorted(maps.Keys(visible)), 100) {
		for i, n := range names {
			names[i] = regexp.QuoteMeta(n)
		}
		query := fmt.Sprintf(seen, r.match, strconv.Quote(strings.Join(names, "|")))
		err := r.query(query, early, to, func(labels map[string]string, i int, _ float64) {
			if points := visible[labels["node"]]; points != nil {
				points[i-early] = true
			}
		})
		if err != nil {
			return err
		}
	}
	err = r.query(fmt.Sprintf(nodeCount, r.match), from, to, func(_ map[string]string, i int, nodes float64) {
		if r.points == 0 {
			r.from = i
		}
		r.to = i
		r.points++
		r.stats.Nodes = max(r.stats.Nodes, int(nodes))
	})
	if err != nil {
		return err
	}
	for k, bad := range bad {
		s, visible := r.states[k], visible[k.node]
		if s == nil {
			s = &state{last: from - r.memory - 1}
			for i := early; i < from; i++ {
				if visible[i-early] {
					s.last = i
				}
			}
		}
		for i := from; i <= to; i++ {
			// A point without data changes nothing: the node may be gone, or
			// nobody was watching.
			if bad[i-from] || visible[i-early] {
				r.move(k, s, i, bad[i-from])
			}
		}
		if s.bad {
			r.states[k] = s
		} else {
			delete(r.states, k)
		}
	}
	return nil
}

func (r *reader) move(k key, s *state, i int, bad bool) {
	gap := i - s.last
	s.last = i
	if bad == s.bad {
		return
	}
	s.bad = bad
	if bad {
		s.since, s.unknown = i, gap > r.memory
	}
	check := r.check(k)
	if s.leftOut(k) {
		if bad {
			check.LeftOut++
		}
		return
	}
	status := "healthy"
	if bad {
		status = "unhealthy"
		check.Problems++
	} else if !s.unknown {
		check.Ended = append(check.Ended, r.duration(i-s.since))
	}
	if gap > 1 && !s.unknown {
		r.stats.Unsure++
	}
	r.events = append(r.events, plan.Event{Time: r.time(i), Node: k.node, Check: k.check, Status: status})
}

// leftOut is true for a problem without a known start. Many of them would seem
// to start together when the data begins, and trip the breaker of the replay. A
// cordon does not, and the limits must know about it.
func (s *state) leftOut(k key) bool { return s.unknown && k.check != plan.Cordoned }

func (r *reader) check(k key) *Check {
	if r.stats.Checks[k.check] == nil {
		r.stats.Checks[k.check] = &Check{}
	}
	return r.stats.Checks[k.check]
}

func (r *reader) duration(points int) time.Duration {
	return time.Duration(points*r.step) * time.Second
}

func (r *reader) time(i int) time.Time { return time.Unix(int64(i*r.step), 0).UTC() }

func (r *reader) query(query string, from, to int, each func(labels map[string]string, i int, value float64)) error {
	result, err := r.client.queryRange(query, from*r.step, to*r.step, r.step)
	if err != nil {
		return err
	}
	for _, s := range result {
		for _, v := range s.Values {
			i := int(v.time) / r.step
			if float64(i*r.step) != v.time || i < from || i > to {
				return fmt.Errorf("the server returned a sample for time %.3f, which was not requested", v.time)
			}
			each(s.Metric, i, v.value)
		}
	}
	return nil
}
