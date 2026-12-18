// Command gussetvet runs Gusset's go/analysis analyzers (R5, R4, R1,
// Buffer.Bytes() lifetime/write-race, and Submit ticket collection).
//
// Use it either via `go vet -vettool`:
//
//	go vet -vettool=$(which gussetvet) ./...
//
// or directly on package patterns:
//
//	gussetvet ./...
package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/gusset/tools/gussetvet/analyzers"
	"golang.org/x/tools/go/analysis/multichecker"
)

func main() {
	// Support passing an absolute directory path directly (as install.sh does:
	// `gussetvet "$SRC/internal/ffi"`). When invoked via `go vet -vettool`,
	// go passes a .cfg file or -flags/-V=full, never a directory.
	if len(os.Args) == 2 && !strings.HasPrefix(os.Args[1], "-") && filepath.IsAbs(os.Args[1]) {
		if info, err := os.Stat(os.Args[1]); err == nil && info.IsDir() {
			if err := os.Chdir(os.Args[1]); err == nil {
				os.Args[1] = "."
			}
		}
	}
	multichecker.Main(analyzers.All()...)
}
