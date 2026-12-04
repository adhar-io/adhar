// render-models writes Model XRs to stdout. With no arguments it writes the
// built-in catalog — the content of
// platform/stack/packages/ai/adhar-models/manifests/models.yaml:
//
//	go run ./platform/models/cmd/render-models > platform/stack/packages/ai/adhar-models/manifests/models.yaml
//
// With names (built-in entries or presets) it writes those, the first chat
// model answering local/default:
//
//	go run ./platform/models/cmd/render-models kimi gpt-oss
package main

import (
	"fmt"
	"os"

	"adhar-io/adhar/platform/models"
)

func main() {
	specs, def := models.Builtin(), models.DefaultModel
	if len(os.Args) > 1 {
		var entries []models.Entry
		for _, n := range os.Args[1:] {
			entries = append(entries, models.NameEntry(n))
		}
		var err error
		if specs, err = models.Resolve(entries, ""); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		def = ""
	}
	out, err := models.RenderXRs(specs, def)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err := os.Stdout.Write(out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
