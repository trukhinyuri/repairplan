// Package scenario makes the example histories. They are synthetic and always
// the same, so the numbers in the documentation can be checked by a test.
package scenario

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

// The examples use one fleet: 1000 nodes, 20 in a rack.
const (
	fleetSize = 1000
	rackSize  = 20
	day       = 24 * time.Hour
)

var (
	midnight = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	start    = midnight.Add(10 * time.Hour) // of the trouble
)

// All returns the histories by name.
func All() map[string]plan.History {
	return map[string]plan.History{
		"rack-network-blip": rackNetworkBlip(),
		"slow-recovery":     slowRecovery(),
		"bad-check-release": badCheckRelease(),
		"real-gpu-failures": realGPUFailures(),
	}
}

// rackNetworkBlip: two rack switches lose their uplink for 12 minutes. Every
// node behind them looks dead and none is broken. One node in the first rack
// and two elsewhere have a real GPU fault at the same time.
func rackNetworkBlip() plan.History {
	r := rand.New(rand.NewPCG(1, 1))
	var h events
	for i := 2 * rackSize; i < 4*rackSize; i++ {
		at := start.Add(time.Duration(r.IntN(20)) * time.Second)
		h.add(at, i, "Ready=Unknown", false)
		h.clear(at.Add(12*time.Minute), i, "Ready=Unknown")
	}
	for _, i := range []int{45, 512, 903} {
		h.add(start.Add(time.Duration(2+r.IntN(5))*time.Minute), i, "GpuXid79", true)
	}
	return h.during(day)
}

// slowRecovery: 20 racks lose the network, and it comes back rack by rack, one
// every two minutes from minute 20. Three nodes elsewhere break for real.
func slowRecovery() plan.History {
	r := rand.New(rand.NewPCG(4, 4))
	var h events
	for rack := range 20 {
		back := start.Add(time.Duration(20+2*rack) * time.Minute)
		for i := rack * rackSize; i < (rack+1)*rackSize; i++ {
			h.add(start.Add(time.Duration(r.IntN(20))*time.Second), i, "Ready=Unknown", false)
			h.clear(back.Add(time.Duration(r.IntN(20))*time.Second), i, "Ready=Unknown")
		}
	}
	for n, i := range []int{512, 640, 903} {
		h.add(start.Add(time.Duration(5+10*n)*time.Minute), i, "GpuXid79", true)
	}
	return h.during(day)
}

// badCheckRelease: a new version of a health check reports memory errors that
// do not exist. It rolls out to 300 nodes, 10 a minute, and is rolled back
// after 45 minutes. Four nodes break for real while this goes on.
func badCheckRelease() plan.History {
	r := rand.New(rand.NewPCG(2, 2))
	order := r.Perm(fleetSize)
	var h events
	for n, i := range order[:300] {
		h.add(start.Add(time.Duration(n*6)*time.Second), i, "GpuMemoryErrors", false)
		h.clear(start.Add(45*time.Minute), i, "GpuMemoryErrors")
	}
	for n, i := range order[300:304] {
		h.add(start.Add(time.Duration(10+n*15)*time.Minute), i, "GpuXid79", true)
	}
	return h.during(day)
}

// realGPUFailures: 30 GPUs fail for real in one week. There is
// no false alarm here, so a limit can only make broken nodes wait.
func realGPUFailures() plan.History {
	r := rand.New(rand.NewPCG(3, 3))
	var h events
	for _, i := range r.Perm(fleetSize)[:30] {
		h.add(midnight.Add(time.Duration(r.IntN(7*24*60))*time.Minute), i, "GpuXid79", true)
	}
	return h.during(7 * day)
}

type events []plan.Event

func (h *events) add(at time.Time, node int, check string, broken bool) {
	*h = append(*h, plan.Event{Time: at, Node: name(node), Check: check, Status: "unhealthy", NodeBroken: &broken})
}

func (h *events) clear(at time.Time, node int, check string) {
	*h = append(*h, plan.Event{Time: at, Node: name(node), Check: check, Status: "healthy"})
}

func (h events) during(d time.Duration) plan.History {
	slices.SortStableFunc(h, func(a, b plan.Event) int { return a.Time.Compare(b.Time) })
	return plan.History{From: midnight, To: midnight.Add(d), Events: h}
}

func name(i int) string { return fmt.Sprintf("gpu-%04d", i+1) }
