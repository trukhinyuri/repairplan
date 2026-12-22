package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/scenario"
)

var update = flag.Bool("update", false, "rewrite the expected reports in examples/")

const (
	examples = "../../examples/"
	google   = examples + "google-2011/"
)

func exec(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func args(command, history string, policies ...string) []string {
	a := []string{command, "-fleet", examples + "fleet.yaml", "-history", examples + history + ".jsonl"}
	for _, p := range policies {
		a = append(a, "-policy", examples+"policies/"+p+".yaml")
	}
	return a
}

// The example histories in the repository come from the generator.
func TestExampleHistoriesAreCurrent(t *testing.T) {
	for name, history := range scenario.All() {
		var want bytes.Buffer
		if err := history.Write(&want); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(examples + name + ".jsonl")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want.Bytes()) {
			t.Errorf("%s is out of date, run: go run ./tools/genexamples", name)
		}
	}
}

// Reports must match the saved ones, and the documentation must quote them.
func TestReports(t *testing.T) {
	var docs strings.Builder
	pages, err := filepath.Glob("../../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range append(pages, "../../README.md", google+"README.md") {
		text, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		docs.Write(text)
	}
	all := []string{"no-limits", "twenty-percent", "one-at-a-time", "five-nodes", "per-rack"}
	for _, c := range []struct {
		file string
		args []string
		code int
	}{
		{"rack-network-blip.txt", args("compare", "rack-network-blip", all...), exitFail},
		{"slow-recovery.txt", args("compare", "slow-recovery", all...), exitFail},
		{"bad-check-release.txt", args("compare", "bad-check-release", all...), exitFail},
		{"real-gpu-failures.txt", args("compare", "real-gpu-failures", all...), exitFail},
		{"plan.txt", args("plan", "rack-network-blip", "twenty-percent"), exitFail},
		{"one-limit.txt", append(args("sweep", "slow-recovery", "twenty-percent"), "-vary", "limits.fleet.max=1%,5%,10%,20%,30%,50%"), exitOK},
		{"google-2011.txt", []string{
			"sweep", "-fleet", google + "fleet.yaml", "-history", google + "history.jsonl.gz", "-policy", google + "policy.yaml",
			"-vary", "rules.gone.for=5m,10m,20m,35m,1h,2h,4h,8h",
		}, exitOK},
	} {
		t.Run(c.file, func(t *testing.T) {
			code, got, stderr := exec(c.args...)
			if code != c.code || stderr != "" {
				t.Errorf("exit code %d, want %d; stderr: %s", code, c.code, stderr)
			}
			file := filepath.Join(examples, "expected", c.file)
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
				t.Errorf("the report changed; if that is right, run: go test ./cmd/repairplan -update\n%s", got)
			}
			if !strings.Contains(docs.String(), strings.TrimSpace(got)) {
				t.Error("no page of the documentation quotes this report")
			}
		})
	}
}

func TestJSON(t *testing.T) {
	code, out, _ := exec(append(args("plan", "rack-network-blip", "per-rack"), "-o", "json")...)
	if code != exitOK {
		t.Errorf("exit code %d, want 0", code)
	}
	var got struct {
		Needless *int      `json:"not_needed"`
		Removals []any     `json:"removals"`
		Failures []string  `json:"failures"`
		Waiting  *[]string `json:"waiting"`
		Warnings []string  `json:"warnings"`
		Verdict  string    `json:"verdict"`
		SHA256   string    `json:"policy_sha256"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Needless == nil || len(got.Removals) == 0 || got.Failures == nil || got.Waiting == nil || got.Warnings == nil || got.Verdict != "pass" || len(got.SHA256) != 64 {
		t.Errorf("missing fields: %+v", got)
	}
}

// Terraform installs a policy if the report has the hash of the file. A replay
// with other repair times must not pass for it.
func TestReportWithAnotherRepairTimeHasNoHash(t *testing.T) {
	_, out, _ := exec(append(args("plan", "rack-network-blip", "per-rack"), "-o", "json", "-repair", "1m")...)
	if !strings.Contains(out, `"policy_sha256": ""`) {
		t.Error("the report claims to be about the policy in the file")
	}
}

// The numbers come from the NodeHealthCheck controller itself, v5.8.1: it saw
// the same nodes and events through a fake API with a virtual clock.
func TestNodeHealthCheckLikeTheRealOne(t *testing.T) {
	text, err := os.ReadFile(examples + "policies/node-health-check.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for limit, want := range map[string][2]int{ // repairs, not needed
		"minHealthy: 51%":  {42, 39},
		"maxUnhealthy: 1%": {9, 6},
		"maxUnhealthy: 1%\n  stormCooldownDuration: 10m": {3, 0},
	} {
		file := filepath.Join(t.TempDir(), "policy.yaml")
		if err := os.WriteFile(file, bytes.Replace(text, []byte("minHealthy: 51%"), []byte(limit), 1), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, stderr := exec("plan", "-fleet", examples+"fleet.yaml", "-history", examples+"rack-network-blip.jsonl", "-policy", file, "-repair", "20m", "-o", "json")
		var got struct {
			Removals  []any
			NotNeeded int `json:"not_needed"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil || code != exitOK {
			t.Fatalf("%s: exit code %d, %v, %s", limit, code, err, stderr)
		}
		if len(got.Removals) != want[0] || got.NotNeeded != want[1] {
			t.Errorf("%s: %d repairs, %d not needed; want %v", limit, len(got.Removals), got.NotNeeded, want)
		}
	}
}

func TestOutageNeedsNoHistory(t *testing.T) {
	a := []string{"-fleet", examples + "fleet.yaml", "-outage", "rack=12m", "-policy", examples + "policies/no-limits.yaml"}
	if code, out, _ := exec(append([]string{"plan"}, a...)...); code != exitFail || !strings.Contains(out, "20, 20 of them not needed") {
		t.Errorf("exit code %d\n%s", code, out)
	}
	if code, out, _ := exec(append([]string{"sweep", "-vary", "rules.unreachable.for=5m,30m"}, a...)...); code != exitOK || !strings.Contains(out, "\n30m") {
		t.Errorf("exit code %d\n%s", code, out)
	}
}

// Everybody copies the policies from the documentation.
func TestPoliciesInTheDocumentation(t *testing.T) {
	found := 0
	for _, page := range []string{"../../README.md", "../../docs/policy.md"} {
		text, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range strings.Split(string(text), "```yaml\n")[1:] {
			block, _, _ = strings.Cut(block, "```")
			if !strings.Contains(block, "rules:") {
				continue
			}
			found++
			if _, err := plan.ReadPolicy(strings.NewReader(block)); err != nil {
				t.Errorf("%s: %v\n%s", page, err, block)
			}
		}
	}
	if found != 2 {
		t.Errorf("found %d policies, want 2", found)
	}
}

// The first commands in the README, for a cluster with zones and no history.
func TestCloudPolicy(t *testing.T) {
	code, out, stderr := exec("plan", "-fleet", "testdata/zones.yaml", "-outage", "topology.kubernetes.io/zone=15m", "-policy", examples+"policies/cloud.yaml")
	if code != exitOK || !strings.Contains(out, "PASS") {
		t.Errorf("exit code %d\n%s%s", code, out, stderr)
	}
}

func TestVersion(t *testing.T) {
	if code, out, _ := exec("version"); code != exitOK || strings.TrimSpace(out) == "" {
		t.Errorf("exit code %d, output %q", code, out)
	}
}

// The names of these rules have an equals sign.
func TestSweepOfANodeHealthCheck(t *testing.T) {
	code, out, stderr := exec(append(args("sweep", "rack-network-blip", "node-health-check"), "-vary", "rules.Ready=Unknown.for=5m,15m")...)
	if code != exitOK || !strings.Contains(out, "\n15m ") {
		t.Errorf("exit code %d\n%s%s", code, out, stderr)
	}
}

// An outage has only healthy nodes, so "never repair" would be perfect.
func TestAPolicyThatNeverRepairsFails(t *testing.T) {
	text, err := os.ReadFile(examples + "policies/cloud.yaml")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "never.yaml")
	if err := os.WriteFile(file, bytes.Replace(text, []byte("max: 2"), []byte("max: 0"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := exec("plan", "-fleet", "testdata/zones.yaml", "-outage", "topology.kubernetes.io/zone=15m", "-policy", file)
	if code != exitFail || !strings.Contains(out, "FAIL\n  the limit 0 per topology.kubernetes.io/zone") {
		t.Errorf("exit code %d\n%s", code, out)
	}
}

func TestBadCommandLines(t *testing.T) {
	good := args("plan", "rack-network-blip", "no-limits")
	for name, a := range map[string][]string{
		"nothing":       {},
		"unknown":       {"apply"},
		"no files":      {"plan"},
		"two policies":  args("plan", "rack-network-blip", "no-limits", "per-rack"),
		"bad format":    append(append([]string{}, good...), "-o", "xml"),
		"two pasts":     append(append([]string{}, good...), "-outage", "rack=1h"),
		"bad outage":    append(append([]string{}, good...), "-outage", "rack"),
		"outage nobody": {"plan", "-fleet", examples + "fleet.yaml", "-outage", "zone=1h", "-policy", examples + "policies/no-limits.yaml"},
		"no repair":     append(append([]string{}, good...), "-repair", "0s"),
		"extra word":    append(append([]string{}, good...), "now"),
		"missing file":  args("plan", "no-such-history", "no-limits"),
		"no address":    {"history"},
		"long step":     {"history", "-prometheus", "http://localhost:1", "-step", "10m"},
		"nobody there":  {"history", "-prometheus", "http://localhost:1"},
		"unknown label": {"plan", "-fleet", "testdata/no-rack.yaml", "-history", examples + "rack-network-blip.jsonl", "-policy", examples + "policies/per-rack.yaml"},
	} {
		if code, _, stderr := exec(a...); code != exitError || stderr == "" {
			t.Errorf("%s: exit code %d, stderr %q; want 1 and a message", name, code, stderr)
		}
	}
	if code, out, _ := exec("help"); code != exitOK || !strings.Contains(out, "Usage") {
		t.Error("help must print the usage and succeed")
	}
	if code, _, _ := exec("plan", "-h"); code != exitOK {
		t.Error("plan -h must succeed")
	}
}
