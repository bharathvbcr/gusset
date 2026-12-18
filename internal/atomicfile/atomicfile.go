// Package atomicfile provides durable, mode-preserving atomic file writes.
//
// Every write stages into a dot-prefixed temporary file in the target's
// directory, flushes it with Sync, applies the requested permission bits,
// optionally runs a mutation callback (re-syncing and re-applying permissions
// afterward), and atomically replaces the target with os.Rename. Any error
// removes the temporary file and leaves the target untouched.
package atomicfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// syncFile is the Sync implementation used before close and rename.
// Tests may override it to observe Sync calls or inject Sync failures.
var syncFile = func(f *os.File) error {
	return f.Sync()
}

// Staged represents a sibling temporary file that will atomically replace a
// target path when Commit succeeds. Callers should always defer Close so the
// temporary file is removed if an error occurs before Commit completes.
type Staged struct {
	target    string
	path      string
	mode      fs.FileMode
	file      *os.File
	closed    bool
	committed bool
}

// Stage creates a dot-prefixed sibling temporary file next to targetPath with
// the requested permission mode. The caller writes content to the returned
// Staged handle and finishes with Commit.
func Stage(targetPath string, mode fs.FileMode) (*Staged, error) {
	dir := filepath.Dir(targetPath)
	pattern := "." + filepath.Base(targetPath) + ".*.tmp"
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, fmt.Errorf("cannot create a temporary file next to %s: %w", targetPath, err)
	}
	return &Staged{
		target: targetPath,
		path:   tmp.Name(),
		mode:   mode.Perm(),
		file:   tmp,
	}, nil
}

// Name returns the path of the staged temporary file.
func (s *Staged) Name() string {
	return s.path
}

// Write writes p to the staged temporary file.
func (s *Staged) Write(p []byte) (int, error) {
	if s.file == nil {
		return 0, fs.ErrClosed
	}
	return s.file.Write(p)
}

// ReadFrom copies from r into the staged temporary file.
func (s *Staged) ReadFrom(r io.Reader) (int64, error) {
	if s.file == nil {
		return 0, fs.ErrClosed
	}
	return io.Copy(s.file, r)
}

// Close closes the underlying file handle if still open and removes the
// temporary file if Commit has not succeeded. Close is safe to call multiple
// times.
func (s *Staged) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	var closeErr error
	if s.file != nil {
		closeErr = s.file.Close()
		s.file = nil
	}
	if !s.committed && s.path != "" {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

// Commit applies the target permissions, syncs and closes the staged file,
// optionally runs mutate(tmpPath) to modify or validate the staged file in
// place, re-applies permissions and re-syncs after mutate, and atomically
// renames the temporary file onto the target path. On any error the temporary
// file is removed and the target path is left untouched.
func (s *Staged) Commit(mutate func(path string) error) (err error) {
	if s.committed {
		return errors.New("atomicfile: staged file already committed")
	}
	if s.closed {
		return fs.ErrClosed
	}
	defer func() {
		if err != nil {
			_ = s.Close()
		}
	}()

	if s.file != nil {
		if err = s.file.Chmod(s.mode); err != nil {
			return fmt.Errorf("cannot chmod %s: %w", s.path, err)
		}
		if err = syncFile(s.file); err != nil {
			return fmt.Errorf("cannot sync %s: %w", s.path, err)
		}
		if err = s.file.Close(); err != nil {
			s.file = nil
			return fmt.Errorf("cannot close %s: %w", s.path, err)
		}
		s.file = nil
	}

	if mutate != nil {
		if err = mutate(s.path); err != nil {
			return err
		}
		f, openErr := os.Open(s.path)
		if openErr != nil {
			return fmt.Errorf("cannot open %s after mutation: %w", s.path, openErr)
		}
		if err = f.Chmod(s.mode); err != nil {
			_ = f.Close()
			return fmt.Errorf("cannot chmod %s: %w", s.path, err)
		}
		if err = syncFile(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("cannot sync %s: %w", s.path, err)
		}
		if err = f.Close(); err != nil {
			return fmt.Errorf("cannot close %s: %w", s.path, err)
		}
	}

	if err = os.Rename(s.path, s.target); err != nil {
		return fmt.Errorf("cannot replace %s: %w", s.target, err)
	}
	s.committed = true
	s.closed = true
	return nil
}

// WriteFile atomically writes data to path with the given file permissions.
func WriteFile(path string, data []byte, mode fs.FileMode) error {
	s, err := Stage(path, mode)
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err := s.Write(data); err != nil {
		return fmt.Errorf("cannot write %s: %w", s.Name(), err)
	}
	return s.Commit(nil)
}
