package controller

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/trukhinyuri/repairplan/internal/lab"
	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/sim"
)

// The replay and the controller share the rules and the limits, but each has
// its own way to keep track of the nodes. Random histories compare the two.
func TestTheControllerDoesWhatTheReplaySays(t *testing.T) {
	const runs = 200
	removals, trips := 0, 0
	for seed := range uint64(runs) {
		in, text := randomInput(t, seed)
		res, err := sim.Run(in)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{}
		for _, r := range res.Removals {
			want = append(want, r.Time.UTC().Format(time.RFC3339)+" "+r.Node)
		}
		slices.Sort(want)
		got, gotTrips := lab.Play(in, newWorld(t, in))
		if !slices.Equal(got, want) || !slices.EqualFunc(gotTrips, res.BreakerTrips, time.Time.Equal) {
			events := ""
			for _, e := range in.History.Events {
				line, _ := json.Marshal(e)
				events += string(line) + "\n"
			}
			t.Fatalf("seed %d\n%s\n%s\ncontroller %v trips %v\nreplay     %v trips %v", seed, text, events, got, gotTrips, want, res.BreakerTrips)
		}
		removals += len(want)
		trips += len(gotTrips)
	}
	if removals < runs || trips < runs/10 {
		t.Errorf("only %d removals and %d trips, the histories are too quiet", removals, trips)
	}
}

type world struct {
	*cluster
	k *Controller
	r *rand.Rand
}

func newWorld(t *testing.T, in *plan.Input) *world {
	var nodes []*corev1.Node
	for _, n := range in.Fleet.Nodes {
		nodes = append(nodes, &corev1.Node{Name: n.Name, Labels: n.Labels})
	}
	c := newCluster(t, nodes...)
	k := c.controller("")
	k.Policy = in.Policy
	return &world{cluster: c, k: k, r: rand.New(rand.NewPCG(1, uint64(len(in.History.Events))))}
}

func (w *world) Set(changes map[string]*lab.Change) {
	for name, change := range changes {
		w.edit(name, func(n *corev1.Node) {
			for _, k := range change.Conditions {
				i := slices.IndexFunc(n.Status.Conditions, func(old corev1.NodeCondition) bool { return old.Type == k.Type })
				if i < 0 {
					n.Status.Conditions = append(n.Status.Conditions, k)
				} else {
					n.Status.Conditions[i] = k
				}
			}
			if change.Unschedulable != nil {
				n.Spec.Unschedulable = *change.Unschedulable
			}
		})
	}
	w.syncCache()
}

func (w *world) Reconcile(now time.Time) time.Time {
	if w.r.IntN(5) == 0 { // now and then a new leader takes over
		k := w.controller("")
		k.Policy, w.k = w.k.Policy, k
	}
	return w.pass(w.k, now)
}

func (w *world) Removed(now time.Time) map[string]string {
	out := map[string]string{}
	for _, name := range w.cordoned() {
		if a := w.node(name).Annotations; a[RemovedAt] == now.UTC().Format(time.RFC3339) {
			out[name] = a[Reason]
		}
	}
	return out
}

func (w *world) BreakerTripped() bool { return w.tripped() }
func (w *world) ResetBreaker()        { w.resetBreaker() }

// randomInput makes a small fleet, a random policy and a random history.
func randomInput(t *testing.T, seed uint64) (*plan.Input, string) {
	r := rand.New(rand.NewPCG(seed, 7))
	pick := func(s ...string) string { return s[r.IntN(len(s))] }
	fleet, err := plan.ReadFleet(strings.NewReader("groups: [{name: g, count: 12, every: {rack: 4}}]"))
	if err != nil {
		t.Fatal(err)
	}
	text := "name: p\nrules:\n"
	for _, check := range []string{"A", "Ready=Unknown", "KernelReady=False"} {
		text += fmt.Sprintf("  - {name: %q, check: %q, for: %dm, repair: %dm}\n", check, check, r.IntN(6), 5+r.IntN(60))
	}
	settle := ""
	if r.IntN(2) == 0 {
		settle = fmt.Sprintf(", healthyFor: %dm", 1+r.IntN(20))
	}
	text += fmt.Sprintf("limits: [{label: rack, max: %d, count: unhealthy%s}, {max: %d, count: %s}]\n",
		1+r.IntN(3), settle, 1+r.IntN(6), pick("unhealthy", "out"))
	if r.IntN(2) == 0 {
		text += fmt.Sprintf("breaker: {max: %d, window: %dm, resetAfter: %dm}\n", 1+r.IntN(4), 1+r.IntN(90), r.IntN(40))
	}
	policy, err := plan.ReadPolicy(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	h := plan.History{From: now, To: now.Add(4 * time.Hour)}
	for range 6 + r.IntN(30) {
		node := fleet.Nodes[r.IntN(12)].Name
		check := pick("A", "A", "Ready=Unknown", "KernelReady=False", "NotInThePolicy", plan.Cordoned)
		at := now.Add(time.Duration(r.IntN(3*3600)) * time.Second)
		var broken *bool
		if r.IntN(2) == 0 {
			broken = new(r.IntN(2) == 0)
		}
		h.Events = append(h.Events, plan.Event{Time: at, Node: node, Check: check, Status: "unhealthy", NodeBroken: broken})
		if r.IntN(3) > 0 {
			at = at.Add(time.Duration(1+r.IntN(2400)) * time.Second)
			h.Events = append(h.Events, plan.Event{Time: at, Node: node, Check: check, Status: "healthy"})
		}
	}
	slices.SortStableFunc(h.Events, func(a, b plan.Event) int { return a.Time.Compare(b.Time) })
	return &plan.Input{Data: &plan.Data{Fleet: fleet, History: h}, Policy: policy}, text
}
