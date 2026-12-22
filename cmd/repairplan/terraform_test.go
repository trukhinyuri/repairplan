package main

import (
	"os"
	"testing"
)

// The tests of the Terraform module use real reports.
func TestTerraformReportsAreCurrent(t *testing.T) {
	for policy, file := range map[string]string{
		"per-rack":      "../../deploy/terraform/tests/pass.json",
		"one-at-a-time": "../../deploy/terraform/tests/fail.json",
	} {
		_, got, _ := exec(append(args("plan", "rack-network-blip", policy), "-o", "json")...)
		if *update {
			if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s is out of date, run: go test ./cmd/repairplan -run Terraform -update", file)
		}
	}
}
