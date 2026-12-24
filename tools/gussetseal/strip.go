package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
	"github.com/bharathvbcr/gusset/tools/internal/cliexit"
)

// stripLTOMain runs `gussetseal -strip-lto`: either -o OUT.a IN.a, or -tree DIR.
// It returns the process exit code.
func stripLTOMain(out, tree string, args []string) int {
	return stripLTOMainIO(out, tree, args, os.Stdout, os.Stderr, func(w io.Writer) {
		fmt.Fprintln(w, "usage: gussetseal -strip-lto -o OUT.a IN.a")
		fmt.Fprintln(w, "       gussetseal -strip-lto -tree DIR")
	})
}

func stripLTOMainIO(out, tree string, args []string, stdout, stderr io.Writer, usage func(io.Writer)) int {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	switch {
	case tree != "" && out == "" && len(args) == 0:
		n, err := ltostrip.StripTree(ctx, tree)
		if err != nil {
			fmt.Fprintf(stderr, "gussetseal: %v\n", err)
			return cliexit.Failed
		}
		fmt.Fprintf(stdout, "gussetseal: stripped LTO sections from %d archive(s) under %s\n", n, tree)
		return cliexit.Clean
	case tree == "" && out != "" && len(args) == 1:
		res, err := ltostrip.Strip(ctx, args[0], out)
		if err != nil {
			fmt.Fprintf(stderr, "gussetseal: %v\n", err)
			return cliexit.Failed
		}
		fmt.Fprintf(stdout, "gussetseal: wrote %s: removed %v from %d of %d members\n", out, res.Removed, res.Stripped, res.Members)
		return cliexit.Clean
	}
	if usage != nil {
		usage(stderr)
	}
	return cliexit.Usage
}

// stageMain runs `gussetseal -stage -o DIR/OUT.a IN.a`: cleans DIR, strips LTO
// sections from IN.a into DIR/OUT.a, verifies every file in DIR with
// ltostrip.Scan, and prints the staged archive's SHA-256 digest to stdout.
func stageMain(out string, args []string, stdout, stderr io.Writer, usage func(io.Writer)) int {
	if out == "" || len(args) != 1 {
		usage(stderr)
		return cliexit.Usage
	}
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	digest, err := stageArchive(ctx, args[0], out)
	if err != nil {
		fmt.Fprintf(stderr, "gussetseal: %v\n", err)
		return cliexit.Failed
	}
	fmt.Fprintln(stdout, digest)
	return cliexit.Clean
}

// stageArchive copies in into a clean staging directory at filepath.Dir(out),
// strips disallowed LTO sections, verifies the staging directory with
// ltostrip.Scan, and returns the 64-character lowercase hex SHA-256 digest of
// the staged archive. It never modifies in.
func stageArchive(ctx context.Context, in, out string) (string, error) {
	info, err := os.Stat(in)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory, want an archive file", in)
	}
	if info.Size() == 0 {
		return "", fmt.Errorf("%s is empty", in)
	}

	dir := filepath.Dir(out)
	absIn, err := filepath.Abs(in)
	if err != nil {
		return "", err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	absTmp, _ := filepath.Abs(os.TempDir())
	if dir == "." || absDir == string(filepath.Separator) || (absTmp != "" && absDir == absTmp) {
		return "", fmt.Errorf("refusing to clean unsafe staging directory %q; place the staged archive in a dedicated subdirectory", dir)
	}
	if sameOrInside(absIn, absDir) {
		return "", fmt.Errorf("input archive %s resides inside staging directory %s; staging requires a separate clean directory", in, dir)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("cannot create staging directory %s: %w", dir, err)
	}
	if err := cleanDir(dir); err != nil {
		return "", fmt.Errorf("cannot clean staging directory %s: %w", dir, err)
	}

	if _, err := ltostrip.Strip(ctx, in, out); err != nil {
		return "", fmt.Errorf("staging %s: %w", in, err)
	}

	if err := verifyStagedDir(dir); err != nil {
		_ = os.Remove(out)
		return "", fmt.Errorf("staged directory %s failed verification: %w", dir, err)
	}

	data, err := os.ReadFile(out)
	if err != nil {
		return "", fmt.Errorf("cannot read staged archive %s: %w", out, err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// sameOrInside reports whether path equals dir or sits underneath dir.
func sameOrInside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// cleanDir removes every entry inside dir without removing dir itself.
func cleanDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// verifyStagedDir walks dir and runs ltostrip.Scan on every regular file,
// failing if any file cannot be inspected or carries a disallowed LTO section.
func verifyStagedDir(dir string) error {
	var scanned int
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		scanned++
		findings, err := ltostrip.Scan(path)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if len(findings) > 0 {
			var parts []string
			for _, f := range findings {
				parts = append(parts, f.String())
			}
			return fmt.Errorf("%s still carries LTO sections: %s", path, strings.Join(parts, ", "))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if scanned == 0 {
		return errors.New("staging directory is empty")
	}
	return nil
}

// checkLTOMain runs `gussetseal -check-lto IN.a`, returning 0 iff ltostrip.Scan
// finds zero disallowed LTO IR sections.
func checkLTOMain(args []string) int {
	return checkLTOMainIO(args, os.Stdout, os.Stderr, func(w io.Writer) {
		fmt.Fprintln(w, "usage: gussetseal -check-lto IN.a")
	})
}

func checkLTOMainIO(args []string, stdout, stderr io.Writer, usage func(io.Writer)) int {
	if len(args) != 1 {
		if usage != nil {
			usage(stderr)
		}
		return cliexit.Usage
	}
	found, err := ltostrip.Scan(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "gussetseal: %v\n", err)
		return cliexit.Failed
	}
	if len(found) > 0 {
		fmt.Fprintf(stderr, "gussetseal: %s carries %d disallowed LTO section(s) (first: %s)\n", args[0], len(found), found[0])
		return cliexit.Failed
	}
	fmt.Fprintf(stdout, "gussetseal: %s carries zero disallowed LTO sections\n", args[0])
	return cliexit.Clean
}
