package sim

import (
	"testing"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

// A month of a real cluster with 12,583 machines and 17,817 events.
func BenchmarkGoogle(b *testing.B) {
	const dir = "../../examples/google-2011/"
	data, err := plan.LoadData(dir+"fleet.yaml", dir+"history.jsonl.gz")
	if err != nil {
		b.Fatal(err)
	}
	policy, err := plan.LoadPolicy(dir + "policy.yaml")
	if err != nil {
		b.Fatal(err)
	}
	in, err := data.With(policy)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := Run(in); err != nil {
			b.Fatal(err)
		}
	}
}
