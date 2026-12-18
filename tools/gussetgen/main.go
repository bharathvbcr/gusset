// Command gussetgen parses a Rust module annotated with #[gusset::service] and
// generates matching Go client bindings, typed error mappings, bounded binary
// codecs, deterministic nonzero opcodes, and #cgo noescape/nocallback init shims.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	inPath := flag.String("in", "", "path to Rust source file containing #[gusset::service]")
	outPath := flag.String("out", "", "path to write generated Go file (stdout if omitted)")
	pkgName := flag.String("pkg", "", "Go package name for generated file")
	buildTag := flag.String("build-tag", "", "optional //go:build constraint for generated file")
	flag.Parse()

	if *inPath == "" || *pkgName == "" {
		fmt.Fprintln(os.Stderr, "usage: gussetgen -in <rust_file> -pkg <go_pkg> [-out <go_file>] [-build-tag <tag>]")
		os.Exit(2)
	}

	src, err := os.ReadFile(*inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gussetgen: read %s: %v\n", *inPath, err)
		os.Exit(1)
	}

	svc, err := parseService(string(src))
	if err != nil {
		fmt.Fprintf(os.Stderr, "gussetgen: parse %s: %v\n", *inPath, err)
		os.Exit(1)
	}

	generated, err := generateGo(svc, *pkgName, *buildTag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gussetgen: generate: %v\n", err)
		os.Exit(1)
	}

	if *outPath == "" {
		_, _ = os.Stdout.Write(generated)
		return
	}
	if err := os.WriteFile(*outPath, generated, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gussetgen: write %s: %v\n", *outPath, err)
		os.Exit(1)
	}
}
