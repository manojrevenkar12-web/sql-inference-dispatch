// sid runs the study behind sql-inference-dispatch.
//
//	sid dev        run every design on the dev worlds; prints the summary hash
//	sid heldout    the one held-out run (refuses a second time)
//	sid claims     check the pre-registered claims against the latest results
//	sid readme     regenerate README.md and docs/charts from results/
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/manojrevenkar12-web/sql-inference-dispatch/internal/lab"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: sid dev|heldout|claims|readme")
		os.Exit(2)
	}
	p := lab.Paths{Root: "."}
	switch os.Args[1] {
	case "dev":
		out, err := lab.Dev(p)
		must(err)
		fmt.Printf("dev hash %s\n", out.Hash)
	case "heldout":
		h, err := lab.RunHeldout(p)
		if errors.Is(err, lab.ErrLocked) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		must(err)
		fmt.Printf("held-out: %d of %d claims held\n", h.Held, h.Total)
	case "claims":
		res, err := lab.CheckLatest(p)
		must(err)
		b, _ := json.MarshalIndent(res, "", " ")
		fmt.Println(string(b))
	case "readme":
		must(lab.WriteReadme(p))
	default:
		fmt.Fprintln(os.Stderr, "unknown command", os.Args[1])
		os.Exit(2)
	}
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
