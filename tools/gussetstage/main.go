// Command gussetstage strips disallowed LTO IR sections from a Rust staticlib
// archive, stages libgusset.a atomically into a dedicated linker directory, and
// optionally writes a Go build-cache invalidation hash file and verifies
// go.mod / Cargo.lock version parity.
//
//	gussetstage -in path/to/libgusset.a -out path/to/stage [-pkg ./internal/engine] [-check-version]
//	gussetstage -out path/to/stage [-pkg ./internal/engine] [-check-version] path/to/libgusset.a
//
// Go 1.26.11 and 1.27.4+ (GO-2026-6853) walk every local -L directory named in
// #cgo LDFLAGS or pkg-config --libs and reject any library carrying LLVM
// bitcode sections. Every Rust staticlib carries those sections from prebuilt
// std rlibs regardless of rustc LTO flags. gussetstage reuses
// internal/ltostrip.Strip to remove those sections, verifies every global
// symbol remains intact, ensures libgusset.a is the only .a file in the staging
// directory, and removes any stale libgusset.a if stripping fails.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
)

const (
	stagedArchiveName = "libgusset.a"
	defaultHashFile   = "zz_gusset_archive_hash.go"
)

type config struct {
	in           string
	outDir       string
	pkgDir       string
	pkgName      string
	hashFile     string
	checkVersion bool
	goMod        string
	cargoLock    string
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	var cfg config
	fsFlags := flag.NewFlagSet("gussetstage", flag.ContinueOnError)
	fsFlags.SetOutput(stderr)
	fsFlags.StringVar(&cfg.in, "in", "", "input umbrella archive path (may also be given as a single positional argument)")
	fsFlags.StringVar(&cfg.outDir, "out", "", "output staging directory where stripped libgusset.a is written (required)")
	fsFlags.StringVar(&cfg.pkgDir, "pkg", "", "optional Go package directory for cache-busting hash file output")
	fsFlags.StringVar(&cfg.pkgName, "pkg-name", "", "optional Go package name override for the generated hash file")
	fsFlags.StringVar(&cfg.hashFile, "hash-file", defaultHashFile, "filename for the generated Go cache-busting hash file inside -pkg")
	fsFlags.BoolVar(&cfg.checkVersion, "check-version", false, "verify github.com/bharathvbcr/gusset in go.mod matches gusset in Cargo.lock")
	fsFlags.StringVar(&cfg.goMod, "go-mod", "", "path to go.mod for -check-version (auto-discovered when omitted)")
	fsFlags.StringVar(&cfg.cargoLock, "cargo-lock", "", "path to Cargo.lock for -check-version (auto-discovered when omitted)")
	fsFlags.Usage = func() {
		fmt.Fprintln(stderr, "usage: gussetstage -in IN.a -out DIR [-pkg PKGDIR] [-check-version]")
		fmt.Fprintln(stderr, "       gussetstage -out DIR [-pkg PKGDIR] [-check-version] IN.a")
		fsFlags.PrintDefaults()
	}
	if err := fsFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	switch fsFlags.NArg() {
	case 0:
		if cfg.in == "" {
			fsFlags.Usage()
			return 2
		}
	case 1:
		if cfg.in != "" {
			fmt.Fprintln(stderr, "gussetstage: specify the input archive with -in or as a positional argument, not both")
			return 2
		}
		cfg.in = fsFlags.Arg(0)
	default:
		fsFlags.Usage()
		return 2
	}

	if cfg.outDir == "" {
		fmt.Fprintln(stderr, "gussetstage: -out staging directory is required")
		fsFlags.Usage()
		return 2
	}

	if err := stage(context.Background(), cfg, stdout); err != nil {
		fmt.Fprintf(stderr, "gussetstage: %v\n", err)
		return 1
	}
	return 0
}

func stage(ctx context.Context, cfg config, stdout io.Writer) error {
	info, err := os.Stat(cfg.in)
	if err != nil {
		return fmt.Errorf("input archive %s: %w", cfg.in, err)
	}
	if info.IsDir() {
		return fmt.Errorf("input archive %s is a directory", cfg.in)
	}
	if info.Size() == 0 {
		return fmt.Errorf("input archive %s is empty", cfg.in)
	}

	if sameDirectory(filepath.Dir(cfg.in), cfg.outDir) {
		return fmt.Errorf("staging directory %s must be separate from the input archive directory %s", cfg.outDir, filepath.Dir(cfg.in))
	}

	if cfg.checkVersion {
		if err := checkVersionParity(cfg.goMod, cfg.cargoLock, cfg.in); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(cfg.outDir, 0o755); err != nil {
		return fmt.Errorf("cannot create staging directory %s: %w", cfg.outDir, err)
	}

	// Remove any existing .a files before stripping. This guarantees both:
	// 1. No other .a files remain in the staging directory.
	// 2. Fail-closed staging: if ltostrip.Strip fails, no stale libgusset.a
	//    remains for the linker to pick up.
	if err := removeArchives(cfg.outDir); err != nil {
		return err
	}

	staged := filepath.Join(cfg.outDir, stagedArchiveName)
	res, err := ltostrip.Strip(ctx, cfg.in, staged)
	if err != nil {
		return fmt.Errorf("stripping %s: %w", cfg.in, err)
	}

	if res.Stripped > 0 {
		fmt.Fprintf(stdout, "gussetstage: staged %s: removed %v from %d of %d members with %s\n",
			staged, res.Removed, res.Stripped, res.Members, filepath.Base(res.Tool))
	} else {
		fmt.Fprintf(stdout, "gussetstage: staged %s (%d members, already clean)\n", staged, res.Members)
	}

	if cfg.pkgDir != "" {
		hashPath, changed, err := writeHashFile(cfg.pkgDir, cfg.pkgName, cfg.hashFile, staged, cfg.in)
		if err != nil {
			return err
		}
		if changed {
			fmt.Fprintf(stdout, "gussetstage: updated %s\n", hashPath)
		}
	}

	return nil
}

func sameDirectory(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	if realA, err := filepath.EvalSymlinks(absA); err == nil {
		absA = realA
	}
	if realB, err := filepath.EvalSymlinks(absB); err == nil {
		absB = realB
	}
	return absA == absB
}

func removeArchives(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("cannot read staging directory %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".a") {
			continue
		}
		p := filepath.Join(dir, entry.Name())
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cannot remove %s: %w", p, err)
		}
	}
	return nil
}

func writeHashFile(pkgDir, pkgName, hashFile, staged, src string) (string, bool, error) {
	if hashFile == "" {
		hashFile = defaultHashFile
	}
	if filepath.Base(hashFile) != hashFile || !strings.HasSuffix(hashFile, ".go") {
		return "", false, fmt.Errorf("invalid -hash-file %q: must be a .go filename without directory separators", hashFile)
	}
	info, err := os.Stat(pkgDir)
	if err != nil {
		return "", false, fmt.Errorf("package directory %s: %w", pkgDir, err)
	}
	if !info.IsDir() {
		return "", false, fmt.Errorf("package path %s is not a directory", pkgDir)
	}

	name := pkgName
	if name == "" {
		name, err = inferPackageName(pkgDir, hashFile)
		if err != nil {
			return "", false, err
		}
	}
	if !validGoIdent.MatchString(name) {
		return "", false, fmt.Errorf("invalid Go package name %q", name)
	}

	data, err := os.ReadFile(staged)
	if err != nil {
		return "", false, fmt.Errorf("cannot read staged archive %s: %w", staged, err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(data))

	raw := fmt.Sprintf(`// Code generated by gussetstage; DO NOT EDIT.

package %s

// gussetArchiveHash is the sha256 of the staged libgusset.a that cgo links:
//
//	%s
//
// staged from %s with its LTO sections removed.
// Nothing reads it; its only job is to invalidate Go's build cache when the
// archive changes.
const gussetArchiveHash = %q
`, name, filepath.ToSlash(staged), filepath.ToSlash(src), sum)

	content, err := format.Source([]byte(raw))
	if err != nil {
		return "", false, fmt.Errorf("formatting generated hash file: %w", err)
	}

	target := filepath.Join(pkgDir, hashFile)
	if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, content) {
		return target, false, nil
	}
	if err := writeAtomic(target, content); err != nil {
		return "", false, err
	}
	return target, true, nil
}

var validGoIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func inferPackageName(pkgDir, skipFile string) (string, error) {
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		return "", fmt.Errorf("cannot read package directory %s: %w", pkgDir, err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == skipFile || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(pkgDir, name)
		src, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if hasBuildIgnore(src) {
			continue
		}
		f, err := parser.ParseFile(fset, path, src, parser.PackageClauseOnly)
		if err != nil || f.Name == nil {
			continue
		}
		if !strings.HasSuffix(f.Name.Name, "_test") {
			return f.Name.Name, nil
		}
	}
	abs, err := filepath.Abs(pkgDir)
	if err != nil {
		return "", fmt.Errorf("cannot determine package name for %s: %w", pkgDir, err)
	}
	base := filepath.Base(abs)
	if !validGoIdent.MatchString(base) {
		return "", fmt.Errorf("cannot infer a valid Go package name for %s (directory name %q is not a valid Go identifier); pass -pkg-name", pkgDir, base)
	}
	return base, nil
}

func hasBuildIgnore(src []byte) bool {
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "package ") {
			return false
		}
		if trimmed == "//go:build ignore" || trimmed == "// +build ignore" {
			return true
		}
	}
	return false
}

// writeAtomic replaces target in one rename, so a failed or interrupted write
// leaves any previous file intact. The temporary file starts with a dot so the
// go command ignores it.
func writeAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	base := filepath.Base(target)
	tmp, err := os.CreateTemp(dir, "."+base+".*")
	if err != nil {
		return fmt.Errorf("cannot create temporary file for %s: %w", target, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("cannot write %s: %w", tmp.Name(), err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return fmt.Errorf("cannot chmod %s: %w", tmp.Name(), err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot close %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return fmt.Errorf("cannot replace %s: %w", target, err)
	}
	return nil
}
