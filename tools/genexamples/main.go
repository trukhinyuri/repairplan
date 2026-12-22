// Command genexamples writes the example histories. Run it from the root of
// the repository: go run ./tools/genexamples
package main

import (
	"log"
	"os"
	"path/filepath"

	"github.com/trukhinyuri/repairplan/internal/scenario"
)

func main() {
	for name, history := range scenario.All() {
		f, err := os.Create(filepath.Join("examples", name+".jsonl"))
		if err != nil {
			log.Fatal(err)
		}
		if err := history.Write(f); err != nil {
			log.Fatal(err)
		}
		if err := f.Close(); err != nil {
			log.Fatal(err)
		}
	}
}
