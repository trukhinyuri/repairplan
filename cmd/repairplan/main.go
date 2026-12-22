// Command repairplan shows what a node repair policy would have done to a
// fleet, before the policy is switched on.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/report"
	"github.com/trukhinyuri/repairplan/internal/sim"
)

const usage = `repairplan replays past health events against a node repair policy.

Usage:
  repairplan history -prometheus URL [-last 14d] > history.jsonl
  repairplan plan    -fleet F -history H -policy P [-o text|json] [-actions N]
  repairplan compare -fleet F -history H -policy P1 -policy P2 ...
  repairplan sweep   -fleet F -history H -policy P -vary SETTING=V1,V2,...
  repairplan version

"history" reads past node problems from Prometheus (kube-state-metrics).
"plan" shows what one policy would have done. "compare" puts several policies
side by side. "sweep" tries many values of one setting, for example
-vary limits.rack.max=1,2,5% or -vary rules.unreachable.for=5m,10m,30m.

No history yet? Ask what happens when one rack or zone loses the network, with
-outage LABEL=DURATION instead of -history:
  -outage topology.kubernetes.io/zone=15m

The fleet can be the output of "kubectl get nodes -o json", and a policy can be
a Medik8s NodeHealthCheck.

Exit codes: 0 if every policy meets its "expect", 2 if one does not, 1 on an
error. "sweep" is for exploring and returns 0 even if every value fails.
`

const (
	exitOK = iota
	exitError
	exitFail
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitError
	}
	var (
		code int
		err  error
	)
	switch args[0] {
	case "history":
		code, err = runHistory(args[1:], stdout, stderr)
	case "plan":
		code, err = runPlan(args[1:], stdout, stderr)
	case "compare":
		code, err = runCompare(args[1:], stdout, stderr)
	case "sweep":
		code, err = runSweep(args[1:], stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, version())
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
	default:
		err = fmt.Errorf("unknown command %q, try: repairplan help", args[0])
	}
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitError
	}
	return code
}

// options are the flags that every command has.
type options struct {
	*flag.FlagSet
	fleet, history string
	policies       []string
	outage         *plan.Outage
	repair         plan.Duration
}

func newOptions(command string, stderr io.Writer) *options {
	o := &options{FlagSet: flag.NewFlagSet(command, flag.ContinueOnError)}
	o.SetOutput(stderr)
	o.StringVar(&o.fleet, "fleet", "", `fleet file, or the output of "kubectl get nodes -o json"`)
	o.StringVar(&o.history, "history", "", "health events (JSON Lines, can be gzipped)")
	o.Func("outage", "use instead of -history: the biggest group with this label loses the network, `LABEL=DURATION`", func(s string) error {
		label, value, _ := strings.Cut(s, "=")
		var d plan.Duration
		if err := d.Set(value); err != nil || label == "" || d == 0 {
			return errors.New("want LABEL=DURATION, such as rack=15m")
		}
		o.outage = &plan.Outage{Label: label, For: time.Duration(d)}
		return nil
	})
	o.Func("repair", "how long every repair takes, overriding the policy, as a `DURATION`", func(s string) error {
		if err := o.repair.Set(s); err != nil {
			return err
		}
		if o.repair == 0 {
			return errors.New("must be longer than zero")
		}
		return nil
	})
	o.Func("policy", "repair policy (YAML)", func(s string) error {
		o.policies = append(o.policies, s)
		return nil
	})
	return o
}

// replays reads the files. "many" says whether more than one policy makes sense.
func (o *options) replays(args []string, many bool) (*replays, error) {
	if err := o.Parse(args); err != nil {
		return nil, err
	}
	switch {
	case o.NArg() > 0:
		return nil, fmt.Errorf("unexpected argument %q", o.Arg(0))
	case o.fleet == "" || len(o.policies) == 0:
		return nil, errors.New("-fleet and -policy are required")
	case (o.history == "") == (o.outage == nil):
		return nil, errors.New("give either -history or -outage")
	case len(o.policies) > 1 && !many:
		return nil, fmt.Errorf("%s takes one policy, use compare for several", o.Name())
	}
	r := &replays{options: o}
	var err error
	if o.outage != nil {
		r.fleet, err = plan.LoadFleet(o.fleet)
	} else {
		r.data, err = plan.LoadData(o.fleet, o.history)
	}
	return r, err
}

// replays runs policies on the same past.
type replays struct {
	*options
	data  *plan.Data // nil for an outage
	fleet plan.Fleet
}

func (r *replays) policy(path string) (*plan.Policy, error) {
	p, err := plan.LoadPolicy(path)
	if err == nil && r.repair > 0 {
		p.SetRepair(r.repair)
	}
	return p, err
}

func (r *replays) run(p *plan.Policy) (*plan.Input, *sim.Result, error) {
	data := r.data
	if r.outage != nil {
		h, err := r.outage.History(p, r.fleet)
		if err != nil {
			return nil, nil, err
		}
		if data, err = plan.NewData(r.fleet, h); err != nil {
			return nil, nil, err
		}
	}
	in, err := data.With(p)
	if err != nil {
		return nil, nil, err
	}
	res, err := sim.Run(in)
	return in, res, err
}

func runPlan(args []string, stdout, stderr io.Writer) (int, error) {
	o := newOptions("plan", stderr)
	format := o.String("o", "text", "output format: text or json")
	actions := o.Int("actions", 5, "how many repairs to list")
	r, err := o.replays(args, false)
	if err != nil {
		return exitError, err
	}
	if *format != "text" && *format != "json" {
		return exitError, fmt.Errorf("unknown format %q", *format)
	}
	policy, err := r.policy(o.policies[0])
	if err != nil {
		return exitError, err
	}
	in, res, err := r.run(policy)
	if err != nil {
		return exitError, err
	}
	failures := report.Failures(in, res)
	if *format == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(struct {
			*sim.Result
			Warnings []string `json:"warnings"`
			Verdict  string   `json:"verdict"` // pass, fail or none
			Failures []string `json:"failures"`
			// PolicySHA256 ties the report to one version of the file. It is
			// empty if -repair changed the policy.
			PolicySHA256 string `json:"policy_sha256"`
		}{res, report.Warnings(in, res), report.Verdict(in, res), failures, policy.SHA256})
		return codeFor(failures), err
	}
	return codeFor(failures), report.Text(stdout, in, res, *actions)
}

func runCompare(args []string, stdout, stderr io.Writer) (int, error) {
	o := newOptions("compare", stderr)
	r, err := o.replays(args, true)
	if err != nil {
		return exitError, err
	}
	table := report.Table{Header: "POLICY"}
	var failures []string
	for _, name := range o.policies {
		policy, err := r.policy(name)
		if err != nil {
			return exitError, err
		}
		in, res, err := r.run(policy)
		if err != nil {
			return exitError, err
		}
		table.Add(policy.Name, in, res)
		failures = append(failures, report.Failures(in, res)...)
	}
	return codeFor(failures), table.Write(stdout)
}

func runSweep(args []string, stdout, stderr io.Writer) (int, error) {
	o := newOptions("sweep", stderr)
	vary := o.String("vary", "", "what to change, as SETTING=V1,V2,...")
	r, err := o.replays(args, false)
	if err != nil {
		return exitError, err
	}
	// The last "=", because the name of a rule can be Ready=Unknown.
	i := strings.LastIndex(*vary, "=")
	if i <= 0 || i == len(*vary)-1 {
		return exitError, errors.New("-vary must look like limits.rack.max=1,2,5%")
	}
	setting, values := (*vary)[:i], (*vary)[i+1:]
	table := report.Table{Header: setting}
	for value := range strings.SplitSeq(values, ",") {
		policy, err := r.policy(o.policies[0])
		if err != nil {
			return exitError, err
		}
		if err := policy.Set(setting, value); err != nil {
			return exitError, err
		}
		in, res, err := r.run(policy)
		if err != nil {
			return exitError, err
		}
		table.Add(value, in, res)
	}
	return exitOK, table.Write(stdout)
}

// version is the one of the module, or "(devel)" for a local build.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		return info.Main.Version
	}
	return "unknown"
}

func codeFor(failures []string) int {
	if len(failures) > 0 {
		return exitFail
	}
	return exitOK
}
