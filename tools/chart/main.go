// Command chart draws the picture in the README from a real replay. Run it from
// the root of the repository: go run ./tools/chart
package main

import (
	"fmt"
	"log"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/sim"
)

const example = "examples/google-2011/"

func main() {
	points, err := replay(example)
	if err != nil {
		log.Fatal(err)
	}
	for name, colors := range themes {
		if err := os.WriteFile("docs/waiting-time-"+name+".svg", []byte(draw(points, colors)), 0o644); err != nil {
			log.Fatal(err)
		}
	}
}

// point is the cost of one waiting time, in node-hours.
type point struct {
	wait           time.Duration
	sick, inRepair float64
}

func (p point) lost() float64 { return p.sick + p.inRepair }

func replay(dir string) ([]point, error) {
	data, err := plan.LoadData(dir+"fleet.yaml", dir+"history.jsonl.gz")
	if err != nil {
		return nil, err
	}
	policy, err := plan.LoadPolicy(dir + "policy.yaml")
	if err != nil {
		return nil, err
	}
	var out []point
	for _, minutes := range []int{2, 3, 4, 5, 6, 7, 8, 10, 12, 14, 16, 18, 20, 25, 30, 35, 40, 50, 60, 80, 100, 120, 150, 180, 240, 300, 360, 480} {
		wait := time.Duration(minutes) * time.Minute
		policy.Rules[0].For = plan.Duration(wait)
		in, err := data.With(policy)
		if err != nil {
			return nil, err
		}
		r, err := sim.Run(in)
		if err != nil {
			return nil, err
		}
		out = append(out, point{wait, time.Duration(r.Sick).Hours(), time.Duration(r.InRepair).Hours()})
	}
	return out, nil
}

type theme struct{ surface, ink, soft, grid, axis, repair, sick string }

var themes = map[string]theme{
	"light": {"#ffffff", "#191919", "#666666", "#e7e7e7", "#c2c2c2", "#257de0", "#f47230"},
	"dark":  {"#0d1117", "#efefef", "#9c9c9c", "#262c36", "#474f5b", "#338ced", "#e76624"},
}

const (
	width, height            = 880, 450
	left, right, top, bottom = 64, 24, 112, 64
	maxY                     = 40000
)

func draw(points []point, c theme) string {
	first, last := points[0].wait, points[len(points)-1].wait
	x := func(d time.Duration) float64 { // a log scale: 2 minutes and 8 hours fit on one picture
		share := math.Log(float64(d)/float64(first)) / math.Log(float64(last)/float64(first))
		return left + share*(width-left-right)
	}
	y := func(v float64) float64 { return height - bottom - v/maxY*(height-top-bottom) }

	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	text := func(px, py float64, size int, color, anchor, s string) { // with a halo, so no line crosses it
		p(`<text x="%.1f" y="%.1f" font-size="%d" fill="%s" text-anchor="%s" stroke="%s" stroke-width="5" paint-order="stroke">%s</text>`, px, py, size, color, anchor, c.surface, s)
	}
	best := slices.MinFunc(points, func(a, b point) int { return int(a.lost() - b.lost()) })
	early := points[slices.IndexFunc(points, func(p point) bool { return p.wait == 5*time.Minute })]

	p(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" font-family="system-ui, -apple-system, 'Segoe UI', sans-serif" role="img" aria-labelledby="t d">`, width, height)
	p(`<title id="t">How long should a machine be gone before you repair it?</title>`)
	p(`<desc id="d">Node-hours lost by waiting time if a repair takes 4 hours. 5 minutes: %s. %s: %s, the lowest.</desc>`, thousands(early.lost()), words(best.wait), thousands(best.lost()))
	p(`<rect width="%d" height="%d" fill="%s"/>`, width, height, c.surface)
	p(`<text x="%d" y="34" font-size="20" font-weight="600" fill="%s">How long should a machine be gone before you repair it?</text>`, left, c.ink)
	text(left, 58, 14, c.soft, "start", "Node-hours lost by waiting time. 29 days of a real Google cluster with 12,583 machines. A repair takes 4 hours.")

	// Legend.
	for i, item := range []struct{ color, name string }{{c.sick, "sick, waiting for a repair"}, {c.repair, "in repair"}} {
		px := float64(left + i*210)
		p(`<rect x="%.1f" y="74" width="12" height="12" rx="3" fill="%s"/>`, px, item.color)
		text(px+18, 84.5, 13, c.soft, "start", item.name)
	}

	for v := 0; v <= maxY; v += 10000 {
		color := c.grid
		if v == 0 {
			color = c.axis
		}
		p(`<line x1="%d" x2="%d" y1="%.1f" y2="%.1f" stroke="%s"/>`, left, width-right, y(float64(v)), y(float64(v)), color)
		label := "0"
		if v > 0 {
			label = fmt.Sprintf("%dK", v/1000)
		}
		text(left-10, y(float64(v))+4, 12, c.soft, "end", label)
	}
	for _, d := range []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour} {
		text(x(d), height-bottom+20, 12, c.soft, "middle", words(d))
	}
	text(left+(width-left-right)/2, height-18, 13, c.soft, "middle", "how long a machine must be gone before its repair starts (rule setting “for”)")

	// Two areas, one on the other. Together they are the cost.
	var repair, total, back []string
	for _, q := range points {
		repair = append(repair, fmt.Sprintf("%.1f,%.1f", x(q.wait), y(q.inRepair)))
		total = append(total, fmt.Sprintf("%.1f,%.1f", x(q.wait), y(q.lost())))
	}
	back = slices.Clone(repair)
	slices.Reverse(back)
	p(`<path d="M%s L%s Z" fill="%s" fill-opacity="0.28"/>`, strings.Join(total, " L"), strings.Join(back, " L"), c.sick)
	p(`<path d="M%.1f,%.1f L%s L%.1f,%.1f Z" fill="%s" fill-opacity="0.28"/>`, x(first), y(0), strings.Join(repair, " L"), x(last), y(0), c.repair)
	p(`<path d="M%s" fill="none" stroke="%s" stroke-width="2" stroke-linejoin="round"/>`, strings.Join(repair, " L"), c.repair)
	p(`<path d="M%s" fill="none" stroke="%s" stroke-width="2.5" stroke-linejoin="round"/>`, strings.Join(total, " L"), c.ink)

	mark := func(q point, dx float64, anchor, bold, note string) {
		px, py := x(q.wait), y(q.lost())
		p(`<circle cx="%.1f" cy="%.1f" r="5.5" fill="%s" stroke="%s" stroke-width="2"/>`, px, py, c.ink, c.surface)
		p(`<text x="%.1f" y="%.1f" font-size="15" font-weight="600" fill="%s" text-anchor="%s" stroke="%s" stroke-width="5" paint-order="stroke">%s</text>`, px+dx, py-34, c.ink, anchor, c.surface, bold)
		text(px+dx, py-16, 13, c.soft, anchor, note)
	}
	mark(early, 8, "start", words(early.wait)+": "+thousands(early.lost()), "most machines were back before the repair would have finished")
	mark(best, 0, "middle", words(best.wait)+": "+thousands(best.lost()), "the lowest")
	end := points[len(points)-1]
	mark(end, 0, "end", words(end.wait)+": "+thousands(end.lost()), "broken machines wait too long")
	p(`</svg>`)
	return b.String()
}

func words(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%g h", d.Hours())
}

func thousands(v float64) string {
	n := int(math.Round(v))
	if n < 1000 {
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("%d,%03d", n/1000, n%1000)
}
