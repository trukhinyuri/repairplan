package prometheus

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// cluster is a known truth, and a server that answers questions about it. It
// follows the rules in the source of Prometheus: a query takes the newest sample
// of the last five minutes, and a scrape that misses a series ends it at once.
// It is not Prometheus: hack/prometheus.sh asks a real one.
type cluster struct {
	nodes  []node
	start  int // of the data, in Unix seconds, like all times here
	end    int
	every  int    // seconds between two scrapes
	offset int    // of the scrapes
	down   []span // no Prometheus, so old values live on for five minutes
	// backfill is for data from promtool, which cannot end a series at once.
	backfill bool
	// refuse is the number of points that is too much. Only the last question
	// about a range is refused, when the reader has the other answers already.
	refuse int
}

type node struct {
	name string
	bad  map[string][]span
	away []span // no node object, or no kube-state-metrics
}

// span does not include its last second.
type span struct{ from, to int }

func in(spans []span, t int) bool {
	for _, s := range spans {
		if s.from <= t && t < s.to {
			return true
		}
	}
	return false
}

// scrape finds the time of the sample that a query for t sees.
func (c *cluster) scrape(n node, t int) (int, bool) {
	for s := t - (t-c.offset)%c.every; s > t-300 && s >= c.start; s -= c.every {
		switch {
		case s > c.end || in(c.down, s) || c.backfill && in(n.away, s):
		default:
			return s, !in(n.away, s)
		}
	}
	return 0, false
}

type metric struct {
	labels map[string]string
	value  int
}

// metrics is what kube-state-metrics says about a node.
func (n node) metrics(t int) []metric {
	is := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	out := []metric{{map[string]string{"__name__": "kube_node_spec_unschedulable", "node": n.name}, is(in(n.bad["Cordoned"], t))}}
	for _, condition := range []string{"Ready", "KernelReady", "GpuXid79"} {
		status := "false"
		if strings.HasSuffix(condition, "Ready") {
			status = "true"
		}
		for check, spans := range n.bad {
			if name, bad, _ := strings.Cut(check, "="); name == condition && in(spans, t) {
				status = strings.ToLower(bad)
				if bad == "" {
					status = "true"
				}
			}
		}
		for _, s := range []string{"true", "false", "unknown"} {
			out = append(out, metric{map[string]string{"__name__": "kube_node_status_condition", "node": n.name, "condition": condition, "status": s}, is(s == status)})
		}
	}
	return out
}

var (
	selector = regexp.MustCompile(`(kube_\w+)\{(.*?)\}( == 1)?`)
	matcher  = regexp.MustCompile(`(\w+)(=~|!~|!=|=)("(?:[^"\\]|\\.)*")`)
)

// choose returns a function for every selector of the query. It says whether
// the selector finds the metric.
func choose(query string) (out []func(metric) bool) {
	for _, sel := range selector.FindAllStringSubmatch(query, -1) {
		tests := []func(metric) bool{func(m metric) bool {
			return m.labels["__name__"] == sel[1] && (sel[3] == "" || m.value == 1)
		}}
		for _, m := range matcher.FindAllStringSubmatch(sel[2], -1) {
			value, err := strconv.Unquote(m[3])
			if err != nil {
				panic(err)
			}
			if !strings.Contains(m[2], "~") {
				value = regexp.QuoteMeta(value)
			}
			re := regexp.MustCompile("^(?:" + value + ")$")
			tests = append(tests, func(x metric) bool { return re.MatchString(x.labels[m[1]]) != strings.HasPrefix(m[2], "!") })
		}
		out = append(out, func(x metric) bool {
			for _, ok := range tests {
				if !ok(x) {
					return false
				}
			}
			return true
		})
	}
	return out
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	number := func(name string) int { n, _ := strconv.Atoi(r.FormValue(name)); return n }
	start, end, step, query := number("start"), number("end"), number("step"), r.FormValue("query")
	if c.refuse > 0 && (end-start)/step >= c.refuse && strings.HasPrefix(query, "count(count") {
		w.WriteHeader(http.StatusUnprocessableEntity)
		io.WriteString(w, `{"status":"error","errorType":"execution","error":"query processing would load too many samples into memory in query execution"}`)
		return
	}
	found := map[string][][2]any{}
	add := func(labels string, t, value int) {
		found[labels] = append(found[labels], [2]any{t, strconv.Itoa(value)})
	}
	selectors := choose(query)
	for t := start; t <= end; t += step {
		both := 0
		for _, n := range c.nodes {
			s, ok := c.scrape(n, t)
			if !ok {
				continue
			}
			hits := make([]int, len(selectors))
			for _, m := range n.metrics(s) {
				for i, finds := range selectors {
					if !finds(m) {
						continue
					}
					hits[i]++
					switch {
					case strings.HasPrefix(query, "max by (node, condition, status) ("):
						add(fmt.Sprintf(`{"node":%q,"condition":%q,"status":%q}`, n.name, m.labels["condition"], m.labels["status"]), t, m.value)
					case strings.HasPrefix(query, "count by (node) ("):
						add(fmt.Sprintf(`{"node":%q}`, n.name), t, 1)
					}
				}
			}
			if len(hits) == 2 && hits[0] > 0 && hits[1] > 0 {
				both++
			}
		}
		if strings.HasPrefix(query, "count(count by (node) (") && both > 0 {
			add("{}", t, both)
		}
	}
	type series struct {
		Metric json.RawMessage `json:"metric"`
		Values [][2]any        `json:"values"`
	}
	result := []series{}
	for labels, values := range found {
		result = append(result, series{json.RawMessage(labels), values})
	}
	json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": result}})
}

// writeOpenMetrics writes the samples for "promtool tsdb create-blocks-from".
// A new kube-state-metrics pod starts in the middle.
func (c *cluster) writeOpenMetrics(w io.Writer) error {
	samples := map[string][]string{}
	for t := c.start + c.offset; t <= c.end; t += c.every {
		pod := "a"
		if t >= (c.start+c.end)/2 {
			pod = "b"
		}
		for _, n := range c.nodes {
			if in(c.down, t) || in(n.away, t) {
				continue
			}
			for _, m := range n.metrics(t) {
				labels := fmt.Sprintf("node=%q,pod=%q", n.name, pod)
				if m.labels["condition"] != "" {
					labels += fmt.Sprintf(",condition=%q,status=%q", m.labels["condition"], m.labels["status"])
				}
				name := m.labels["__name__"]
				samples[name] = append(samples[name], fmt.Sprintf("%s{%s} %d %d\n", name, labels, m.value, t))
			}
		}
	}
	for name, lines := range samples {
		if _, err := fmt.Fprintf(w, "# TYPE %s gauge\n%s", name, strings.Join(lines, "")); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "# EOF\n")
	return err
}
