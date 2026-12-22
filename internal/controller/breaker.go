package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

const (
	// BreakerName is the ConfigMap that exists while the breaker is tripped. A
	// person deletes it to allow repairs again. The controller has no right to.
	BreakerName = "repairplan-breaker"
	// HistoryName is the ConfigMap with the history.
	HistoryName = "repairplan-history"

	historyKey = "history.json"
	trippedAt  = "trippedAt"
)

// history lists the recent removals. The marks on the nodes are not enough: a
// deleted node takes its mark along, and a second removal replaces the first.
type history struct {
	// Since is the last trip. After a reset the breaker counts from zero.
	Since    time.Time `json:"since,omitzero"`
	Removals []removal `json:"removals"` // oldest first

	saved *corev1.ConfigMap // nil if there is none
}

type removal struct {
	Time time.Time `json:"time"`
	Node string    `json:"node"`
	// Until is when the repair should be over. A node that was deleted in the
	// meantime uses up the limits until then.
	Until  time.Time         `json:"until"`
	Labels map[string]string `json:"labels,omitempty"` // that have a limit
}

func (h *history) add(r removal) {
	if !slices.ContainsFunc(h.Removals, func(old removal) bool { return old.Node == r.Node && old.Time.Equal(r.Time) }) {
		h.Removals = append(h.Removals, r)
	}
}

func (c *Controller) removalOf(n *corev1.Node, at time.Time, rule string) removal {
	r := removal{Time: at, Node: n.Name, Until: at}
	if i := slices.IndexFunc(c.Policy.Rules, func(r plan.Rule) bool { return r.Name == rule }); i >= 0 {
		r.Until = at.Add(time.Duration(c.Policy.Rules[i].Repair))
	}
	for _, l := range c.Policy.Limits {
		if v, ok := n.Labels[l.Label]; ok {
			if r.Labels == nil {
				r.Labels = map[string]string{}
			}
			r.Labels[l.Label] = v
		}
	}
	return r
}

func ruleOf(n *corev1.Node) string {
	rule, _, _ := strings.Cut(n.Annotations[Reason], ": ")
	return rule
}

// updateHistory adds what the nodes say, forgets what is over and saves the
// result if it is new.
func (c *Controller) updateHistory(ctx context.Context, members map[string]*member, now time.Time) error {
	if c.history == nil {
		h, err := c.readHistory(ctx)
		if err != nil {
			return fmt.Errorf("ConfigMap %s: %w", HistoryName, err)
		}
		c.history = h
	}
	h := c.history
	for _, m := range members {
		if !m.lastRemoved.IsZero() {
			h.add(c.removalOf(m.Node, m.lastRemoved, ruleOf(m.Node)))
		}
	}
	slices.SortFunc(h.Removals, func(a, b removal) int { // the breaker needs the oldest first
		return cmp.Or(a.Time.Compare(b.Time), cmp.Compare(a.Node, b.Node))
	})
	if !c.Apply { // a dry run has no marks on the nodes, only this list
		for _, r := range h.Removals {
			if m := members[r.Node]; m != nil {
				m.lastRemoved, m.out = r.Time, m.out || now.Before(r.Until)
			}
		}
		return nil
	}
	h.Removals = slices.DeleteFunc(h.Removals, func(r removal) bool {
		counts := c.Policy.Breaker != nil && r.Time.After(now.Add(-time.Duration(c.Policy.Breaker.Window)))
		return !counts && !now.Before(r.Until)
	})
	return c.saveHistory(ctx)
}

func (c *Controller) readHistory(ctx context.Context) (*history, error) {
	m, err := c.Client.CoreV1().ConfigMaps(c.Namespace).Get(ctx, HistoryName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return &history{}, nil
	}
	if err != nil {
		return nil, err
	}
	h := &history{saved: m}
	return h, json.Unmarshal([]byte(m.Data[historyKey]), h)
}

func (c *Controller) saveHistory(ctx context.Context) error {
	h, maps := c.history, c.Client.CoreV1().ConfigMaps(c.Namespace)
	text, err := json.Marshal(h)
	if err != nil {
		return err
	}
	empty := h.Since.IsZero() && len(h.Removals) == 0
	switch {
	case h.saved == nil && empty || h.saved != nil && h.saved.Data[historyKey] == string(text):
		return nil
	case h.saved == nil:
		h.saved, err = maps.Create(ctx, &corev1.ConfigMap{
			Name: HistoryName,
			Data: map[string]string{historyKey: string(text)},
		}, metav1.CreateOptions{FieldManager: "repairplan"})
	default:
		m := h.saved.DeepCopy() // with its resource version: another writer means a conflict
		m.Data = map[string]string{historyKey: string(text)}
		h.saved, err = maps.Update(ctx, m, metav1.UpdateOptions{FieldManager: "repairplan"})
	}
	if err != nil {
		c.history = nil // read it again
		return fmt.Errorf("ConfigMap %s: %w", HistoryName, err)
	}
	return nil
}

// breakerTripped looks for the ConfigMap. A person can also create it by hand
// to pause all repairs.
func (c *Controller) breakerTripped(ctx context.Context) (bool, error) {
	if c.wouldTrip {
		return true, nil
	}
	m, err := c.Client.CoreV1().ConfigMaps(c.Namespace).Get(ctx, BreakerName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read breaker: %w", err)
	}
	// Usually the history knows. Not if the controller died right after the trip.
	if t, err := time.Parse(time.RFC3339, m.Data[trippedAt]); err == nil && t.After(c.history.Since) {
		c.history.Since = t.UTC()
	}
	return true, nil
}

func (c *Controller) trip(ctx context.Context, now time.Time) error {
	if !c.Apply {
		c.wouldTrip = true
		c.Log.Info("the breaker would trip here and stop all repairs until a person resets it")
		return nil
	}
	_, err := c.Client.CoreV1().ConfigMaps(c.Namespace).Create(ctx, &corev1.ConfigMap{
		Name: BreakerName,
		Data: map[string]string{
			trippedAt: now.UTC().Format(time.RFC3339),
			"help":    "Too many nodes were repaired in a short time. Find the common cause, then delete this ConfigMap.",
		},
	}, metav1.CreateOptions{FieldManager: "repairplan"})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("save breaker: %w", err)
	}
	c.Log.Error("breaker tripped, no more repairs until a person deletes the ConfigMap",
		"namespace", c.Namespace, "configmap", BreakerName)
	c.history.Since = now.UTC().Truncate(time.Second)
	return c.saveHistory(ctx)
}
