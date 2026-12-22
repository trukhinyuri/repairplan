package prometheus

import (
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

var openMetrics = flag.String("openmetrics", "", "write the known cluster to this file, for hack/prometheus.sh")

func read(t *testing.T, c *cluster, start, end int) (plan.History, *Stats) {
	t.Helper()
	// The same server also knows another cluster.
	c.nodes = append(c.nodes, node{name: "other", bad: map[string][]span{"GpuXid79": {{start + 3600, end}}}})
	server := httptest.NewServer(c)
	defer server.Close()
	client, err := NewClient(server.URL, http.Header{}, "")
	if err != nil {
		t.Fatal(err)
	}
	h, stats, err := client.History(time.Unix(int64(start), 0), time.Unix(int64(end), 0), time.Minute, `node!="other"`)
	if err != nil {
		t.Fatal(err)
	}
	return h, stats
}

// known is six hours of a small cluster. testdata/known.jsonl was written by
// hand from this list. The data comes from a file, so an old value lives on for
// five minutes when the data stops: here until 06:04.
func known() *cluster {
	day := int(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	at := func(from, to string) []span {
		clock := func(s string) int {
			var h, m int
			fmt.Sscanf(s, "%d:%d", &h, &m)
			return day + h*3600 + m*60
		}
		return []span{{clock(from), clock(to)}}
	}
	return &cluster{
		start: day, end: day + 6*3600, every: 60, backfill: true,
		down: at("04:10", "04:40"),
		nodes: []node{
			{name: "blip.example", bad: map[string][]span{"Ready=Unknown": at("01:10", "01:20")}},
			{name: "changes", bad: map[string][]span{"Ready=False": at("02:00", "02:05"), "Ready=Unknown": at("02:05", "02:30")}},
			{name: "maintenance", bad: map[string][]span{"Cordoned": at("03:00", "04:00"), "Ready=Unknown": at("03:10", "03:30")}},
			{name: "old-problem", bad: map[string][]span{"GpuXid79": append(at("00:00", "01:00"), at("02:00", "02:10")...)}},
			{name: "old-cordon", bad: map[string][]span{"Cordoned": at("00:00", "00:30")}},
			{name: "in-the-gap", bad: map[string][]span{"GpuXid79": at("04:20", "04:50")}},
			{name: "still-bad", bad: map[string][]span{"KernelReady=False": at("05:00", "07:00")}},
			{name: "gone", bad: map[string][]span{"Ready=Unknown": at("05:10", "07:00")}, away: at("05:20", "07:00")},
			{name: "fine"},
		},
	}
}

func TestKnownCluster(t *testing.T) {
	c := known()
	if *openMetrics != "" {
		f, err := os.Create(*openMetrics)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := c.writeOpenMetrics(f); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/known.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	h, stats := read(t, c, c.start-3*24*3600, c.end+24*3600)
	var got bytes.Buffer
	if err := h.Write(&got); err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Errorf("got\n%swant\n%s", &got, want)
	}
	// Old values fill the first four minutes of the gap.
	if stats.Nodes != 9 || stats.NoData != 26*time.Minute || stats.Unsure != 1 {
		t.Errorf("wrong numbers: %+v", stats)
	}
	if x := stats.Checks["GpuXid79"]; x.Problems != 2 || x.LeftOut != 1 || x.Open != 0 || !slices.Equal(x.Ended, []time.Duration{10 * time.Minute, 10 * time.Minute}) {
		t.Errorf("GpuXid79: %+v", x)
	}
	// Nobody knows how long the old cordon took, and KernelReady=True is no problem.
	if x := stats.Checks["Cordoned"]; !slices.Equal(x.Ended, []time.Duration{time.Hour}) || len(stats.Checks) != 5 {
		t.Errorf("Cordoned: %+v, all checks: %v", x, stats.Checks)
	}
	if x := stats.Checks["Ready=Unknown"]; x.Problems != 4 || x.Open != 1 || x.Gone != 1 {
		t.Errorf("Ready=Unknown: %+v", x)
	}
}

// TestRandomClusters compares the history with the truth. The rules are written
// here in another way: a change shows at the first point that sees a sample
// taken after it.
func TestRandomClusters(t *testing.T) {
	const minute, hour = 60, 3600
	start, end := 1_000_000*minute, 1_000_000*minute+30*hour
	problems := 0
	for seed := range uint64(12) {
		r := rand.New(rand.NewPCG(seed, 0))
		spans := func(first, pause, length int) (out []span) {
			for t := start + r.IntN(first); t < end; {
				s := span{t, t + 1 + r.IntN(length)}
				out = append(out, s)
				t = s.to + 1 + r.IntN(pause)
			}
			return out
		}
		c := &cluster{start: start - 2*hour, end: end, every: 30, offset: r.IntN(30), refuse: 40 * r.IntN(3)}
		if seed%2 == 0 {
			c.start = start + r.IntN(5*hour) // less data than asked for
			c.down = spans(20*hour, 20*hour, 3*hour)
		}
		for i := range 4 {
			n := node{name: fmt.Sprintf("n%d.example", i), bad: map[string][]span{
				"Ready=Unknown": spans(5*hour, 5*hour, hour), "GpuXid79": spans(5*hour, 5*hour, 6*hour), "Cordoned": spans(9*hour, 9*hour, 3*hour),
			}}
			if seed%3 == 0 {
				n.away = spans(20*hour, 20*hour, 3*hour)
			}
			c.nodes = append(c.nodes, n)
		}
		var want []plan.Event
		for _, n := range c.nodes {
			visible := func(t int) bool { _, ok := c.scrape(n, t); return ok }
			shows := func(change int) int {
				for t := start; t <= end; t += minute {
					if s, ok := c.scrape(n, t); ok && s >= change {
						return t
					}
				}
				return end + minute
			}
			for check, spans := range n.bad {
				var seen []span
				for _, s := range spans {
					s = span{shows(s.from), shows(s.to)}
					if s.from == s.to {
						continue // too short, or in a gap
					}
					if last := len(seen) - 1; last >= 0 && seen[last].to == s.from {
						seen[last].to = s.to // looks like one long problem
					} else {
						seen = append(seen, s)
					}
				}
				for _, s := range seen {
					known := check == plan.Cordoned
					for t := max(start, s.from-hour); t < s.from; t += minute {
						known = known || visible(t)
					}
					if !known {
						continue
					}
					problems++
					want = append(want, plan.Event{Time: time.Unix(int64(s.from), 0).UTC(), Node: n.name, Check: check, Status: "unhealthy"})
					if s.to <= end {
						want = append(want, plan.Event{Time: time.Unix(int64(s.to), 0).UTC(), Node: n.name, Check: check, Status: "healthy"})
					}
				}
			}
		}
		slices.SortFunc(want, func(a, b plan.Event) int {
			return cmp.Or(a.Time.Compare(b.Time), cmp.Compare(a.Node, b.Node), cmp.Compare(a.Check, b.Check))
		})
		var points []int // with data
		for t := start; t <= end; t += minute {
			if slices.ContainsFunc(c.nodes, func(n node) bool { _, ok := c.scrape(n, t); return ok }) {
				points = append(points, t)
			}
		}
		got, _ := read(t, c, start, end)
		if from, to := int(got.From.Unix()), int(got.To.Unix()); from != points[0] || to != points[len(points)-1] {
			t.Fatalf("seed %d: from %d to %d, want %d to %d", seed, from, to, points[0], points[len(points)-1])
		}
		if !slices.Equal(got.Events, want) {
			t.Fatalf("seed %d: got\n%v\nwant\n%v", seed, got.Events, want)
		}
	}
	t.Logf("%d problems compared", problems)
}

func TestAnswersThatMustFail(t *testing.T) {
	for name, c := range map[string]struct {
		code       int
		body, want string
	}{
		"login page":  {200, "<html>login</html>", "check the address"},
		"no login":    {401, "Unauthorized", "answered 401"},
		"overloaded":  {503, "", "answered 503"},
		"cut off":     {200, `{"status":"success","data":{"result":[{"metric":{"node":"a"},"values":[[60,"1"]`, "cut off"},
		"bad query":   {400, `{"status":"error","errorType":"bad_data","error":"parse error"}`, "parse error"},
		"other times": {200, `{"status":"success","data":{"result":[{"metric":{"node":"a"},"values":[[61.5,"1"]]}]}}`, "61.5"},
		"partial":     {200, `{"status":"success","data":{"result":[]},"warnings":["store x is down"]}`, "store x is down"},
		"no metrics":  {200, `{"status":"success","data":{"result":[]}}`, "kube-state-metrics"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.code)
			w.Write([]byte(c.body))
		}))
		client, err := NewClient(server.URL, http.Header{}, "")
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = client.History(time.Unix(60, 0), time.Unix(6000, 0), time.Minute, "")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", name, err, c.want)
		}
		server.Close()
	}
}

func TestClosedIdleConnection(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key, ok := r.Header["Idempotency-Key"]; ok {
			t.Errorf("sent an empty key: %q", key)
		}
		if requests++; requests == 2 {
			// What the client sees when its question crosses the end of the connection.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		if r.FormValue("query") != "up" {
			t.Errorf("request %d lost its query", requests)
		}
		io.WriteString(w, `{"status":"success","data":{"result":[]}}`)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, http.Header{}, "")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := client.queryRange("up", 0, 60, 60); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 3 {
		t.Errorf("%d requests, want 3", requests)
	}
}

func TestTokenStaysWithTheServer(t *testing.T) {
	stranger := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the request followed the redirect")
	}))
	defer stranger.Close()
	var token, tenant string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, tenant = r.Header.Get("Authorization"), r.Header.Get("X-Scope-OrgID")
		http.Redirect(w, r, stranger.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, http.Header{"X-Scope-Orgid": {"team"}}, "Bearer secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.History(time.Unix(60, 0), time.Unix(6000, 0), time.Minute, ""); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("error %v", err)
	}
	if token != "Bearer secret" || tenant != "team" {
		t.Errorf("the server got %q and %q", token, tenant)
	}

	for address, ok := range map[string]bool{
		"https://prometheus.example":     true,
		"http://127.0.0.1:9090":          true,
		"http://[::1]:9090/prometheus":   true,
		"http://prometheus.example":      false,
		"http://localhost.example":       false,
		"https://me:secret@prom.example": false,
		"localhost:9090":                 false,
	} {
		_, err := NewClient(address, http.Header{}, "Bearer secret")
		if (err == nil) != ok || err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: error %v", address, err)
		}
	}
}
