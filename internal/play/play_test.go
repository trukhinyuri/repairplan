package play

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const examples = "../../examples/"

func open(t *testing.T, history string) *Session {
	t.Helper()
	f, err := os.Open(examples + "fleet.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h, err := os.Open(examples + history)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s, err := Open(f, h)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A NodeHealthCheck rounds its limit up. The text after a change does not.
func TestAChangedNodeHealthCheckFitsItsText(t *testing.T) {
	s := open(t, "slow-recovery.jsonl")
	check, err := os.ReadFile(examples + "policies/node-health-check.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, share := range []string{"7%", "33%"} {
		text := regexp.MustCompile(`\d+%`).ReplaceAllString(string(check), share)
		moved, err := s.Run(Request{Policy: text, Set: map[string]string{"rules.Ready=Unknown.for": "6m"}})
		if err != nil {
			t.Fatal(err)
		}
		again, err := s.Run(Request{Policy: moved.Policy})
		if err != nil {
			t.Fatal(err)
		}
		if moved.Repairs != again.Repairs || moved.Result.Lost != again.Result.Lost {
			t.Errorf("%s: %d repairs, but %d for the text on the page", share, moved.Repairs, again.Repairs)
		}
	}
}

func TestRun(t *testing.T) {
	s := open(t, "rack-network-blip.jsonl")
	perRack, err := os.ReadFile(examples + "policies/per-rack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.Run(Request{Policy: string(perRack)})
	if err != nil {
		t.Fatal(err)
	}
	if first.Policy != string(perRack) {
		t.Error("a policy that nobody changed must keep its comments")
	}
	if !first.Expects || len(first.Failures) > 0 || first.Repairs != 3 {
		t.Errorf("got %d repairs, failures %v; want 3 and none", first.Repairs, first.Failures)
	}

	// Three sliders move. The new text must give the same answer by itself.
	all := map[string]string{"limits.rack.max": "100%", "limits.fleet.max": "100%", "breaker.max": "100%"}
	moved, err := s.Run(Request{Policy: string(perRack), Set: all})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(moved.Settings, Setting{"limits.rack.max", "100%"}) {
		t.Errorf("the setting did not change: %v", moved.Settings)
	}
	if moved.Repairs <= first.Repairs || len(moved.Failures) == 0 {
		t.Errorf("without limits: %d repairs, failures %v; want more than %d and a failure", moved.Repairs, moved.Failures, first.Repairs)
	}
	again, err := s.Run(Request{Policy: moved.Policy})
	if err != nil {
		t.Fatal(err)
	}
	if again.Repairs != moved.Repairs || again.Result.Lost != moved.Result.Lost {
		t.Error("the text of the changed policy gives another answer")
	}

	if _, err := s.Run(Request{Policy: "rules: 5"}); err == nil {
		t.Error("a bad policy must be an error")
	}
	if _, err := s.Run(Request{Policy: string(perRack), Set: map[string]string{"limits.rack.max": "two"}}); err == nil {
		t.Error("a bad value must be an error")
	}
}

func TestTheTimelineKeepsThePeaks(t *testing.T) {
	policy, err := os.ReadFile(examples + "policies/no-limits.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, history := range []string{"rack-network-blip.jsonl", "slow-recovery.jsonl", "bad-check-release.jsonl", "real-gpu-failures.jsonl"} {
		a, err := open(t, history).Run(Request{Policy: string(policy)})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := slices.Max(a.Timeline.Out), a.Result.FleetPeak.Out; got != want {
			t.Errorf("%s: the timeline shows %d nodes out, the report says %d", history, got, want)
		}
	}
}

func TestOpenReportsBadFiles(t *testing.T) {
	good := `{"time":"2026-01-01T00:00:00Z","node":"a","check":"X","status":"unhealthy"}`
	for name, c := range map[string][2]string{
		"fleet":             {"nodes: 5", good},
		"history":           {"nodes: [{name: a}]", "not json"},
		"no node in common": {"nodes: [{name: b}]", good},
	} {
		if _, err := Open(strings.NewReader(c[0]), strings.NewReader(c[1])); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
