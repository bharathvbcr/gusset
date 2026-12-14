package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/isolate"
)

func main() {
	pool := flag.Int("pool", runtime.GOMAXPROCS(0), "Gusset worker pool size")
	flag.Parse()
	if *pool < 1 {
		*pool = 1
	}
	if *pool > gusset.MaxPoolSize {
		*pool = gusset.MaxPoolSize
	}

	protoOut, err := isolate.ProtocolOut()
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolateworker: %v\n", err)
		os.Exit(1)
	}
	defer protoOut.Close()

	h, err := gusset.Open(gusset.WithPoolSize(*pool), gusset.WithDiagnosticEngine())
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolateworker: gusset.Open: %v\n", err)
		os.Exit(1)
	}
	defer h.Close()

	if err := isolate.Serve(os.Stdin, protoOut, h, *pool); err != nil {
		fmt.Fprintf(os.Stderr, "isolateworker: serve: %v\n", err)
		os.Exit(1)
	}
}
