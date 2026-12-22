// Package engine finds the nodes a policy wants to repair and puts them in
// order. The replay and the controller both use it.
package engine

import (
	"cmp"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

// Condition is an active problem on a node.
type Condition struct {
	Check string
	Since time.Time
	// Broken is what an investigation found later. A live cluster does not
	// know it.
	Broken *bool
}

// Request is a node that a rule wants to repair now.
type Request struct {
	Node string
	Rule plan.Rule
	Cond Condition
	Due  time.Time
}

// Pick returns the most overdue rule for a node, or the first one of several
// that are equal. If a rule will be due later,
// next is the time to look again; otherwise next is zero.
//
// A problem that began before the last repair and is still there did not go
// away with it. A second repair would not help either, so Pick leaves it alone.
func Pick(rules []plan.Rule, node string, conditions []Condition, lastRepair, now time.Time) (req Request, ok bool, next time.Time) {
	for _, r := range rules {
		for _, c := range conditions {
			if r.Check != c.Check || !c.Since.After(lastRepair) {
				continue
			}
			due := c.Since.Add(time.Duration(r.For))
			if due.After(now) {
				if next.IsZero() || due.Before(next) {
					next = due
				}
				continue
			}
			if !ok || due.Before(req.Due) {
				req, ok = Request{Node: node, Rule: r, Cond: c, Due: due}, true
			}
		}
	}
	return req, ok, next
}

// Compare orders requests: the longest waiting node first, names break ties.
func Compare(a, b Request) int {
	return cmp.Or(a.Due.Compare(b.Due), cmp.Compare(a.Node, b.Node))
}
