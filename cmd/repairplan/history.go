package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/prometheus"
)

func runHistory(args []string, stdout, stderr io.Writer) (int, error) {
	f := flag.NewFlagSet("history", flag.ContinueOnError)
	f.SetOutput(stderr)
	address := f.String("prometheus", "", "`URL` of Prometheus, Thanos, Mimir or VictoriaMetrics, such as http://localhost:9090")
	last, step := plan.Duration(14*24*time.Hour), plan.Duration(time.Minute)
	f.Var(&last, "last", "how far to look back, such as 30d")
	f.Var(&step, "step", "time between samples, ideally the scrape interval")
	match := f.String("match", "", "label matchers that pick one cluster, such as 'cluster=\"prod\"'")
	header := http.Header{}
	f.Func("header", "HTTP header `\"Name: value\"`, such as \"X-Scope-OrgID: team\"", func(s string) error {
		name, value, ok := strings.Cut(s, ":")
		if !ok {
			return errors.New(`want "Name: value"`)
		}
		header.Add(name, strings.TrimSpace(value))
		return nil
	})
	tokenFile := f.String("token-file", "", "`file` with a bearer token, or with a complete Authorization value such as \"Basic dXNlcjpwYXNz\"")
	if err := f.Parse(args); err != nil {
		return exitError, err
	}
	switch s := time.Duration(step); {
	case f.NArg() > 0:
		return exitError, fmt.Errorf("unexpected argument %q", f.Arg(0))
	case *address == "":
		return exitError, errors.New("-prometheus is required")
	case s < time.Second || s > 5*time.Minute || s%time.Second != 0:
		// Prometheus itself looks back for five minutes and not longer.
		return exitError, errors.New("-step must be between 1s and 5m, in whole seconds")
	}
	var token string
	if *tokenFile != "" {
		text, err := os.ReadFile(*tokenFile)
		if err != nil {
			return exitError, err
		}
		if token = strings.TrimSpace(string(text)); token == "" {
			return exitError, fmt.Errorf("%s is empty", *tokenFile)
		}
		if !strings.Contains(token, " ") {
			token = "Bearer " + token
		}
	}
	client, err := prometheus.NewClient(*address, header, token)
	if err != nil {
		return exitError, err
	}
	now := time.Now()
	h, stats, err := client.History(now.Add(-time.Duration(last)), now, time.Duration(step), *match)
	if err != nil {
		return exitError, err
	}
	if err := describe(stderr, h, stats, last, step); err != nil {
		return exitError, err
	}
	if len(h.Events) == 0 {
		return exitError, errors.New("no problem began in this period, so there is nothing to replay: try a longer -last, or repairplan plan -outage")
	}
	return exitOK, h.Write(stdout)
}

// describe says what is in the history and how far to trust it.
func describe(w io.Writer, h plan.History, stats *prometheus.Stats, last, step plan.Duration) error {
	days := func(d time.Duration) string { return fmt.Sprintf("%.1f", d.Hours()/24) }
	const clock = "2006-01-02 15:04"
	fmt.Fprintf(w, "Data for %s of the last %s days: %s to %s UTC, up to %d nodes\n\n",
		days(h.To.Sub(h.From)-stats.NoData), days(time.Duration(last)), h.From.Format(clock), h.To.Format(clock), stats.Nodes)

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CHECK\tPROBLEMS\tHALF ENDED IN\t90% ENDED IN\tLONGEST\tNOT ENDED\tLEFT OUT")
	problems, leftOut, gone := 0, 0, 0
	for _, name := range slices.Sorted(maps.Keys(stats.Checks)) {
		c := stats.Checks[name]
		within := func(percent int) string {
			if len(c.Ended) == 0 {
				return "-"
			}
			return plan.Duration(c.Ended[(len(c.Ended)*percent+99)/100-1]).String()
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%d\t%d\n", name, c.Problems, within(50), within(90), within(100), c.Open, c.LeftOut)
		if name != plan.Cordoned {
			problems += c.Problems
		}
		leftOut += c.LeftOut
		gone += c.Gone
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	note := func(show bool, format string, args ...any) {
		if show {
			fmt.Fprintf(w, "  "+format+"\n", args...)
		}
	}
	fmt.Fprintln(w, "\nNotes")
	note(true, "Every time is up to %s plus the scrape interval late. Shorter problems can be missing.", step)
	note(problems < 10, "Fewer than 10 problems began in this period. A replay of so little data says little about a policy.")
	note(leftOut > 0, "Problems left out: %d. The node already had the problem when its data began, so the real start is unknown. This is common for new nodes. The replay treats these nodes as healthy.", leftOut)
	note(stats.NoData > 0, "Gaps in the data: %s in total. What happened then is unknown.", plan.Duration(stats.NoData))
	note(stats.Unsure > 0, "Problems that seem to start or end right after a gap: %d. The real time was earlier.", stats.Unsure)
	note(gone > 0, "Problems with no end because the node disappeared: %d. If nodes are replaced here, plan leaves these out, and real failures are undercounted.", gone)
	return nil
}
