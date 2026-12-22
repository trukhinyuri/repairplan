// Package controller applies a repair policy to a live Kubernetes cluster. It
// only cordons nodes. Whoever repairs a node uncordons it.
//
// Everything it must remember is in the cluster: on the nodes and in two
// ConfigMaps. A new leader goes on from there.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"

	"github.com/trukhinyuri/repairplan/internal/engine"
	"github.com/trukhinyuri/repairplan/internal/gate"
	"github.com/trukhinyuri/repairplan/internal/plan"
)

// Annotations on nodes.
const (
	// RemovedAt marks a node that is out of service because of this controller.
	// A repair tool looks for it. It goes away when the node is uncordoned.
	RemovedAt = "repairplan.trukhin.com/removed-at"
	// LastRemovedAt stays after the node is back.
	LastRemovedAt = "repairplan.trukhin.com/last-removed-at"
	// Reason says which rule and check removed the node.
	Reason = "repairplan.trukhin.com/reason"
	// Ignore set to "true" keeps the controller away from a node. The node
	// still counts towards the limits.
	Ignore = "repairplan.trukhin.com/ignore"
)

// Controller decides which nodes to take out of service and cordons them.
type Controller struct {
	Client    kubernetes.Interface
	Nodes     corelisters.NodeLister
	Policy    *plan.Policy
	Namespace string
	// Apply must be true to change the cluster. Otherwise the controller only
	// logs what it would do.
	Apply   bool
	Log     *slog.Logger
	Metrics *Metrics

	// trustCache is false at the start and after a write that may or may not
	// have happened. The next pass then reads the nodes from the API server.
	trustCache bool
	// written holds nodes that are newer than the cache. Without it, the next
	// pass would count too few nodes as out.
	written map[string]*corev1.Node
	// history is nil until it is read from the cluster.
	history *history
	// firstSeen is for conditions that do not say when they changed.
	firstSeen map[condition]time.Time
	// wouldTrip is set when the breaker trips in a dry run.
	wouldTrip bool
	// logged avoids repeating the same line on every pass.
	logged map[string]string
	// waiting counts the nodes that are not repaired, by reason. The metric
	// changes only at the end of a pass, and an old reason goes to zero. If it
	// vanished in between, an alert on it would start again.
	waiting map[string]int
}

// member is a node and what the policy thinks of it.
type member struct {
	*corev1.Node
	problems     []engine.Condition
	healthySince time.Time // if there are no problems
	lastRemoved  time.Time // zero if never
	out          bool      // cordoned by us or by anyone else
}

// condition is one status of one condition on one node.
type condition struct {
	node  string
	check string
}

// Reconcile makes one pass. It returns when to look again, or zero if nothing
// will be due without a change in the cluster.
func (c *Controller) Reconcile(ctx context.Context, now time.Time) (time.Time, error) {
	members, err := c.look(ctx, now)
	if err != nil {
		return time.Time{}, err
	}
	if c.waiting == nil {
		c.waiting = map[string]int{}
	}
	for reason := range c.waiting {
		c.waiting[reason] = 0
	}
	if len(members) == 0 { // a pool may be scaled to zero, so this is no error
		c.logOnce("policy", "the policy selects no node")
		c.countNodes(members, now)
		return time.Time{}, nil
	}
	if err := c.updateHistory(ctx, members, now); err != nil {
		return time.Time{}, err
	}
	refused := c.unmarkReturned(ctx, members) // one node must not stop the others
	if !c.trustCache {
		return time.Time{}, refused
	}
	tripped, err := c.breakerTripped(ctx)
	if err != nil {
		return time.Time{}, err
	}
	g, err := c.buildGate(members, now)
	if err != nil {
		return time.Time{}, err
	}
	requests, next := c.requests(members, now)
	held := false
	for _, r := range requests {
		if tripped {
			c.held(r, "breaker")
			continue
		}
		d, err := g.Ask(now, r.Node)
		if err != nil {
			return time.Time{}, err
		}
		if g.Tripped() {
			tripped = true
			if err := c.trip(ctx, now); err != nil {
				return time.Time{}, err
			}
		}
		if !d.Allowed {
			held = true
			c.held(r, d.Reason)
			continue
		}
		if err := c.remove(ctx, now, members[r.Node], r); err != nil {
			if !c.trustCache {
				return time.Time{}, err
			}
			refused = errors.Join(refused, err)
			continue
		}
		if err := g.Remove(now, r.Node); err != nil {
			return time.Time{}, err
		}
	}
	if held {
		next = earliest(next, g.NextFree(now))
	}
	c.Metrics.tripped.Set(0)
	if tripped {
		c.Metrics.tripped.Set(1)
	}
	c.countNodes(members, now)
	return next, refused
}

// look returns the selected nodes by name.
func (c *Controller) look(ctx context.Context, now time.Time) (map[string]*member, error) {
	nodes, err := c.nodes(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[condition]time.Time{}
	out := make(map[string]*member, len(nodes))
	for _, n := range nodes {
		m := &member{Node: n, out: n.Spec.Unschedulable}
		m.problems, m.healthySince = c.health(n, now, seen)
		if s, ok := n.Annotations[LastRemovedAt]; ok {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				// Do not guess: a wrong guess weakens the breaker.
				return nil, fmt.Errorf("node %s: annotation %s: %w", n.Name, LastRemovedAt, err)
			}
			m.lastRemoved = t.UTC()
		}
		out[n.Name] = m
	}
	c.firstSeen = seen
	return out, nil
}

// nodes returns the selected nodes, including our latest writes.
func (c *Controller) nodes(ctx context.Context) ([]*corev1.Node, error) {
	if !c.trustCache {
		live, err := c.Client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list nodes: %w", err)
		}
		c.written = map[string]*corev1.Node{}
		var out []*corev1.Node
		for i := range live.Items {
			if n := &live.Items[i]; c.Policy.Selects(n.Labels) {
				out = append(out, n)
				c.written[n.Name] = n
			}
		}
		c.trustCache = true
		return out, nil
	}
	out, err := c.Nodes.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list cached nodes: %w", err)
	}
	out = slices.DeleteFunc(out, func(n *corev1.Node) bool { return !c.Policy.Selects(n.Labels) })
	for i, n := range out {
		w, ok := c.written[n.Name]
		if !ok {
			continue
		}
		age, err := resourceversion.CompareResourceVersion(n.ResourceVersion, w.ResourceVersion)
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", n.Name, err)
		}
		if age < 0 && n.UID == w.UID {
			out[i] = w // the cache is behind
		} else {
			delete(c.written, n.Name)
		}
	}
	return out, nil
}

// health lists the problems of a node that the policy covers. If there are
// none, it says since when.
func (c *Controller) health(n *corev1.Node, now time.Time, seen map[condition]time.Time) (problems []engine.Condition, healthySince time.Time) {
	for _, k := range n.Status.Conditions {
		check := string(k.Type)
		if k.Status != corev1.ConditionTrue {
			check += "=" + string(k.Status)
		}
		covered := c.Policy.Covers(check)
		if !covered && !c.watches(k.Type) {
			continue
		}
		since := k.LastTransitionTime.Time
		if since.IsZero() || since.After(now) {
			// The API server does not check this time. If it is no use, the
			// first time we saw the status has to do.
			key := condition{n.Name, string(k.Type) + "=" + string(k.Status)}
			first, ok := c.firstSeen[key]
			if !ok {
				first = now
			}
			since, seen[key] = first, first
		}
		if covered {
			problems = append(problems, engine.Condition{Check: check, Since: since})
		} else if since.After(healthySince) {
			healthySince = since
		}
	}
	if age := healthySince.Sub(n.CreationTimestamp.Time); age >= 0 && age < joining {
		healthySince = time.Time{}
	}
	return problems, healthySince
}

// joining is how long a new node may take to become ready. That is not a
// recovery, so healthyFor does not apply. Otherwise a cluster that grows would
// block its own repairs.
const joining = 10 * time.Minute

// watches reports whether some status of the condition is a problem.
func (c *Controller) watches(t corev1.NodeConditionType) bool {
	return slices.ContainsFunc(c.Policy.Rules, func(r plan.Rule) bool {
		name, _, _ := strings.Cut(r.Check, "=")
		return name == string(t)
	})
}

// buildGate counts who is out of service now and who was removed recently.
func (c *Controller) buildGate(members map[string]*member, now time.Time) (*gate.Gate, error) {
	fleet := plan.Fleet{}
	for name, m := range members {
		fleet.Nodes = append(fleet.Nodes, gate.Node{Name: name, Labels: m.Labels})
	}
	// Some repairs delete the node and make a new one. The old one still counts
	// for as long as a repair takes.
	deleted := map[string]bool{}
	for _, r := range c.history.Removals {
		if members[r.Node] == nil && !deleted[r.Node] && now.Before(r.Until) {
			deleted[r.Node] = true
			fleet.Nodes = append(fleet.Nodes, gate.Node{Name: r.Node, Labels: r.Labels})
		}
	}
	notes, _, err := c.Policy.Check(fleet)
	if err != nil {
		return nil, err
	}
	if len(notes) > 0 {
		c.logOnce("policy", "check the policy", "notes", strings.Join(notes, "; "))
	}
	g, err := gate.New(c.Policy.Gate(), fleet.Nodes)
	if err != nil {
		return nil, err
	}
	for name := range deleted {
		if err := g.MarkOut(now, name); err != nil {
			return nil, err
		}
	}
	for name, m := range members {
		switch {
		case m.out:
			err = g.MarkOut(now, name)
		case len(m.problems) > 0:
			err = g.SetUnhealthy(now, name)
		default:
			err = g.SetHealthy(now, name, m.healthySince)
		}
		if err != nil {
			return nil, err
		}
	}
	for _, r := range c.history.Removals {
		if r.Time.After(c.history.Since) {
			g.RecordRemoval(r.Time)
		}
	}
	return g, nil
}

// requests lists the nodes that a rule wants to repair now.
func (c *Controller) requests(members map[string]*member, now time.Time) (out []engine.Request, next time.Time) {
	for name, m := range members {
		if m.out || m.Annotations[Ignore] == "true" {
			delete(c.logged, name)
			continue
		}
		r, ok, later := engine.Pick(c.Policy.Rules, name, m.problems, m.lastRemoved, now)
		switch {
		case ok:
			out = append(out, r)
		case c.Apply && len(m.problems) > 0 && later.IsZero():
			// The problem is older than the last repair. A second one would not
			// help either, so a person has to look.
			c.waiting["already repaired"]++
			c.logOnce(name, "still broken after its repair", "node", name, "check", m.problems[0].Check)
		default:
			delete(c.logged, name)
		}
		next = earliest(next, later)
	}
	slices.SortFunc(out, engine.Compare)
	return out, next
}

// earliest returns the earlier time. Zero means "never".
func earliest(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

func (c *Controller) remove(ctx context.Context, now time.Time, m *member, r engine.Request) error {
	reason, at := r.Rule.Name+": "+r.Cond.Check, now.UTC().Truncate(time.Second)
	message := "would cordon"
	if c.Apply {
		message = "cordoned"
		text := at.Format(time.RFC3339)
		if err := c.patch(ctx, m, map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{RemovedAt: text, LastRemovedAt: text, Reason: reason}},
			"spec":     map[string]any{"unschedulable": true},
		}); err != nil {
			return fmt.Errorf("cordon node %s: %w", m.Name, err)
		}
	}
	m.out, m.lastRemoved = true, at
	c.history.add(c.removalOf(m.Node, at, r.Rule.Name))
	c.Metrics.removals.WithLabelValues(r.Rule.Name).Inc()
	c.Log.Info(message, "node", m.Name, "reason", reason)
	return nil
}

// unmarkReturned takes the mark off nodes that are back in service. If a person
// cordons such a node later, no repair tool may think that it is for them.
func (c *Controller) unmarkReturned(ctx context.Context, members map[string]*member) (refused error) {
	for name, m := range members {
		if _, marked := m.Annotations[RemovedAt]; !marked || m.Spec.Unschedulable || !c.Apply {
			continue
		}
		if err := c.patch(ctx, m, map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{RemovedAt: nil}},
		}); err != nil {
			refused = errors.Join(refused, fmt.Errorf("unmark node %s: %w", name, err))
			continue
		}
		c.Log.Info("back in service", "node", name)
	}
	return refused
}

// patch changes a node. It fails with a conflict if the node is not what we
// looked at any more.
func (c *Controller) patch(ctx context.Context, m *member, change map[string]any) error {
	change["metadata"].(map[string]any)["resourceVersion"] = m.ResourceVersion
	body, err := json.Marshal(change)
	if err != nil {
		return err
	}
	updated, err := c.Client.CoreV1().Nodes().Patch(ctx, m.Name, types.StrategicMergePatchType, body, metav1.PatchOptions{FieldManager: "repairplan"})
	if err != nil {
		if !refusedByServer(err) || apierrors.IsConflict(err) {
			c.trustCache = false // the write may have happened, or our view is old
		}
		return err
	}
	c.written[m.Name], m.Node = updated, updated
	return nil
}

// refusedByServer reports whether the server said no, so nothing has changed.
func refusedByServer(err error) bool {
	status, ok := errors.AsType[*apierrors.StatusError](err)
	return ok && status.ErrStatus.Code >= 400 && status.ErrStatus.Code < 500
}

func (c *Controller) held(r engine.Request, by string) {
	c.waiting[by]++
	c.logOnce(r.Node, "held", "node", r.Node, "by", by, "rule", r.Rule.Name)
}

// logOnce logs a line about a topic unless it was the last one about it.
func (c *Controller) logOnce(topic, message string, args ...any) {
	line := message + fmt.Sprint(args...)
	if c.logged[topic] == line {
		return
	}
	if c.logged == nil {
		c.logged = map[string]string{}
	}
	c.logged[topic] = line
	c.Log.Info(message, args...)
}

const (
	settle  = time.Second      // groups changes that arrive together
	backoff = 5 * time.Second  // after an error
	resync  = 30 * time.Second // look again even if nothing seems to happen
	timeout = time.Minute      // for one pass, so a dead connection cannot block it
)

// Run reconciles on every change until ctx ends.
func (c *Controller) Run(ctx context.Context, changed <-chan struct{}) {
	for ctx.Err() == nil {
		wait := resync
		pass, cancel := context.WithTimeout(ctx, timeout)
		next, err := c.Reconcile(pass, time.Now())
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case apierrors.IsConflict(err):
			c.Log.Info("the cluster changed during the decision, trying again", "error", err)
			sleep(ctx, settle)
			continue
		case err != nil:
			c.Log.Error("checking the nodes failed", "error", err)
			sleep(ctx, backoff)
			continue
		case !next.IsZero():
			wait = min(resync, max(settle, time.Until(next)))
		}
		c.Metrics.lastPass.SetToCurrentTime()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-changed:
			sleep(ctx, settle)
		}
		timer.Stop()
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
