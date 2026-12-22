package engine

import (
	"testing"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

func TestPick(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	wait := func(minutes int) plan.Duration { return plan.Duration(time.Duration(minutes) * time.Minute) }
	rules := []plan.Rule{
		{Name: "slow", Check: "Disk", For: wait(30)},
		{Name: "medium", Check: "Net", For: wait(10)},
		{Name: "same", Check: "GPU", For: wait(10)},
		{Name: "fast", Check: "Memory", For: wait(5)},
	}
	for name, c := range map[string]struct {
		since    map[string]int // the minute when a check began to fail
		repaired int
		want     string
		next     int
	}{
		"healthy":                          {},
		"not yet":                          {since: map[string]int{"Net": 15}, next: 25},
		"exactly now":                      {since: map[string]int{"Net": 10}, want: "medium"},
		"the most overdue rule wins":       {since: map[string]int{"Net": 5, "Memory": 1}, want: "fast"},
		"also if it comes first":           {since: map[string]int{"Net": 1, "Memory": 14}, want: "medium"},
		"the first rule wins a tie":        {since: map[string]int{"Net": 5, "GPU": 5}, want: "medium"},
		"the next of two":                  {since: map[string]int{"Disk": 5, "Net": 15, "Memory": 19}, next: 24},
		"one now, one later":               {since: map[string]int{"Disk": 5, "Net": 5}, want: "medium", next: 35},
		"unknown checks are not a problem": {since: map[string]int{"Fan": 0}},
		"a repair did not help":            {since: map[string]int{"Net": 5}, repaired: 5},
		"a new problem after a repair":     {since: map[string]int{"Net": 6, "Memory": 5}, repaired: 5, want: "medium"},
	} {
		var conditions []Condition
		for check, minute := range c.since {
			conditions = append(conditions, Condition{Check: check, Since: at(minute)})
		}
		var lastRepair, next time.Time
		if c.repaired > 0 {
			lastRepair = at(c.repaired)
		}
		if c.next > 0 {
			next = at(c.next)
		}
		r, ok, gotNext := Pick(rules, "n", conditions, lastRepair, at(20))
		if r.Rule.Name != c.want || ok != (c.want != "") || !gotNext.Equal(next) {
			t.Errorf("%s: got rule %q and look again at %v, want %q and %v", name, r.Rule.Name, gotNext, c.want, next)
		}
	}
}
