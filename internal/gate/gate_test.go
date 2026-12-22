package gate

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// fleet returns n nodes, perRack in each rack. Names are n0, n1, ...
func fleet(n, perRack int) []Node {
	nodes := make([]Node, n)
	for i := range nodes {
		nodes[i] = Node{Name: fmt.Sprintf("n%d", i), Labels: map[string]string{"rack": fmt.Sprintf("r%d", i/perRack)}}
	}
	return nodes
}

func newGate(t *testing.T, cfg Config, nodes []Node) *Gate {
	t.Helper()
	g, err := New(cfg, nodes)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func ask(t *testing.T, g *Gate, at time.Time, name string) Decision {
	t.Helper()
	d, err := g.Ask(at, name)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// repair asks for each node in turn, removes it if allowed, and returns how
// many were removed.
func repair(t *testing.T, g *Gate, at time.Time, names ...string) int {
	t.Helper()
	removed := 0
	for _, name := range names {
		if !ask(t, g, at, name).Allowed {
			continue
		}
		if err := g.Remove(at, name); err != nil {
			t.Fatal(err)
		}
		removed++
	}
	return removed
}

func TestParseAmount(t *testing.T) {
	for in, want := range map[string]Amount{"0": {}, "3": {N: 3}, " 5% ": {N: 5, Percent: true}, "100%": {N: 100, Percent: true}} {
		if got, err := ParseAmount(in); err != nil || got != want {
			t.Errorf("ParseAmount(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "%", "-1", "101%", "2.5%", "five"} {
		if got, err := ParseAmount(in); err == nil {
			t.Errorf("ParseAmount(%q) = %v, want an error", in, got)
		}
	}
}

func TestPercentageRoundsDown(t *testing.T) {
	for _, c := range []struct{ percent, size, want int }{{5, 100, 5}, {5, 39, 1}, {5, 19, 0}, {100, 7, 7}, {0, 50, 0}} {
		if got := (Amount{N: c.percent, Percent: true}).Of(c.size); got != c.want {
			t.Errorf("%d%% of %d = %d, want %d", c.percent, c.size, got, c.want)
		}
	}
}

func TestLimits(t *testing.T) {
	all := []string{"n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7"} // two racks of four
	for _, c := range []struct {
		name   string
		limits []Limit
		want   int
	}{
		{"no limits", nil, 8},
		{"fleet count", []Limit{{Max: Amount{N: 3}}}, 3},
		{"fleet percent", []Limit{{Max: Amount{N: 25, Percent: true}}}, 2},
		{"one per rack", []Limit{{Label: "rack", Max: Amount{N: 1}}}, 2},
		{"both apply", []Limit{{Label: "rack", Max: Amount{N: 2}}, {Max: Amount{N: 3}}}, 3},
		{"zero", []Limit{{Max: Amount{}}}, 0},
		{"nodes without the label share one limit", []Limit{{Label: "power", Max: Amount{N: 2}}}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := repair(t, newGate(t, Config{Limits: c.limits}, fleet(8, 4)), t0, all...); got != c.want {
				t.Errorf("removed %d nodes, want %d", got, c.want)
			}
		})
	}
}

func TestReturnedNodeFreesItsPlace(t *testing.T) {
	g := newGate(t, Config{Limits: []Limit{{Max: Amount{N: 1}}}}, fleet(2, 2))
	if repair(t, g, t0, "n0", "n1") != 1 {
		t.Fatal("want exactly one node removed")
	}
	if err := g.Return(t0, "n0"); err != nil {
		t.Fatal(err)
	}
	if !ask(t, g, t0, "n1").Allowed {
		t.Error("n1 must be allowed after n0 came back")
	}
}

func TestCountUnhealthyBlocksARackThatFailsAsAWhole(t *testing.T) {
	limit := Limit{Label: "rack", Max: Amount{N: 2}, CountUnhealthy: true}
	g := newGate(t, Config{Limits: []Limit{limit}}, fleet(8, 4))
	for _, n := range []string{"n0", "n1", "n2", "n4"} {
		if err := g.SetUnhealthy(t0, n); err != nil {
			t.Fatal(err)
		}
	}
	if d := ask(t, g, t0, "n0"); d.Allowed || d.Reason != "rack limit" {
		t.Errorf("three sick nodes in one rack: got %+v, want the rack limit", d)
	}
	if !ask(t, g, t0, "n4").Allowed {
		t.Error("one sick node in the other rack must be allowed")
	}
	if err := g.SetHealthy(t0, "n2", t0); err != nil {
		t.Fatal(err)
	}
	if !ask(t, g, t0, "n0").Allowed {
		t.Error("two sick nodes fit a limit of two; the node itself must not count twice")
	}
}

func TestBreaker(t *testing.T) {
	cfg := Config{Breaker: &Breaker{Max: Amount{N: 2}, Window: 10 * time.Minute}}

	t.Run("trips and stays tripped", func(t *testing.T) {
		g := newGate(t, cfg, fleet(5, 5))
		if got := repair(t, g, t0, "n0", "n1", "n2"); got != 2 {
			t.Fatalf("removed %d, want 2", got)
		}
		if !g.Tripped() || ask(t, g, t0.Add(24*time.Hour), "n3").Allowed {
			t.Error("the breaker must trip and must not reset itself")
		}
		g.Reset()
		if got := repair(t, g, t0, "n2", "n3", "n4"); got != 2 {
			t.Errorf("removed %d after a reset, want 2: the count starts again", got)
		}
	})
	t.Run("slow removals do not trip it", func(t *testing.T) {
		g := newGate(t, cfg, fleet(5, 5))
		for i := range 5 {
			if repair(t, g, t0.Add(time.Duration(i)*5*time.Minute), fmt.Sprintf("n%d", i)) != 1 {
				t.Fatalf("node %d was not removed", i)
			}
		}
	})
	t.Run("a removal held by a limit does not trip it", func(t *testing.T) {
		c := cfg
		c.Limits = []Limit{{Max: Amount{N: 2}}}
		g := newGate(t, c, fleet(5, 5))
		repair(t, g, t0, "n0", "n1", "n2", "n3")
		if g.Tripped() {
			t.Error("the limit stopped the removals first, so the breaker must stay closed")
		}
	})
}

func TestMisuseIsAnError(t *testing.T) {
	g := newGate(t, Config{}, fleet(1, 1))
	if _, err := g.Ask(t0, "ghost"); !errors.Is(err, ErrUnknownNode) {
		t.Errorf("Ask: %v", err)
	}
	if err := g.Remove(t0, "ghost"); !errors.Is(err, ErrUnknownNode) {
		t.Errorf("Remove: %v", err)
	}
	if err := g.SetUnhealthy(t0, "ghost"); !errors.Is(err, ErrUnknownNode) {
		t.Errorf("SetUnhealthy: %v", err)
	}
	if err := g.SetHealthy(t0, "ghost", t0); !errors.Is(err, ErrUnknownNode) {
		t.Errorf("SetHealthy: %v", err)
	}
	if err := g.Return(t0, "n0"); err == nil {
		t.Error("Return of a node in service must fail")
	}
	if repair(t, g, t0, "n0") != 1 || g.Remove(t0, "n0") == nil {
		t.Error("a second Remove must fail")
	}
	if ask(t, g, t0, "n0").Allowed {
		t.Error("a node that is already out must not be allowed")
	}
	if _, err := New(Config{}, []Node{{Name: "a"}, {Name: "a"}}); err == nil {
		t.Error("duplicate nodes must be rejected")
	}
}

func TestHealthyForKeepsCounting(t *testing.T) {
	limit := Limit{Label: "rack", Max: Amount{N: 1}, CountUnhealthy: true, HealthyFor: 10 * time.Minute}
	setup := func(t *testing.T) *Gate {
		g := newGate(t, Config{Limits: []Limit{limit}}, fleet(8, 4))
		for _, n := range []string{"n0", "n1"} {
			if err := g.SetUnhealthy(t0, n); err != nil {
				t.Fatal(err)
			}
		}
		return g
	}
	at := func(minutes int) time.Time { return t0.Add(time.Duration(minutes) * time.Minute) }
	healthy := func(t *testing.T, g *Gate, minute int, node string) {
		t.Helper()
		if err := g.SetHealthy(at(minute), node, at(minute)); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("the last sick node waits", func(t *testing.T) {
		g := setup(t)
		healthy(t, g, 1, "n1")
		if d := ask(t, g, at(10), "n0"); d.Allowed || d.Reason != "rack limit" {
			t.Errorf("n1 has been healthy for 9 minutes only: got %+v", d)
		}
		if !ask(t, g, at(11), "n0").Allowed {
			t.Error("n1 has been healthy for 10 minutes, n0 must be allowed")
		}
	})
	t.Run("another rack does not wait", func(t *testing.T) {
		g := setup(t)
		healthy(t, g, 1, "n1")
		if !ask(t, g, at(2), "n4").Allowed {
			t.Error("n4 is in a quiet rack")
		}
	})
	t.Run("a second problem starts the wait again", func(t *testing.T) {
		g := setup(t)
		healthy(t, g, 1, "n1")
		if err := g.SetUnhealthy(at(5), "n1"); err != nil {
			t.Fatal(err)
		}
		if ask(t, g, at(30), "n0").Allowed {
			t.Error("n1 is sick again")
		}
		healthy(t, g, 31, "n1")
		if ask(t, g, at(40), "n0").Allowed || !ask(t, g, at(41), "n0").Allowed {
			t.Error("the wait must count from the second recovery")
		}
	})
	t.Run("a node that flaps does not hold up the others", func(t *testing.T) {
		g := setup(t)
		healthy(t, g, 1, "n1") // the oldest entry in the queue belongs to n1 ...
		healthy(t, g, 2, "n0")
		if err := g.SetUnhealthy(at(3), "n1"); err != nil {
			t.Fatal(err)
		}
		healthy(t, g, 4, "n1") // ... which recovers again, later than n0
		if ask(t, g, at(11), "n1").Allowed {
			t.Error("n0 still counts at minute 11")
		}
		if !ask(t, g, at(12), "n1").Allowed {
			t.Error("n0 has been healthy for 10 minutes")
		}
	})
	t.Run("recoveries can be reported out of order", func(t *testing.T) {
		g := setup(t)
		healthy(t, g, 20, "n0")
		if err := g.SetHealthy(at(21), "n1", at(5)); err != nil { // n1 was healthy long before that
			t.Fatal(err)
		}
		if next := g.NextFree(at(21)); !next.Equal(at(30)) {
			t.Errorf("next free place at %v, want minute 30", next)
		}
	})
	t.Run("the limit with the shortest wait frees a place first", func(t *testing.T) {
		slow, fast := limit, limit
		slow.HealthyFor, fast.HealthyFor = time.Hour, 10*time.Minute
		g := newGate(t, Config{Limits: []Limit{slow, {Max: Amount{N: 9}}, fast}}, fleet(8, 4))
		healthy(t, g, 0, "n0")
		if next := g.NextFree(at(1)); !next.Equal(at(10)) {
			t.Errorf("next free place at %v, want minute 10", next)
		}
	})
	t.Run("a repaired node waits too", func(t *testing.T) {
		g := newGate(t, Config{Limits: []Limit{limit}}, fleet(8, 4))
		if repair(t, g, t0, "n0") != 1 {
			t.Fatal("n0 was not removed")
		}
		if err := g.Return(at(60), "n0"); err != nil {
			t.Fatal(err)
		}
		healthy(t, g, 60, "n0")
		if ask(t, g, at(69), "n1").Allowed || !ask(t, g, at(70), "n1").Allowed {
			t.Error("the next repair must wait until n0 has been healthy for 10 minutes")
		}
	})
}

// TestLimitsHoldUnderRandomLoad runs random steps and recounts everything from
// scratch after each one. The gate keeps running sets; this test does not.
func TestLimitsHoldUnderRandomLoad(t *testing.T) {
	const (
		size, perRack = 40, 8
		short, long   = 3 * time.Minute, 8 * time.Minute
	)
	cfg := Config{Limits: []Limit{
		{Max: Amount{N: 20, Percent: true}},
		{Label: "rack", Max: Amount{N: 3}, CountUnhealthy: true, HealthyFor: short},
		{Max: Amount{N: 30, Percent: true}, CountUnhealthy: true, HealthyFor: long},
	}}
	allowed := 0
	for seed := range uint64(50) {
		r := rand.New(rand.NewPCG(seed, 0))
		g := newGate(t, cfg, fleet(size, perRack))
		var (
			now       = t0
			out, sick [size]bool
			since     [size]time.Time // healthy since
		)
		for step := range 500 {
			now = now.Add(time.Duration(r.IntN(90)) * time.Second)
			i := r.IntN(size)
			name := fmt.Sprintf("n%d", i)
			var err error
			switch action := r.IntN(6); {
			case action == 0 && !out[i]:
				err = g.SetUnhealthy(now, name)
				sick[i] = true
			case action == 1 && !out[i] && sick[i]:
				err = g.SetHealthy(now, name, now)
				sick[i], since[i] = false, now
			case action == 2 && out[i]:
				if err = g.Return(now, name); err == nil {
					err = g.SetHealthy(now, name, now)
				}
				out[i], sick[i], since[i] = false, false, now
			case action > 2:
				fleetOut, rack, fleetSick := 1, 1, 1 // the node itself
				for j := range size {
					if j == i {
						continue
					}
					if out[j] {
						fleetOut++
					}
					if j/perRack == i/perRack && (out[j] || sick[j] || now.Sub(since[j]) < short) {
						rack++
					}
					if out[j] || sick[j] || now.Sub(since[j]) < long {
						fleetSick++
					}
				}
				want := !out[i] && fleetOut <= size/5 && rack <= 3 && fleetSick <= 12
				d := ask(t, g, now, name)
				if d.Allowed != want {
					t.Fatalf("seed %d step %d %s: allowed=%v (%s), recount says %v", seed, step, name, d.Allowed, d.Reason, want)
				}
				if d.Allowed {
					err = g.Remove(now, name)
					out[i] = true
					allowed++
				}
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if allowed < 300 {
		t.Errorf("only %d removals were allowed, the test does not say much", allowed)
	}
}
