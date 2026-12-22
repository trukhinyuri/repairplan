// Command google2011 turns the machine events of Google's 2011 cluster trace
// into a history for repairplan. The trace is public: see
// examples/google-2011/README.md. Run it from the root of the repository:
//
//	go run ./tools/google2011 part-00000-of-00001.csv.gz
package main

import (
	"compress/gzip"
	"encoding/csv"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/trukhinyuri/repairplan/internal/plan"
)

const (
	dir   = "examples/google-2011/"
	check = "MachineGone"
)

// The trace counts microseconds from ten minutes before its first day, which
// began on 2011-05-01 at 19:00 in New York.
var start = time.Date(2011, 5, 1, 22, 50, 0, 0, time.UTC)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: google2011 part-00000-of-00001.csv.gz")
	}
	if err := run(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func run(source string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	unzipped, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	history, machines, err := convert(unzipped)
	if err != nil {
		return err
	}
	fleet := fmt.Sprintf("# Every machine that the trace mentions.\ngroups:\n  - name: m\n    count: %d\n", machines)
	if err := os.WriteFile(dir+"fleet.yaml", []byte(fleet), 0o644); err != nil {
		return err
	}
	out, err := os.Create(dir + "history.jsonl.gz")
	if err != nil {
		return err
	}
	defer out.Close()
	z, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		return err
	}
	if err := history.Write(z); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	log.Printf("%d events, %d machines", len(history.Events), machines)
	return out.Close()
}

// convert reads the columns time, machine and event type. The types are 0 for
// "added", 1 for "removed" and 2 for "updated". A machine that is removed and
// added again was gone in between.
func convert(r io.Reader) (h plan.History, machines int, err error) {
	rows, err := csv.NewReader(r).ReadAll()
	if err != nil {
		return h, 0, err
	}
	type event struct {
		micros, machine int64
		kind            string
	}
	var all []event
	names := map[int64]string{}
	for i, row := range rows {
		micros, err1 := strconv.ParseInt(row[0], 10, 64)
		machine, err2 := strconv.ParseInt(row[1], 10, 64)
		if err1 != nil || err2 != nil {
			return h, 0, fmt.Errorf("row %d: want numbers, got %v", i+1, row)
		}
		names[machine] = ""
		all = append(all, event{micros, machine, row[2]})
	}
	// Machine ids are long. The fleet file is one line if they are numbered.
	for i, id := range slices.Sorted(maps.Keys(names)) {
		names[id] = fmt.Sprintf("m-%04d", i+1)
	}
	slices.SortStableFunc(all, func(a, b event) int { return int(a.micros - b.micros) })
	moment := func(micros int64) time.Time {
		return start.Add(time.Duration(micros) * time.Microsecond).Truncate(time.Second)
	}
	h.From, h.To = moment(all[0].micros), moment(all[len(all)-1].micros)
	gone := map[int64]bool{}
	for _, e := range all {
		status := ""
		switch {
		case e.kind == "1" && !gone[e.machine]:
			status = "unhealthy"
		case e.kind == "0" && gone[e.machine]:
			status = "healthy"
		default:
			continue
		}
		gone[e.machine] = status == "unhealthy"
		h.Events = append(h.Events, plan.Event{Time: moment(e.micros), Node: names[e.machine], Check: check, Status: status})
	}
	return h, len(names), nil
}
