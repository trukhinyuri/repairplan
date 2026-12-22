package sim

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/scenario"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const window = 6 * time.Hour

// Ten nodes g-0001..g-0010, five in a rack, watched for six hours. One rule: a
// check Bad that lasts a minute costs an hour of repair.
func input(t *testing.T, limits string, events ...plan.Event) *plan.Input {
	t.Helper()
	fleet, err := plan.ReadFleet(strings.NewReader("groups: [{name: g, count: 10, every: {rack: 5}}]"))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := plan.ReadPolicy(strings.NewReader("name: p\nrules: [{name: r, check: Bad, for: 1m, repair: 1h}]\n" + limits))
	if err != nil {
		t.Fatal(err)
	}
	history := plan.History{From: t0, To: t0.Add(window), Events: events}
	return &plan.Input{Data: &plan.Data{Fleet: fleet, History: history}, Policy: policy}
}

func event(after time.Duration, node int, status string, broken ...bool) plan.Event {
	e := plan.Event{Time: t0.Add(after), Node: fmt.Sprintf("g-%04d", node), Check: "Bad", Status: status}
	if len(broken) > 0 {
		e.NodeBroken = &broken[0]
	}
	return e
}

func run(t *testing.T, in *plan.Input) *Result {
	t.Helper()
	r, err := Run(in)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRuleWaitsForItsTime(t *testing.T) {
	r := run(t, input(t, "", event(0, 1, "unhealthy", true)))
	if len(r.Removals) != 1 || !r.Removals[0].Time.Equal(t0.Add(time.Minute)) {
		t.Fatalf("got %+v, want one removal after a minute", r.Removals)
	}
	if r.NotNeeded != 0 || r.Sick != Seconds(time.Minute) || r.InRepair != Seconds(time.Hour) || r.Lost != Seconds(61*time.Minute) {
		t.Errorf("got %+v", r)
	}
}

func TestShortProblemIsIgnored(t *testing.T) {
	r := run(t, input(t, "",
		event(0, 1, "unhealthy"), event(50*time.Second, 1, "healthy"),
		event(55*time.Second, 1, "unhealthy"), event(100*time.Second, 1, "healthy")))
	if len(r.Removals) != 0 {
		t.Errorf("two short problems must not add up to a long one: %+v", r.Removals)
	}
}

func TestEventsOfOneMomentAreSeenTogether(t *testing.T) {
	limits := "limits: [{label: rack, max: 1, count: unhealthy}]"
	r := run(t, input(t, limits,
		event(0, 1, "unhealthy"), event(time.Minute, 2, "unhealthy"),
		event(2*time.Minute, 1, "healthy"), event(2*time.Minute, 2, "healthy")))
	if len(r.Removals) != 0 {
		t.Errorf("node 2 fails at the moment node 1 is due, so the rack must be blocked: %+v", r.Removals)
	}
	if r.Held["rack limit"] != 1 {
		t.Errorf("held = %v", r.Held)
	}
}

func TestHeldNodeIsRepairedLater(t *testing.T) {
	r := run(t, input(t, "limits: [{max: 1}]", event(0, 1, "unhealthy", true), event(0, 2, "unhealthy", true)))
	if len(r.Removals) != 2 || r.FleetPeak.Out != 1 {
		t.Fatalf("got %+v", r)
	}
	if got := r.Removals[1]; got.Node != "g-0002" || got.Waited != Seconds(time.Hour) {
		t.Errorf("got %+v, want g-0002 after an hour of waiting", got)
	}
	if len(r.Waiting) != 0 || r.LongestWait != Seconds(time.Hour) {
		t.Errorf("got %+v", r)
	}
}

func TestBreaker(t *testing.T) {
	events := []plan.Event{event(0, 1, "unhealthy", false), event(0, 2, "unhealthy", true), event(0, 3, "unhealthy", true)}

	r := run(t, input(t, "breaker: {max: 1, window: 5m}", events...))
	if !slices.Equal(r.BreakerTrips, []time.Time{t0.Add(time.Minute)}) || r.NotNeeded != 1 || !slices.Equal(r.Waiting, []string{"g-0002", "g-0003"}) {
		t.Errorf("nobody resets the breaker, so the broken nodes wait: %+v", r)
	}

	r = run(t, input(t, "breaker: {max: 1, window: 5m, resetAfter: 30m}", events...))
	want := []time.Time{t0.Add(time.Minute), t0.Add(31 * time.Minute)}
	if !slices.Equal(r.BreakerTrips, want) || len(r.Removals) != 3 || !r.Removals[2].Time.Equal(t0.Add(61*time.Minute)) {
		t.Errorf("each reset lets one more node through: %+v", r)
	}
}

// Maintenance is not repair, but it uses up the same limits.
func TestCordonedNodes(t *testing.T) {
	cordon := func(after time.Duration, node int, status string) plan.Event {
		return as(plan.Cordoned, event(after, node, status))
	}
	t.Run("a person's node is left alone", func(t *testing.T) {
		r := run(t, input(t, "", cordon(0, 1, "unhealthy"), event(time.Minute, 1, "unhealthy")))
		if len(r.Removals) != 0 || r.Lost != 0 || len(r.UnmatchedChecks) != 0 {
			t.Errorf("got %+v", r)
		}
	})
	t.Run("it counts against the limits", func(t *testing.T) {
		r := run(t, input(t, "limits: [{max: 1}]",
			cordon(0, 1, "unhealthy"), event(0, 2, "unhealthy"), cordon(2*time.Hour, 1, "healthy")))
		if len(r.Removals) != 1 || !r.Removals[0].Time.Equal(t0.Add(2*time.Hour)) {
			t.Errorf("got %+v, want a repair when node 1 is back", r.Removals)
		}
	})
	t.Run("still sick when it comes back", func(t *testing.T) {
		r := run(t, input(t, "", event(0, 1, "unhealthy"), cordon(30*time.Second, 1, "unhealthy"), cordon(time.Hour, 1, "healthy")))
		if len(r.Removals) != 1 || !r.Removals[0].Time.Equal(t0.Add(time.Hour)) || r.Sick != Seconds(30*time.Second) {
			t.Errorf("got %+v, want a repair at once after an hour", r)
		}
	})
	t.Run("a repair by hand does not mean that the node was fine", func(t *testing.T) {
		r := run(t, input(t, "", event(0, 1, "unhealthy"),
			cordon(10*time.Minute, 1, "unhealthy"), event(20*time.Minute, 1, "healthy"), cordon(30*time.Minute, 1, "healthy")))
		if len(r.Removals) != 1 || !r.Removals[0].Needed() {
			t.Errorf("got %+v, want a repair that was needed", r.Removals)
		}
	})
	t.Run("the time with a person is not waiting", func(t *testing.T) {
		r := run(t, input(t, "limits: [{max: 5}]", event(0, 1, "unhealthy"), cordon(30*time.Second, 1, "unhealthy"), cordon(3*time.Hour, 1, "healthy")))
		if len(r.Removals) != 1 || r.Removals[0].Waited != 0 || r.LongestWait != 0 {
			t.Errorf("got %+v, want a repair without waiting", r)
		}
	})
	t.Run("it is not in repair", func(t *testing.T) {
		r := run(t, input(t, "limits: [{label: rack, max: 5}]", cordon(0, 1, "unhealthy"), cordon(0, 2, "unhealthy"), event(0, 3, "unhealthy")))
		if r.FleetPeak.Out != 1 || r.LabelPeaks[0].Out != 1 || r.LabelPeaks[0].Size != 5 {
			t.Errorf("got %+v and %+v, want one node in repair", r.FleetPeak, r.LabelPeaks)
		}
	})
	t.Run("cordoned during the repair and after it", func(t *testing.T) {
		r := run(t, input(t, "limits: [{max: 1}]", event(0, 1, "unhealthy"),
			cordon(30*time.Minute, 1, "unhealthy"), event(40*time.Minute, 2, "unhealthy"), cordon(3*time.Hour, 1, "healthy")))
		if len(r.Removals) != 2 || !r.Removals[1].Time.Equal(t0.Add(3*time.Hour)) {
			t.Errorf("got %+v, want node 2 only when the person gives node 1 back", r.Removals)
		}
	})
}

func TestNoiseDuringRepairIsIgnored(t *testing.T) {
	r := run(t, input(t, "", event(0, 1, "unhealthy"), event(10*time.Minute, 1, "healthy"), event(11*time.Minute, 1, "unhealthy")))
	if len(r.Removals) != 1 {
		t.Errorf("got %d removals, want 1", len(r.Removals))
	}
}

func TestACheckWithoutARuleIsReportedAndNotCounted(t *testing.T) {
	r := run(t, input(t, "limits: [{max: 1, count: unhealthy}]", as("Disk", event(0, 1, "unhealthy")), event(0, 2, "unhealthy")))
	if !reflect.DeepEqual(r.UnmatchedChecks, []string{"Disk"}) {
		t.Errorf("got %v", r.UnmatchedChecks)
	}
	if len(r.Removals) != 1 {
		t.Errorf("%d removals, want 1: Disk must not count against the limit", len(r.Removals))
	}
}

func TestSameInputSameResult(t *testing.T) {
	fleet, err := plan.ReadFleet(strings.NewReader("groups: [{name: gpu, count: 1000, every: {rack: 20, power: 100, job: 250}}]"))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := plan.ReadPolicy(strings.NewReader("name: p\nrules: [{name: a, check: GpuXid79, for: 5m, repair: 1h}, {name: b, check: GpuMemoryErrors, for: 5m, repair: 1h}, {name: c, check: Ready=Unknown, for: 5m, repair: 1h}]\nlimits: [{label: rack, max: 3}, {max: 5%}]"))
	if err != nil {
		t.Fatal(err)
	}
	for name, history := range scenario.All() {
		in := &plan.Input{Data: &plan.Data{Fleet: fleet, History: history}, Policy: policy}
		first := run(t, in)
		for range 5 {
			if again := run(t, in); !reflect.DeepEqual(first, again) {
				t.Fatalf("%s: two replays differ", name)
			}
		}
	}
}

func TestNothingHoldsACordonedNode(t *testing.T) {
	cordon := event(30*time.Second, 1, "unhealthy")
	cordon.Check = plan.Cordoned
	r := run(t, input(t, "limits: [{max: 1}]", event(0, 1, "unhealthy"), cordon))
	if len(r.Removals) != 0 || len(r.Held) != 0 {
		t.Errorf("a person has the node, so no limit holds it: %+v", r)
	}
}

func TestLongestWaitingNodeGoesFirst(t *testing.T) {
	r := run(t, input(t, "limits: [{max: 1}]",
		event(0, 1, "unhealthy"), event(time.Second, 9, "unhealthy"), event(2*time.Second, 2, "unhealthy")))
	var order []string
	for _, x := range r.Removals {
		order = append(order, x.Node)
	}
	if want := []string{"g-0001", "g-0009", "g-0002"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestRepairClearsTheProblem(t *testing.T) {
	r := run(t, input(t, "", event(0, 1, "unhealthy", true), event(3*time.Hour, 1, "unhealthy", true)))
	if len(r.Removals) != 2 || r.Lost != Seconds(2*61*time.Minute) {
		t.Errorf("a second fault after a repair is a new fault: %d removals, %v lost", len(r.Removals), time.Duration(r.Lost))
	}
}

func TestRepairWasNotNeeded(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		name   string
		broken *bool
		back   time.Duration // the node becomes healthy by itself; 0 means never
		needed bool
	}{
		{"back before the repair is done", nil, 30 * time.Minute, false},
		{"back at the moment the repair is done", nil, 61 * time.Minute, false},
		{"back later", nil, 2 * time.Hour, true},
		{"never back", nil, 0, true},
		{"back, but an investigation found a fault", &yes, 30 * time.Minute, true},
		{"never back, but an investigation found nothing", &no, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			first := event(0, 1, "unhealthy")
			first.NodeBroken = c.broken
			events := []plan.Event{first}
			if c.back > 0 {
				events = append(events, event(c.back, 1, "healthy"))
			}
			r := run(t, input(t, "", events...)) // removed after 1m, repaired after 61m
			if len(r.Removals) != 1 || r.Removals[0].Needed() != c.needed || (r.NotNeeded == 0) != c.needed {
				t.Fatalf("got %+v, want needed=%v", r, c.needed)
			}
		})
	}
}

func as(check string, e plan.Event) plan.Event { e.Check = check; return e }

// twoChecks is a policy with a rule for Bad and a rule for Other.
func twoChecks(t *testing.T, events ...plan.Event) *plan.Input {
	t.Helper()
	in := input(t, "", events...)
	other := in.Policy.Rules[0]
	other.Name, other.Check = "other", "Other"
	in.Policy.Rules = append(in.Policy.Rules, other)
	return in
}

func TestOtherChecksDoNotHideARecovery(t *testing.T) {
	other := event(5*time.Minute, 1, "unhealthy")
	other.Check = "NobodyAsked"
	r := run(t, input(t, "", event(0, 1, "unhealthy"), other, event(10*time.Minute, 1, "healthy")))
	if r.NotNeeded != 1 {
		t.Errorf("the node was back after 10 minutes, so its repair was not needed: %+v", r.Removals)
	}
}

func TestTwoProblemsMustBothGoAway(t *testing.T) {
	for _, c := range []struct {
		name   string
		events []plan.Event
		needed bool
	}{
		{"one stays", []plan.Event{event(10*time.Minute, 1, "healthy")}, true},
		{"both go", []plan.Event{event(10*time.Minute, 1, "healthy"), as("Other", event(20*time.Minute, 1, "healthy"))}, false},
		{"one turns into the other at the same moment", []plan.Event{
			as("Other", event(10*time.Minute, 1, "healthy")),
			event(20*time.Minute, 1, "healthy"), as("Other", event(20*time.Minute, 1, "unhealthy")),
		}, true},
		{"a check without a rule at the same moment", []plan.Event{
			event(10*time.Minute, 1, "healthy"), as("Other", event(10*time.Minute, 1, "healthy")), as("Disk", event(10*time.Minute, 1, "healthy")),
		}, false},
		{"a check without a rule does not matter", []plan.Event{
			as("Disk", event(5*time.Minute, 1, "unhealthy")),
			event(10*time.Minute, 1, "healthy"), as("Other", event(20*time.Minute, 1, "healthy")),
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			events := append([]plan.Event{event(0, 1, "unhealthy"), as("Other", event(0, 1, "unhealthy"))}, c.events...)
			r := run(t, twoChecks(t, events...))
			if len(r.Removals) != 1 || r.Removals[0].Needed() != c.needed {
				t.Errorf("got %+v, want needed=%v", r.Removals, c.needed)
			}
		})
	}
}

func TestLostTime(t *testing.T) {
	const never = "limits: [{max: 0}]"
	for _, c := range []struct {
		name   string
		limits string
		events []plan.Event
		lost   time.Duration
		wait   time.Duration
		left   []string
	}{
		{"sick, then in repair", "", []plan.Event{event(0, 1, "unhealthy")}, 61 * time.Minute, 0, nil},
		{"back before the rule is due", "", []plan.Event{event(0, 1, "unhealthy"), event(30*time.Second, 1, "healthy")}, 30 * time.Second, 0, nil},
		{"held, then back", never, []plan.Event{event(0, 1, "unhealthy"), event(time.Hour, 1, "healthy")}, time.Hour, 59 * time.Minute, nil},
		{"held until the end", never, []plan.Event{event(0, 1, "unhealthy"), event(10*time.Minute, 2, "unhealthy")},
			2*window - 10*time.Minute, window - time.Minute, []string{"g-0001", "g-0002"}},
		{"not due at the end", never, []plan.Event{event(window-30*time.Second, 1, "unhealthy")}, 30 * time.Second, 0, nil},
		{"a repair that is not done at the end", "", []plan.Event{event(window-30*time.Minute, 1, "unhealthy")}, 30 * time.Minute, 0, nil},
		{"due at the last moment", "", []plan.Event{event(window-time.Minute, 1, "unhealthy")}, time.Minute, 0, nil},
		{"a false alarm costs nothing until the repair", "", []plan.Event{event(0, 1, "unhealthy", false)}, time.Hour, 0, nil},
		{"a held false alarm costs nothing", never, []plan.Event{event(0, 1, "unhealthy", false), event(time.Hour, 1, "healthy")}, 0, 0, nil},
		{"two problems on one node count once", never, []plan.Event{
			event(0, 1, "unhealthy"), as("Other", event(10*time.Minute, 1, "unhealthy")),
			event(20*time.Minute, 1, "healthy"), as("Other", event(30*time.Minute, 1, "healthy")),
		}, 30 * time.Minute, 19 * time.Minute, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := twoChecks(t, c.events...)
			in.Policy.Limits = input(t, c.limits).Policy.Limits
			r := run(t, in)
			if r.Lost != Seconds(c.lost) || r.LongestWait != Seconds(c.wait) || !slices.Equal(r.Waiting, c.left) {
				t.Errorf("lost %v, waited %v, left %v; want %v, %v, %v",
					time.Duration(r.Lost), time.Duration(r.LongestWait), r.Waiting, c.lost, c.wait, c.left)
			}
		})
	}
}

func TestTheLastNodesAfterAnOutageAreLeftAlone(t *testing.T) {
	var events []plan.Event
	for node := 1; node <= 5; node++ { // the whole rack goes down and comes back, one node a minute
		events = append(events, event(0, node, "unhealthy"))
	}
	for node := 1; node <= 5; node++ {
		events = append(events, event(time.Duration(9+node)*time.Minute, node, "healthy"))
	}
	limit := "limits: [{label: rack, max: 2, count: unhealthy%s}]"
	if r := run(t, input(t, fmt.Sprintf(limit, ""), events...)); r.NotNeeded != 2 {
		t.Errorf("without healthyFor: %d repairs were not needed, want the last 2 nodes", r.NotNeeded)
	}
	if r := run(t, input(t, fmt.Sprintf(limit, ", healthyFor: 5m"), events...)); len(r.Removals) != 0 {
		t.Errorf("with healthyFor: %+v, want no repairs", r.Removals)
	}

	// A node that is really broken goes as soon as the others have settled.
	events = events[:len(events)-1]
	r := run(t, input(t, fmt.Sprintf(limit, ", healthyFor: 5m"), events...))
	if len(r.Removals) != 1 || !r.Removals[0].Time.Equal(t0.Add(17*time.Minute)) {
		t.Errorf("got %+v, want g-0005 at minute 17, when only one other node still counts", r.Removals)
	}
}

func TestTheOwnRepairIsNotAWait(t *testing.T) {
	// A second problem starts during the repair, comes from outside and is still
	// there afterwards. No limit holds the node, so it never waits.
	r := run(t, input(t, "", event(0, 1, "unhealthy", true),
		plan.Event{Time: t0.Add(30 * time.Minute), Node: "g-0001", Check: "Bad", Status: "unhealthy", NodeBroken: new(false)}))
	for _, x := range r.Removals {
		if x.Waited != 0 {
			t.Errorf("the repair at %s waited %s", x.Time, time.Duration(x.Waited))
		}
	}
	if r.LongestWait != 0 {
		t.Errorf("longest wait %s", time.Duration(r.LongestWait))
	}
}
