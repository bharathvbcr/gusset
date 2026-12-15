// Command uniffi-bindgen-go-gusset generates typed Go clients, big-endian
// RustBuffer wire codecs, #cgo noescape/nocallback shims, and gussetvet
// export lists from a UniFFI UDL schema targeting the Gusset runtime contract.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/bharathvbcr/gusset/contrib/uniffi-bindgen-go-gusset/gen"
	"github.com/bharathvbcr/gusset/contrib/uniffi-bindgen-go-gusset/udl"
)

func main() {
	udlPath := flag.String("udl", "", "path to UniFFI .udl schema file (required)")
	outDir := flag.String("out", "", "output directory for generated Go files (required)")
	pkgName := flag.String("pkg", "", "Go package name (defaults to UDL namespace)")
	initFn := flag.String("init-fn", "", "C init export name (defaults to init_<namespace>_engine)")
	resetFn := flag.String("reset-fn", "", "C reset export name (defaults to reset_<namespace>_engine)")
	buildTag := flag.String("build-tag", "", "optional //go:build tag for engine_link.go")
	staticLibDir := flag.String("static-lib-dir", "", "optional directory for #cgo LDFLAGS: -L<dir> -lgusset")
	transportImport := flag.String("transport-import", "", "optional import path for external Transport/RustBuffer package")
	check := flag.Bool("check", false, "verify output directory matches freshly generated files without writing")
	flag.Parse()

	if *udlPath == "" || *outDir == "" {
		fmt.Fprintln(os.Stderr, "usage: uniffi-bindgen-go-gusset --udl <file.udl> --out <dir> [flags]")
		flag.PrintDefaults()
		os.Exit(2)
	}

	raw, err := os.ReadFile(*udlPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uniffi-bindgen-go-gusset: read %s: %v\n", *udlPath, err)
		os.Exit(1)
	}

	schema, err := udl.Parse(string(raw))
	if err != nil {
		fmt.Fprintf(os.Stderr, "uniffi-bindgen-go-gusset: parse %s: %v\n", *udlPath, err)
		os.Exit(1)
	}

	files, err := gen.Generate(schema, gen.Options{
		PackageName:     *pkgName,
		InitFn:          *initFn,
		ResetFn:         *resetFn,
		BuildTag:        *buildTag,
		StaticLibDir:    *staticLibDir,
		TransportImport: *transportImport,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "uniffi-bindgen-go-gusset: generate: %v\n", err)
		os.Exit(1)
	}

	if *check {
		var names []string
		for name := range files {
			names = append(names, name)
		}
		sort.Strings(names)
		drifted := false
		for _, name := range names {
			target := filepath.Join(*outDir, name)
			existing, err := os.ReadFile(target)
			if err != nil {
				fmt.Fprintf(os.Stderr, "uniffi-bindgen-go-gusset: missing generated file %s\n", target)
				drifted = true
				continue
			}
			if !bytes.Equal(existing, files[name]) {
				fmt.Fprintf(os.Stderr, "uniffi-bindgen-go-gusset: %s is out of date with %s\n", target, *udlPath)
				drifted = true
			}
		}
		if drifted {
			os.Exit(1)
		}
		fmt.Printf("uniffi-bindgen-go-gusset: %s is up to date (%d files)\n", *outDir, len(files))
		return
	}

	if err := gen.WriteFiles(*outDir, files); err != nil {
		fmt.Fprintf(os.Stderr, "uniffi-bindgen-go-gusset: write %s: %v\n", *outDir, err)
		os.Exit(1)
	}
	fmt.Printf("uniffi-bindgen-go-gusset: generated %d files into %s\n", len(files), *outDir)
}
