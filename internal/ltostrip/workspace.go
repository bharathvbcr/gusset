package ltostrip

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const copyBufSize = 64 * 1024

// Workspace is a private staging directory created alongside an output path.
// External tools run inside Dir using fixed alphanumeric filenames so
// user-supplied paths containing dashes, commas, spaces, or leading '@'
// characters never reach tool argument parsers. On error, Close removes the
// entire staging directory and leaves the destination untouched.
type Workspace struct {
	Dir string
	out string
}

// NewWorkspace creates a private staging directory in filepath.Dir(out).
func NewWorkspace(out string) (*Workspace, error) {
	dir, err := os.MkdirTemp(filepath.Dir(out), ".gusset-stage-*")
	if err != nil {
		return nil, fmt.Errorf("cannot create staging workspace next to %s: %w", out, err)
	}
	return &Workspace{Dir: dir, out: out}, nil
}

// Close removes the staging workspace and everything inside it.
func (w *Workspace) Close() error {
	if w == nil || w.Dir == "" {
		return nil
	}
	return os.RemoveAll(w.Dir)
}

// Path returns the absolute path of a fixed filename inside the workspace.
func (w *Workspace) Path(name string) string {
	return filepath.Join(w.Dir, name)
}

// StageInput exposes src inside the workspace under the fixed filename name
// using a symlink to filepath.Abs(src), falling back to a bounded streaming
// copy if symlinks are unsupported. src must be a regular file within
// MaxArchiveBytes.
func (w *Workspace) StageInput(src, name string) (string, error) {
	f, size, err := openRegularFile(src, MaxArchiveBytes)
	if err != nil {
		return "", err
	}
	absSrc, absErr := filepath.Abs(src)
	dst := w.Path(name)
	if absErr == nil {
		if err := os.Symlink(absSrc, dst); err == nil {
			f.Close()
			return dst, nil
		}
	}
	defer f.Close()
	if err := copyBoundedFile(f, size, dst); err != nil {
		return "", fmt.Errorf("cannot stage %s into workspace: %w", src, err)
	}
	return dst, nil
}

// CopyRegular streams a regular file src (at most maxSize bytes) into the
// workspace as name.
func (w *Workspace) CopyRegular(src, name string, maxSize int64) (string, error) {
	f, size, err := openRegularFile(src, maxSize)
	if err != nil {
		return "", err
	}
	defer f.Close()
	dst := w.Path(name)
	if err := copyBoundedFile(f, size, dst); err != nil {
		return "", fmt.Errorf("cannot copy %s into workspace: %w", src, err)
	}
	return dst, nil
}

// Commit sets standard permissions on name inside the workspace and atomically
// renames it into place at the workspace's output path.
func (w *Workspace) Commit(name string) error {
	src := w.Path(name)
	if err := os.Chmod(src, 0o644); err != nil {
		return fmt.Errorf("cannot chmod %s: %w", src, err)
	}
	if err := os.Rename(src, w.out); err != nil {
		return fmt.Errorf("cannot replace %s: %w", w.out, err)
	}
	return nil
}

// ResolveToolPath converts a relative tool path containing a path separator to
// an absolute path so it remains valid when a command runs with cmd.Dir set to
// a staging workspace. Bare command names (resolved via PATH) and absolute
// paths are returned unchanged.
func ResolveToolPath(tool string) string {
	if !filepath.IsAbs(tool) && strings.ContainsRune(tool, filepath.Separator) {
		if abs, err := filepath.Abs(tool); err == nil {
			return abs
		}
	}
	return tool
}

func copyBoundedFile(src *os.File, size int64, dstPath string) error {
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	buf := make([]byte, copyBufSize)
	n, err := io.CopyBuffer(dst, io.NewSectionReader(src, 0, size), buf)
	if err != nil {
		dst.Close()
		os.Remove(dstPath)
		return err
	}
	if n != size {
		dst.Close()
		os.Remove(dstPath)
		return fmt.Errorf("short copy: copied %d of %d bytes", n, size)
	}
	if err := dst.Close(); err != nil {
		os.Remove(dstPath)
		return err
	}
	return nil
}
