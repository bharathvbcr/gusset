// Command uniffi-bindgen-go generates Go bindings and Rust Gusset scaffolding
// from Rust domain crates annotated with #[uniffi::export].
//
// Usage:
//
//	go run ./tools/uniffi-bindgen-go --transport gusset \
//	  --source examples/uniffi_bindgen_go/rust/src/lib.rs \
//	  --go-out examples/uniffi_bindgen_go \
//	  --go-package uniffi_bindgen_go \
//	  --rust-out examples/uniffi_bindgen_go/rust/src/scaffolding_gen.rs \
//	  --namespace uniffi_bindgen_go \
//	  --init-symbol init_uniffi_engine \
//	  --build-tag gusset_uniffi_engine
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "uniffi-bindgen-go: %v\n", err)
		os.Exit(1)
	}
}

type config struct {
	transport  string
	source     string
	goOut      string
	goPackage  string
	rustOut    string
	namespace  string
	initSymbol string
	buildTag   string
	check      bool
}

func run(args []string) error {
	fs := flag.NewFlagSet("uniffi-bindgen-go", flag.ContinueOnError)
	var cfg config
	fs.StringVar(&cfg.transport, "transport", "", "transport backend to generate (supported: gusset)")
	fs.StringVar(&cfg.source, "source", "", "path to Rust source file with #[uniffi::export] items")
	fs.StringVar(&cfg.goOut, "go-out", "", "output directory for generated Go bindings")
	fs.StringVar(&cfg.goPackage, "go-package", "", "Go package name (defaults to --go-out base name)")
	fs.StringVar(&cfg.rustOut, "rust-out", "", "output file path for generated Rust scaffolding")
	fs.StringVar(&cfg.namespace, "namespace", "", "UniFFI component namespace (used for deterministic opcode)")
	fs.StringVar(&cfg.initSymbol, "init-symbol", "", "C init symbol name (defaults to init_<namespace>_engine)")
	fs.StringVar(&cfg.buildTag, "build-tag", "", "optional Go build tag for engine_link.go")
	fs.BoolVar(&cfg.check, "check", false, "verify generated files match disk without writing")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if cfg.transport != "gusset" {
		return fmt.Errorf("unsupported --transport %q (expected \"gusset\")", cfg.transport)
	}
	if cfg.source == "" {
		return fmt.Errorf("--source is required")
	}
	if cfg.goOut == "" && cfg.rustOut == "" {
		return fmt.Errorf("at least one of --go-out or --rust-out is required")
	}
	if cfg.goPackage == "" && cfg.goOut != "" {
		cfg.goPackage = filepath.Base(filepath.Clean(cfg.goOut))
	}
	if cfg.namespace == "" {
		if cfg.goPackage != "" {
			cfg.namespace = cfg.goPackage
		} else {
			cfg.namespace = "uniffi_component"
		}
	}
	if cfg.initSymbol == "" {
		cfg.initSymbol = "init_" + cfg.namespace + "_engine"
	}

	var combined strings.Builder
	for _, p := range strings.Split(cfg.source, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		srcBytes, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read source %s: %w", p, err)
		}
		combined.Write(srcBytes)
		combined.WriteByte('\n')
	}

	meta, err := parseRustSource(combined.String(), cfg.namespace, cfg.initSymbol)
	if err != nil {
		return fmt.Errorf("parse %s: %w", cfg.source, err)
	}

	files := map[string][]byte{}
	if cfg.goOut != "" {
		goFiles, err := generateGoFiles(meta, cfg.goPackage, cfg.buildTag)
		if err != nil {
			return fmt.Errorf("generate Go bindings: %w", err)
		}
		for name, content := range goFiles {
			files[filepath.Join(cfg.goOut, name)] = content
		}
	}
	if cfg.rustOut != "" {
		rustCode, err := generateRustScaffolding(meta)
		if err != nil {
			return fmt.Errorf("generate Rust scaffolding: %w", err)
		}
		files[cfg.rustOut] = rustCode
	}

	if cfg.check {
		for path, want := range files {
			got, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("check %s: %w", path, err)
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("check %s: generated output differs from file on disk", path)
			}
		}
		return nil
	}

	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	return nil
}

// componentOpcode computes the deterministic nonzero 32-bit FNV-1a opcode
// matching crates/gusset/src/continuation.rs::component_opcode.
func componentOpcode(namespace string) uint32 {
	const (
		offset32 uint32 = 0x811c9dc5
		prime32  uint32 = 0x01000193
	)
	h := offset32
	for i := 0; i < len(namespace); i++ {
		h ^= uint32(namespace[i])
		h *= prime32
	}
	if h == 0 {
		return 1
	}
	return h
}
