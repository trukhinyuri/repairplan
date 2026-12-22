package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

var now = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// cluster is a fake API server plus a node cache that is updated only when a
// test says so. The nodes live here and not in the fake client, which does not
// check resource versions and is slow.
type cluster struct {
	t      *testing.T
	client *fake.Clientset
	nodes  map[string]*corev1.Node
	cache  cache.Indexer
	// afterPatch, if set, replaces the answer to a patch that was applied.
	afterPatch func() error
	// refuse is a node that an admission webhook protects.
	refuse string
}

func newCluster(t *testing.T, nodes ...*corev1.Node) *cluster {
	c := &cluster{t: t, client: fake.NewClientset(), nodes: map[string]*corev1.Node{}, cache: cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)}
	for _, n := range nodes {
		n.ResourceVersion = "1"
		c.nodes[n.Name] = n
	}
	c.client.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		list := &corev1.NodeList{}
		for _, n := range c.nodes {
			list.Items = append(list.Items, *n.DeepCopy())
		}
		return true, list, nil
	})
	c.client.PrependReactor("patch", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		p := a.(clienttesting.PatchAction)
		before := c.node(p.GetName())
		if !strings.Contains(string(p.GetPatch()), fmt.Sprintf(`"resourceVersion":%q`, before.ResourceVersion)) {
			return true, nil, apierrors.NewConflict(corev1.Resource("nodes"), p.GetName(), errors.New("changed"))
		}
		if p.GetName() == c.refuse {
			return true, nil, apierrors.NewForbidden(corev1.Resource("nodes"), p.GetName(), errors.New("denied by a webhook"))
		}
		old, err := json.Marshal(before)
		if err != nil {
			t.Fatal(err)
		}
		merged, err := strategicpatch.StrategicMergePatch(old, p.GetPatch(), corev1.Node{})
		if err != nil {
			t.Fatal(err)
		}
		n := &corev1.Node{}
		if err := json.Unmarshal(merged, n); err != nil {
			t.Fatal(err)
		}
		c.save(n)
		if c.afterPatch != nil {
			if err := c.afterPatch(); err != nil {
				return true, nil, err
			}
		}
		return true, n.DeepCopy(), nil
	})
	c.syncCache()
	return c
}

// save gives the node a new version, as the real server does.
func (c *cluster) save(n *corev1.Node) {
	c.t.Helper()
	v, err := strconv.Atoi(n.ResourceVersion)
	if err != nil {
		c.t.Fatal(err)
	}
	n.ResourceVersion = strconv.Itoa(v + 1)
	c.nodes[n.Name] = n
}

func (c *cluster) node(name string) *corev1.Node {
	c.t.Helper()
	n, ok := c.nodes[name]
	if !ok {
		c.t.Fatalf("no node %s", name)
	}
	return n
}

func (c *cluster) edit(name string, change func(*corev1.Node)) {
	n := c.node(name).DeepCopy()
	change(n)
	c.save(n)
}

func (c *cluster) syncCache() {
	c.t.Helper()
	items := make([]any, 0, len(c.nodes))
	for _, n := range c.nodes {
		items = append(items, n.DeepCopy())
	}
	if err := c.cache.Replace(items, ""); err != nil {
		c.t.Fatal(err)
	}
}

// cordoned lists the nodes that are out of service on the server.
func (c *cluster) cordoned() []string {
	out := []string{}
	for name, n := range c.nodes {
		if n.Spec.Unschedulable {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func (c *cluster) controller(limits string) *Controller {
	c.t.Helper()
	p, err := plan.ReadPolicy(strings.NewReader("name: p\nrules: [{name: r, check: Bad, for: 1m, repair: 1h}]\n" + limits))
	if err != nil {
		c.t.Fatal(err)
	}
	return &Controller{
		Client: c.client, Nodes: corelisters.NewNodeLister(c.cache), Policy: p,
		Namespace: "ns", Apply: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: NewMetrics(prometheus.NewRegistry()),
	}
}

func (c *cluster) pass(k *Controller, at time.Time) time.Time {
	c.t.Helper()
	next, err := k.Reconcile(context.Background(), at)
	if err != nil {
		c.t.Fatal(err)
	}
	return next
}

func (c *cluster) want(names ...string) {
	c.t.Helper()
	if got := c.cordoned(); !slices.Equal(got, names) {
		c.t.Fatalf("out of service: %v, want %v", got, names)
	}
}

func (c *cluster) tripped() bool {
	c.t.Helper()
	_, err := c.client.CoreV1().ConfigMaps("ns").Get(context.Background(), BreakerName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		c.t.Fatal(err)
	}
	return err == nil
}

func (c *cluster) resetBreaker() {
	c.t.Helper()
	if err := c.client.CoreV1().ConfigMaps("ns").Delete(context.Background(), BreakerName, metav1.DeleteOptions{}); err != nil {
		c.t.Fatal(err)
	}
}

func healthy(name string) *corev1.Node {
	return &corev1.Node{Name: name, Labels: map[string]string{"rack": "r1"}}
}

func bad(name string, since time.Duration) *corev1.Node {
	n := healthy(name)
	n.Status.Conditions = []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		{Type: "Bad", Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-since))},
	}
	return n
}

func TestStaleCacheDoesNotBreakTheLimit(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", 30*time.Minute))
	k := c.controller("limits: [{max: 1}]")
	for range 3 { // the cache never shows that "a" is out
		c.pass(k, now)
	}
	c.want("a")
}

func TestLostAnswerDoesNotBreakTheLimit(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", 30*time.Minute))
	k := c.controller("limits: [{max: 1}]")
	c.afterPatch = func() error { return errors.New("connection lost") } // but "a" was cordoned
	if _, err := k.Reconcile(context.Background(), now); err == nil {
		t.Fatal("want an error")
	}
	c.afterPatch = nil
	c.pass(k, now)
	c.want("a")
}

func TestConflictChangesNothing(t *testing.T) {
	c := newCluster(t, bad("a", 0))
	k := c.controller("")
	c.pass(k, now)                                                  // nothing is due yet
	c.edit("a", func(n *corev1.Node) { n.Status.Conditions = nil }) // recovered, the cache does not know
	if _, err := k.Reconcile(context.Background(), now.Add(time.Minute)); !apierrors.IsConflict(err) {
		t.Fatalf("got %v, want a conflict", err)
	}
	c.syncCache()
	c.pass(k, now.Add(time.Minute))
	c.want()
}

// A conflict proves that the cache is old. Somebody may have cordoned the node,
// and then the place under the limit is taken.
func TestAfterAConflictNobodyElseGoes(t *testing.T) {
	c := newCluster(t, bad("a", 0), bad("b", 0))
	k := c.controller("limits: [{max: 1}]")
	c.pass(k, now)
	c.edit("a", func(n *corev1.Node) { n.Spec.Unschedulable = true })
	if _, err := k.Reconcile(t.Context(), now.Add(time.Hour)); !apierrors.IsConflict(err) {
		t.Errorf("got %v, want a conflict", err)
	}
	c.pass(k, now.Add(time.Hour)) // the cache is still old
	c.want("a")
}

func TestAMarkThatStaysDoesNotStopTheOthers(t *testing.T) {
	a := healthy("a")
	a.Annotations = map[string]string{RemovedAt: "2026-01-01T09:00:00Z", LastRemovedAt: "2026-01-01T09:00:00Z", Reason: "r: Bad"}
	c := newCluster(t, a, bad("b", time.Hour))
	c.refuse = "a"
	if _, err := c.controller("").Reconcile(t.Context(), now); err == nil {
		t.Error("want an error about the node")
	}
	c.want("b")
}

func TestAPersonHearsAboutARepairThatDidNotHelp(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), healthy("b"))
	k := c.controller("")
	var log strings.Builder
	k.Log = slog.New(slog.NewTextHandler(&log, nil))
	c.pass(k, now)
	c.edit("a", func(n *corev1.Node) { n.Spec.Unschedulable = false }) // back, but still bad
	c.syncCache()
	for i := range 3 {
		c.pass(k, now.Add(time.Duration(i+1)*time.Hour))
	}
	if got := strings.Count(log.String(), "still broken after its repair"); got != 1 {
		t.Errorf("the log says it %d times, want 1:\n%s", got, log.String())
	}
	if got := testutil.ToFloat64(k.Metrics.waiting.WithLabelValues("already repaired")); got != 1 {
		t.Errorf("the metric is %v, want 1", got)
	}
}

func TestAPolicyForNoNode(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour))
	k := c.controller("selector: {matchLabels: {pool: empty}}")
	var log strings.Builder
	k.Log = slog.New(slog.NewTextHandler(&log, nil))
	for range 3 {
		c.pass(k, now)
	}
	if got := strings.Count(log.String(), "selects no node"); got != 1 {
		t.Errorf("the log says it %d times, want 1", got)
	}
}

func TestANewNodeIsNotARecovery(t *testing.T) {
	ready := func(name string, created, since time.Duration) *corev1.Node {
		n := healthy(name)
		n.CreationTimestamp = metav1.NewTime(now.Add(-created))
		n.Status.Conditions = []corev1.NodeCondition{{Type: "Bad", Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(now.Add(-since))}}
		return n
	}
	const limits = "limits: [{max: 1, count: unhealthy, healthyFor: 10m}]"
	c := newCluster(t, bad("a", time.Hour), ready("new", 3*time.Minute, 2*time.Minute))
	c.pass(c.controller(limits), now)
	c.want("a")
	c = newCluster(t, bad("a", time.Hour), ready("back", 24*time.Hour, 2*time.Minute))
	c.pass(c.controller(limits), now)
	c.want()
}

func TestRestartKeepsTheBreakerHistory(t *testing.T) {
	const policy = "breaker: {max: 1, window: 2h}"
	for _, c := range []struct {
		name string
		then func(*cluster)
	}{
		{"the node is back", func(c *cluster) {
			c.edit("a", func(n *corev1.Node) { n.Status.Conditions, n.Spec.Unschedulable = nil, false })
		}},
		{"the node is deleted", func(c *cluster) {
			delete(c.nodes, "a")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			then := c.then
			c := newCluster(t, bad("a", time.Hour), healthy("b"), healthy("c"))
			first := c.controller(policy)
			c.pass(first, now)
			c.want("a")
			c.pass(first, now.Add(time.Second)) // the cordon itself causes this pass
			then(c)
			c.syncCache()

			// Nothing is out any more, but a new controller must still know that
			// one node was removed.
			c.edit("b", func(n *corev1.Node) { n.Status = bad("b", time.Hour).Status })
			c.syncCache()
			c.pass(c.controller(policy), now.Add(5*time.Minute))
			c.want()
			if !c.tripped() {
				t.Fatal("the trip was not saved")
			}

			// Time does not reset the breaker, a person does. Then it counts from
			// zero, although the first removal is less than two hours old.
			c.pass(c.controller(policy), now.Add(6*time.Minute))
			c.want()
			c.resetBreaker()
			c.pass(c.controller(policy), now.Add(7*time.Minute))
			c.want("b")
		})
	}
}

// The mark on a node remembers one removal only.
func TestTheBreakerCountsEveryRemovalOfANode(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), healthy("b"), healthy("c"))
	k := c.controller("breaker: {max: 2, window: 1h}")
	for i := range 3 {
		at := now.Add(time.Duration(i) * 10 * time.Minute)
		c.edit("a", func(n *corev1.Node) {
			n.Status, n.Spec.Unschedulable = bad("a", 0).Status, false
			n.Status.Conditions[1].LastTransitionTime = metav1.NewTime(at.Add(-2 * time.Minute))
		})
		c.syncCache()
		c.pass(k, at)
		c.syncCache()
		c.pass(k, at.Add(time.Second))
	}
	if !c.tripped() {
		t.Error("the third removal in an hour was allowed")
	}
}

func TestANewLeaderDoesNotTrustItsCache(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", 30*time.Minute))
	c.pass(c.controller("limits: [{max: 1}]"), now)
	c.pass(c.controller("limits: [{max: 1}]"), now) // the cache does not show "a" yet
	c.want("a")
}

func TestAConditionWithoutATimeWaitsToo(t *testing.T) {
	a := bad("a", 0)
	a.Status.Conditions[1].LastTransitionTime = metav1.Time{}
	c := newCluster(t, a)
	k := c.controller("")
	next := c.pass(k, now)
	c.want()
	if !next.Equal(now.Add(time.Minute)) {
		t.Errorf("next look at %v, want in a minute", next)
	}
	c.pass(k, now.Add(59*time.Second))
	c.want()
	c.pass(k, now.Add(time.Minute))
	c.want("a")
}

func TestAPersonWhoUncordonsWins(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour))
	k := c.controller("")
	c.pass(k, now)
	c.want("a")
	c.edit("a", func(n *corev1.Node) { n.Spec.Unschedulable = false })
	c.syncCache()
	c.pass(k, now.Add(time.Hour))
	c.want()
	if a := c.node("a").Annotations; a[RemovedAt] != "" || a[LastRemovedAt] == "" {
		t.Errorf("annotations after the return: %v", a)
	}
	// A problem that starts after that is a new one.
	c.edit("a", func(n *corev1.Node) { n.Status.Conditions[1].LastTransitionTime = metav1.NewTime(now.Add(time.Hour)) })
	c.syncCache()
	c.pass(k, now.Add(2*time.Hour))
	c.want("a")
}

func TestIgnoredNodeCountsButStays(t *testing.T) {
	a := bad("a", time.Hour)
	a.Annotations = map[string]string{Ignore: "true"}
	c := newCluster(t, a, bad("b", time.Hour))
	c.pass(c.controller("limits: [{max: 1, count: unhealthy}]"), now)
	c.want()
	c.pass(c.controller("limits: [{max: 2, count: unhealthy}]"), now)
	c.want("b")
}

func TestTwoLeadersCannotBothSaveTheHistory(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", time.Hour), healthy("c"))
	old := c.controller("breaker: {max: 3, window: 1h}")
	c.pass(old, now)
	c.syncCache()
	c.pass(old, now.Add(time.Second)) // creates the ConfigMap
	fresh := c.controller("breaker: {max: 3, window: 1h}")
	c.edit("c", func(n *corev1.Node) { n.Status = bad("c", time.Hour).Status })
	c.syncCache()
	c.pass(fresh, now.Add(2*time.Second))
	c.syncCache()
	c.pass(fresh, now.Add(3*time.Second)) // adds "c"
	if h, err := old.readHistory(t.Context()); err != nil || len(h.Removals) != 3 {
		t.Errorf("history is %+v (%v), want three removals", h, err)
	}
}

func TestCordonByAPersonIsRespected(t *testing.T) {
	manual := healthy("manual")
	manual.Spec.Unschedulable = true
	c := newCluster(t, manual, bad("a", time.Hour))
	c.pass(c.controller("limits: [{max: 1}]"), now)
	c.want("manual") // counts towards the limit
}

// Karpenter and most cloud repairs delete the node and make a new one.
func TestADeletedNodeStillCounts(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", time.Hour), bad("c", time.Hour), healthy("d"))
	k := c.controller("limits: [{label: rack, max: 1}]")
	c.pass(k, now)
	c.want("a")
	delete(c.nodes, "a")
	c.syncCache()
	c.pass(k, now.Add(time.Second))
	c.pass(c.controller("limits: [{label: rack, max: 1}]"), now.Add(59*time.Minute))
	c.want()
	c.pass(c.controller("limits: [{label: rack, max: 1}]"), now.Add(time.Hour)) // the repair takes an hour
	c.want("b")
}

func TestOneStubbornNodeDoesNotStopTheOthers(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", 30*time.Minute), bad("c", 20*time.Minute))
	c.refuse = "a"
	if _, err := c.controller("limits: [{max: 1}]").Reconcile(t.Context(), now); err == nil {
		t.Error("want an error about the node")
	}
	c.want("b")
}

func TestATimeInTheFutureIsNotTrusted(t *testing.T) {
	c := newCluster(t, bad("a", -365*24*time.Hour))
	k := c.controller("")
	c.pass(k, now)
	c.want()
	c.pass(k, now.Add(time.Minute))
	c.want("a")
}

// A person can create the ConfigMap by hand to pause everything.
func TestTheBreakerIsAlsoAPauseButton(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour))
	if _, err := c.client.CoreV1().ConfigMaps("ns").Create(t.Context(), &corev1.ConfigMap{Name: BreakerName}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.pass(c.controller(""), now)
	c.want()
}

// Otherwise it would show only the first step of what -apply does.
func TestDryRunRemembersItsDecisions(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", 30*time.Minute))
	k := c.controller("limits: [{max: 1}]")
	var log strings.Builder
	k.Apply, k.Log = false, slog.New(slog.NewTextHandler(&log, nil))
	for _, after := range []time.Duration{0, time.Minute, time.Hour, 61 * time.Minute, 2 * time.Hour, 5 * time.Hour} {
		c.pass(k, now.Add(after))
	}
	var got []string
	for line := range strings.Lines(log.String()) {
		if _, rest, ok := strings.Cut(line, `msg="would cordon" node=`); ok {
			got = append(got, rest[:1])
		}
	}
	if !slices.Equal(got, []string{"a", "b"}) { // b after the repair of a, and none twice
		t.Errorf("would cordon %v\n%s", got, log.String())
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", time.Hour))
	k := c.controller("breaker: {max: 1, window: 10m}")
	k.Apply = false
	c.pass(k, now)
	c.want()
	for _, a := range c.client.Actions() {
		if a.GetVerb() != "list" && a.GetVerb() != "get" {
			t.Errorf("a dry run did %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

func TestUnsafeInputStopsEverything(t *testing.T) {
	t.Run("label is missing", func(t *testing.T) {
		c := newCluster(t, bad("a", time.Hour))
		if _, err := c.controller("limits: [{label: power, max: 1}]").Reconcile(context.Background(), now); err == nil {
			t.Error("want an error")
		}
		c.want()
	})
	t.Run("removal time is damaged", func(t *testing.T) {
		b := healthy("b")
		b.Annotations = map[string]string{LastRemovedAt: "yesterday"}
		c := newCluster(t, bad("a", time.Hour), b)
		if _, err := c.controller("").Reconcile(context.Background(), now); err == nil {
			t.Error("want an error")
		}
		c.want()
	})
}

func TestNextLook(t *testing.T) {
	c := newCluster(t, bad("a", 20*time.Second), bad("b", 10*time.Second))
	if got := c.pass(c.controller(""), now); !got.Equal(now.Add(40 * time.Second)) {
		t.Errorf("next = %v, want in 40 seconds", got.Sub(now))
	}
	c.want()
}

// What True means depends on the condition: GpuXid79=True is bad, but
// KernelReady=True is good. Only the policy knows, so only it decides.
func TestThePolicySaysWhatAProblemIs(t *testing.T) {
	policy, err := plan.ReadPolicy(strings.NewReader(`
name: p
rules:
  - {name: a, check: Ready=Unknown, repair: 1h}
  - {name: b, check: KernelReady=False, repair: 1h}
  - {name: c, check: GpuXid79, repair: 1h}
`))
	if err != nil {
		t.Fatal(err)
	}
	status := func(kind, status string, minute int) corev1.NodeCondition {
		return corev1.NodeCondition{
			Type: corev1.NodeConditionType(kind), Status: corev1.ConditionStatus(status),
			LastTransitionTime: metav1.NewTime(now.Add(time.Duration(minute) * time.Minute)),
		}
	}
	for _, c := range []struct {
		name       string
		conditions []corev1.NodeCondition
		problems   []string
		since      time.Time
	}{
		{"nothing is known", nil, nil, time.Time{}},
		{"healthy since the last change", []corev1.NodeCondition{
			status("Ready", "True", 1), status("KernelReady", "True", 3), status("GpuXid79", "False", 2),
		}, nil, now.Add(3 * time.Minute)},
		{"three problems", []corev1.NodeCondition{
			status("Ready", "Unknown", 1), status("KernelReady", "False", 1), status("GpuXid79", "True", 1),
		}, []string{"Ready=Unknown", "KernelReady=False", "GpuXid79"}, time.Time{}},
		{"not covered by a rule", []corev1.NodeCondition{
			status("Ready", "False", 1), status("DiskPressure", "True", 5), status("StorageReady", "True", 5),
		}, nil, now.Add(time.Minute)},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := &Controller{Policy: policy}
			problems, since := k.health(&corev1.Node{Status: corev1.NodeStatus{Conditions: c.conditions}}, now.Add(time.Hour), map[condition]time.Time{})
			var got []string
			for _, p := range problems {
				got = append(got, p.Check)
			}
			if !slices.Equal(got, c.problems) || len(got) == 0 && !since.Equal(c.since) {
				t.Errorf("got %v since %v, want %v since %v", got, since, c.problems, c.since)
			}
		})
	}
}

// The outage is over, one node after another comes back. The last ones look
// like single failures.
func TestTheLastNodesAfterAnOutageAreLeftAlone(t *testing.T) {
	back := func(name string, ago time.Duration) *corev1.Node {
		n := bad(name, ago)
		n.Status.Conditions[1].Status = corev1.ConditionFalse
		return n
	}
	c := newCluster(t, bad("a", time.Hour), back("b", 9*time.Minute), back("c", 2*time.Minute), back("d", time.Hour))
	k := c.controller("limits: [{label: rack, max: 2, count: unhealthy, healthyFor: 10m}]")
	next := c.pass(k, now)
	c.want()
	if !next.Equal(now.Add(time.Minute)) {
		t.Errorf("next look in %v, want in a minute, when b has been healthy for ten", next.Sub(now))
	}
	c.pass(k, next)
	c.want("a")
}

func TestARackThatFailsTogetherIsNotRepaired(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", time.Hour), bad("c", time.Hour), healthy("d"))
	c.pass(c.controller("limits: [{label: rack, max: 2, count: unhealthy}]"), now)
	c.want()
}

// An alert on these numbers is what brings a person.
func TestMetrics(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", 50*time.Minute), bad("c", 40*time.Minute), healthy("d"))
	k := c.controller("limits: [{max: 2}]\nbreaker: {max: 1, window: 10m}")
	c.pass(k, now)
	if out, late := testutil.ToFloat64(k.Metrics.inRepair), testutil.ToFloat64(k.Metrics.overdue); out != 1 || late != 0 {
		t.Errorf("right after the removal %v in repair and %v overdue, want 1 and 0", out, late)
	}
	c.syncCache()
	c.pass(k, now.Add(2*time.Hour))
	for _, x := range []struct {
		name string
		got  float64
		want float64
	}{
		{"tripped", testutil.ToFloat64(k.Metrics.tripped), 1},
		{"in repair", testutil.ToFloat64(k.Metrics.inRepair), 1},
		{"overdue", testutil.ToFloat64(k.Metrics.overdue), 1},
		{"waiting for the breaker", testutil.ToFloat64(k.Metrics.waiting.WithLabelValues("breaker")), 2},
		{"removals", testutil.ToFloat64(k.Metrics.removals.WithLabelValues("r")), 1},
	} {
		if x.got != x.want {
			t.Errorf("%s = %v, want %v", x.name, x.got, x.want)
		}
	}
}

// An alert on this metric waits for hours. It would start again if the metric
// vanished during a pass, or while the API server does not answer.
func TestTheWaitingMetricStaysDuringAPass(t *testing.T) {
	c := newCluster(t, bad("a", time.Hour), bad("b", time.Hour), bad("c", time.Hour))
	k := c.controller("limits: [{max: 1}]")
	c.pass(k, now)
	waiting := func() float64 { return testutil.ToFloat64(k.Metrics.waiting.WithLabelValues("fleet limit")) }
	if waiting() != 2 {
		t.Fatalf("got %v nodes, want 2", waiting())
	}
	looks := 0
	c.client.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		if looks++; waiting() != 2 {
			t.Errorf("got %v nodes during a pass, want 2", waiting())
		}
		return false, nil, nil
	})
	c.pass(k, now.Add(time.Second))
	if looks == 0 {
		t.Error("this test looked at nothing")
	}
	for name := range c.nodes {
		c.edit(name, func(n *corev1.Node) { n.Status = healthy(name).Status })
	}
	c.syncCache()
	c.pass(k, now.Add(time.Minute))
	if waiting() != 0 {
		t.Errorf("got %v nodes after the end, want 0", waiting())
	}
}

// The marks of old repairs stay on the nodes, and a dry run reads all of them.
func TestADryRunForgetsOldRepairs(t *testing.T) {
	for range 20 { // the nodes come in random order
		c := newCluster(t, bad("a", time.Hour))
		for i := range 10 {
			n := healthy(fmt.Sprintf("old-%d", i))
			n.Annotations = map[string]string{LastRemovedAt: now.Add(-time.Duration(30+i) * 24 * time.Hour).Format(time.RFC3339)}
			if i == 0 {
				n.Annotations[LastRemovedAt] = now.Add(-3 * time.Hour).Format(time.RFC3339)
			}
			c.nodes[n.Name] = n
			n.ResourceVersion = "1"
		}
		c.syncCache()
		k := c.controller("breaker: {max: 5, window: 24h}")
		k.Apply = false
		if c.pass(k, now); k.wouldTrip {
			t.Fatal("the breaker tripped, with 2 repairs in 24 hours")
		}
	}
}
