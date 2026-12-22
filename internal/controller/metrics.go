package controller

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Metrics tell a person when the controller needs one.
type Metrics struct {
	tripped, inRepair, overdue, lastPass prometheus.Gauge
	waiting                              *prometheus.GaugeVec
	removals                             *prometheus.CounterVec
}

// NewMetrics registers the metrics.
func NewMetrics(r prometheus.Registerer) *Metrics {
	f := promauto.With(r)
	gauge := func(name, help string) prometheus.Gauge {
		return f.NewGauge(prometheus.GaugeOpts{Name: "repairplan_" + name, Help: help})
	}
	return &Metrics{
		tripped:  gauge("breaker_tripped", "1 while all repairs are stopped. Delete the ConfigMap repairplan-breaker to go on."),
		inRepair: gauge("nodes_in_repair", "Nodes that the controller cordoned and that are still out of service."),
		overdue:  gauge("nodes_overdue", "Nodes in repair for longer than the policy expects."),
		lastPass: gauge("last_pass_timestamp_seconds", "When the controller last checked all nodes without an error. 0 on the replica that waits."),
		waiting: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "repairplan_nodes_waiting", Help: "Nodes with a problem that are not repaired, by the reason.",
		}, []string{"reason"}),
		removals: f.NewCounterVec(prometheus.CounterOpts{
			Name: "repairplan_removals_total", Help: "Nodes taken out of service, by rule. A dry run counts what it would do.",
		}, []string{"rule"}),
	}
}

func (c *Controller) countNodes(members map[string]*member, now time.Time) {
	inRepair, overdue := 0, 0
	for _, m := range members {
		if _, ours := m.Annotations[RemovedAt]; !ours || !m.out {
			continue
		}
		inRepair++
		if now.After(c.removalOf(m.Node, m.lastRemoved, ruleOf(m.Node)).Until) {
			overdue++
		}
	}
	c.Metrics.inRepair.Set(float64(inRepair))
	c.Metrics.overdue.Set(float64(overdue))
	for reason, n := range c.waiting {
		c.Metrics.waiting.WithLabelValues(reason).Set(float64(n))
	}
}
