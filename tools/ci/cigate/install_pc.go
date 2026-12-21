package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

func runInstallPC(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("install-pc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	inPath := fs.String("in", "", "path to gusset.pc.in template")
	outPath := fs.String("out", "", "destination path for gusset.pc")
	libdir := fs.String("libdir", "", "value for @LIBDIR@")
	includedir := fs.String("includedir", "", "value for @INCLUDEDIR@")
	version := fs.String("version", "", "value for @VERSION@")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "cigate install-pc: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}
	if err := installPC(*inPath, *outPath, *libdir, *includedir, *version); err != nil {
		fmt.Fprintf(stderr, "cigate install-pc: %v\n", err)
		return 1
	}
	return 0
}

// installPC renders template inPath with literal @LIBDIR@, @INCLUDEDIR@, and
// @VERSION@ substitutions and writes outPath atomically in the destination
// directory with 0644 permissions, syncing before rename and removing any
// temporary file on error.
func installPC(inPath, outPath, libdir, includedir, version string) error {
	if inPath == "" || outPath == "" || libdir == "" || includedir == "" || version == "" {
		return errors.New("all of -in, -out, -libdir, -includedir, and -version are required")
	}
	for _, field := range []struct {
		name, val string
	}{
		{"libdir", libdir},
		{"includedir", includedir},
	} {
		if strings.IndexFunc(field.val, unicode.IsSpace) >= 0 {
			return fmt.Errorf("%s %q contains whitespace; pkg-config cannot use it", field.name, field.val)
		}
	}
	tmpl, err := os.ReadFile(inPath)
	if err != nil {
		return fmt.Errorf("read template %s: %w", inPath, err)
	}
	repl := strings.NewReplacer(
		"@LIBDIR@", libdir,
		"@INCLUDEDIR@", includedir,
		"@VERSION@", version,
	)
	rendered := repl.Replace(string(tmpl))

	dir := filepath.Dir(outPath)
	tmp, err := os.CreateTemp(dir, ".gusset.pc.tmp.*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.WriteString(rendered); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod 0644 %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, outPath, err)
	}
	renamed = true
	return nil
}
