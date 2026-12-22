// Package report turns a replay result into text for people and a verdict for CI.
package report

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/sim"
)

// Failures lists the expectations the result does not meet.
func Failures(in *plan.Input, r *sim.Result) []string {
	out := []string{}
	e := in.Policy.Expect
	if e == (plan.Expect{}) {
		return out
	}
	// Whoever repairs nothing makes no mistake, and would always pass.
	if _, blocked, _ := in.Policy.Check(in.Fleet); blocked != "" {
		out = append(out, blocked)
	}
	if e.MaxOut != nil {
		if limit := e.MaxOut.Of(r.Nodes); r.FleetPeak.Out > limit {
			out = append(out, fmt.Sprintf("nodes in repair at the same time: %d, allowed %d", r.FleetPeak.Out, limit))
		}
	}
	if e.MaxNotNeeded != nil {
		if limit := e.MaxNotNeeded.Of(len(r.Removals)); r.NotNeeded > limit {
			out = append(out, fmt.Sprintf("repairs that were not needed: %d, allowed %d", r.NotNeeded, limit))
		}
	}
	if e.MaxWait != nil {
		if limit := time.Duration(*e.MaxWait); time.Duration(r.LongestWait) > limit {
			out = append(out, fmt.Sprintf("longest wait for a repair: %s, allowed %s", short(r.LongestWait), plan.Duration(limit)))
		}
	}
	return out
}

// Verdict is "pass" or "fail", or "none" if the policy expects nothing.
func Verdict(in *plan.Input, r *sim.Result) string {
	switch {
	case in.Policy.Expect == plan.Expect{}:
		return "none"
	case len(Failures(in, r)) > 0:
		return "fail"
	default:
		return "pass"
	}
}

// Warnings lists things that make the result less useful than it looks.
func Warnings(in *plan.Input, r *sim.Result) []string {
	notes, _, _ := in.Policy.Check(in.Fleet) // an error came up earlier, in Data.With
	out := append([]string{}, notes...)      // empty and not null in JSON
	if n := len(in.UnknownNodes); n > 0 {
		out = append(out, fmt.Sprintf("Nodes in the history that are not in the fleet: %d (%s). Events ignored: %d. If these nodes were replaced under a new name, real failures are missing here.", n, few(in.UnknownNodes), in.UnknownEvents))
	}
	if n := cordoned(in); n > 0 {
		text := fmt.Sprintf("Nodes that people cordoned in this time: %d. While a node is cordoned, it counts toward the limits and is not repaired.", n)
		if in.Policy.Medik8s {
			text += " The real NodeHealthCheck controller ignores cordons, so it can repair more nodes than this replay."
		}
		out = append(out, text)
	}
	if names := untested(in); len(names) > 0 {
		out = append(out, fmt.Sprintf("Rules not tested, because their check never fails in this history: %s", strings.Join(names, ", ")))
	}
	for _, c := range r.UnmatchedChecks {
		out = append(out, fmt.Sprintf("no rule covers the check %q", c))
	}
	unknown := 0
	for _, x := range r.Removals {
		if x.NodeBroken == nil {
			unknown++
		}
	}
	if unknown > 0 {
		out = append(out, "The history does not say which nodes were really broken. A repair counts as not needed if the node was back before the repair would have finished. That includes nodes that people repaired at the time, so the real number can be lower, and the best waiting time shorter.")
	}
	return out
}

// untested lists the rules whose check never fails. One of them may be a typo.
func untested(in *plan.Input) (names []string) {
	seen := map[string]bool{}
	for _, e := range in.History.Events {
		seen[e.Check] = seen[e.Check] || e.Status == "unhealthy"
	}
	for _, r := range in.Policy.Rules {
		if !seen[r.Check] {
			names = append(names, r.Name)
		}
	}
	return names
}

// cordoned counts the nodes that people took out of service.
func cordoned(in *plan.Input) int {
	nodes := map[string]bool{}
	for _, e := range in.History.Events {
		if e.Check == plan.Cordoned && e.Status == "unhealthy" {
			nodes[e.Node] = true
		}
	}
	return len(nodes)
}

// Text writes the report for one policy.
func Text(w io.Writer, in *plan.Input, r *sim.Result, showActions int) error {
	p := &printer{w: w}
	line := func(title, format string, args ...any) { p.f("  %-17s "+format+"\n", append([]any{title}, args...)...) }

	p.f("Policy %q on %d nodes, %s to %s UTC\n\n", r.Policy, r.Nodes, clock(r.From), clock(r.To))
	line("Repairs", "%d, %d of them not needed", len(r.Removals), r.NotNeeded)
	line("Most in repair", "%s", peak(r.FleetPeak))
	for _, k := range r.LabelPeaks {
		line("Worst "+k.Label, "%s, %s", cmp.Or(k.Group, "nodes without this label"), peak(k))
	}
	line("Node-hours lost", "%s: %s in repair and %s sick", hours(r.Lost), hours(r.InRepair), hours(r.Sick))
	if limited(in.Policy) {
		line("Longest wait", "%s", short(r.LongestWait))
		line("Still waiting", "%s", count(r.Waiting))
	}
	for _, reason := range slices.Sorted(maps.Keys(r.Held)) {
		line("Held back", "%s, by the %s", many(r.Held[reason], "node"), reason)
	}
	for _, t := range r.BreakerTrips {
		line("Breaker", "stopped all repairs at %s", clock(t))
	}

	if n := min(showActions, len(r.Removals)); n > 0 {
		p.f("\nFirst %s\n", many(n, "repair"))
		for _, a := range r.Removals[:n] {
			p.f("  %s  %s  %s%s\n", clock(a.Time), a.Node, a.Check, verdict(a))
		}
	}
	p.notes(Warnings(in, r))
	if v := Verdict(in, r); v != "none" {
		p.f("\n%s\n", strings.ToUpper(v))
	} else {
		p.f("\nNo verdict: the policy has no \"expect\"\n")
	}
	for _, x := range Failures(in, r) {
		p.f("  %s\n", x)
	}
	return p.err
}

// Table compares replays of the same history, one row each.
type Table struct {
	Header string // of the first column
	rows   []row
}

type row struct {
	name string
	in   *plan.Input
	res  *sim.Result
}

// Add adds a row.
func (t *Table) Add(name string, in *plan.Input, r *sim.Result) {
	t.rows = append(t.rows, row{name, in, r})
}

// Write writes the table. It leaves out columns that say nothing.
func (t *Table) Write(w io.Writer) error {
	limits := t.any(func(x row) bool { return limited(x.in.Policy) })
	columns := []struct {
		title string
		show  bool
		cell  func(row) string
	}{
		{t.Header, true, func(x row) string { return x.name }},
		{"REPAIRS", true, func(x row) string { return strconv.Itoa(len(x.res.Removals)) }},
		{"NOT NEEDED", true, func(x row) string { return strconv.Itoa(x.res.NotNeeded) }},
		{"MOST IN REPAIR", true, func(x row) string { return strconv.Itoa(x.res.FleetPeak.Out) }},
		{"LONGEST WAIT", limits, func(x row) string { return short(x.res.LongestWait) }},
		{"STILL WAITING", limits, func(x row) string { return strconv.Itoa(len(x.res.Waiting)) }},
		{"NODE-HOURS LOST", true, func(x row) string { return hours(x.res.Lost) }},
		{"BREAKER", t.any(func(x row) bool { return x.in.Policy.Breaker != nil }), breaker},
		{"RESULT", t.any(func(x row) bool { return x.in.Policy.Expect != plan.Expect{} }), result},
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	p := &printer{w: tw}
	line := func(cell func(i int) string) {
		sep := ""
		for i := range columns {
			if columns[i].show {
				p.f("%s%s", sep, cell(i))
				sep = "\t"
			}
		}
		p.f("\n")
	}
	line(func(i int) string { return columns[i].title })
	for _, x := range t.rows {
		line(func(i int) string { return columns[i].cell(x) })
	}
	if p.err != nil {
		return p.err
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	p.w = w
	p.notes(t.notes())
	return p.err
}

// notes says which row a note is about, unless it is about all of them.
func (t *Table) notes() (out []string) {
	rows := map[string][]string{}
	for _, x := range t.rows {
		for _, n := range Warnings(x.in, x.res) {
			if rows[n] == nil {
				out = append(out, n)
			}
			rows[n] = append(rows[n], x.name)
		}
	}
	for i, n := range out {
		if len(rows[n]) < len(t.rows) {
			out[i] = strings.Join(rows[n], ", ") + ": " + n
		}
	}
	return out
}

func (t *Table) any(f func(row) bool) bool { return slices.ContainsFunc(t.rows, f) }

// limited reports whether anything in the policy can make a node wait.
func limited(p *plan.Policy) bool { return len(p.Limits) > 0 || p.Breaker != nil }

func breaker(x row) string {
	switch n := len(x.res.BreakerTrips); {
	case x.in.Policy.Breaker == nil:
		return "-"
	case n == 0:
		return "ok"
	case n == 1:
		return "tripped"
	default:
		return fmt.Sprintf("tripped %d times", n)
	}
}

func result(x row) string {
	if v := Verdict(x.in, x.res); v != "none" {
		return strings.ToUpper(v)
	}
	return "-"
}

// printer remembers the first write error, so the report code stays readable.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) f(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, args...)
	}
}

func (p *printer) notes(notes []string) {
	for i, n := range notes {
		if i == 0 {
			p.f("\nNotes\n")
		}
		p.f("  %s\n", n)
	}
}

// few names the first three.
func few(names []string) string {
	if len(names) > 3 {
		return strings.Join(names[:3], ", ") + ", ..."
	}
	return strings.Join(names, ", ")
}

func count(names []string) string {
	if len(names) == 0 {
		return "0 nodes"
	}
	return many(len(names), "node") + ": " + few(names)
}

// many writes "1 node" or "2 nodes".
func many(n int, thing string) string {
	if n != 1 {
		thing += "s"
	}
	return fmt.Sprintf("%d %s", n, thing)
}

func clock(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") }

func hours(d sim.Seconds) string { return fmt.Sprintf("%.0f", time.Duration(d).Hours()) }

func short(d sim.Seconds) string { return plan.Duration(d).String() }

func peak(k sim.Peak) string {
	if k.Out == 0 {
		return "0"
	}
	return fmt.Sprintf("%d of %d nodes at %s", k.Out, k.Size, clock(k.Time))
}

func verdict(x sim.Removal) string {
	switch {
	case x.Needed():
		return ""
	case x.NodeBroken != nil:
		return "  not needed: the node was healthy"
	default:
		return "  not needed: back after " + short(*x.BackAfter)
	}
}
