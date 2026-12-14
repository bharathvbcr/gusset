package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type recordLock struct {
	dir string
	pid int
}

const lockGracePeriod = 2 * time.Second

func acquireLock(lockDir string) (*recordLock, error) {
	if err := os.MkdirAll(filepath.Dir(lockDir), 0o755); err != nil {
		return nil, fmt.Errorf("create lock parent dir: %w", err)
	}
	pid := os.Getpid()
	stage := fmt.Sprintf("%s.stage.%d", lockDir, pid)
	_ = os.RemoveAll(stage)
	if err := os.Mkdir(stage, 0o755); err != nil {
		return nil, fmt.Errorf("create lock staging dir: %w", err)
	}
	ownerPath := filepath.Join(stage, "owner")
	if err := os.WriteFile(ownerPath, []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		_ = os.RemoveAll(stage)
		return nil, fmt.Errorf("write lock owner: %w", err)
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := os.Rename(stage, lockDir); err == nil {
			return &recordLock{dir: lockDir, pid: pid}, nil
		}
		// Lock exists: check if owner is alive.
		raw, err := os.ReadFile(filepath.Join(lockDir, "owner"))
		if err != nil {
			info, statErr := os.Stat(lockDir)
			if statErr != nil && errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			if statErr == nil && time.Since(info.ModTime()) < lockGracePeriod {
				_ = os.RemoveAll(stage)
				return nil, fmt.Errorf("lock %s is being acquired by another recorder", lockDir)
			}
		} else {
			ownerPID, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if perr == nil && processAlive(ownerPID) {
				_ = os.RemoveAll(stage)
				return nil, fmt.Errorf("another recording is in progress (lock %s held by pid %d)", lockDir, ownerPID)
			}
		}
		// Stale lock: serialize takeover via claim dir.
		claim := lockDir + ".claim"
		if err := os.Mkdir(claim, 0o755); err != nil {
			_ = os.RemoveAll(stage)
			return nil, fmt.Errorf("lock %s takeover in progress by another recorder", lockDir)
		}
		_ = os.RemoveAll(lockDir)
		_ = os.RemoveAll(claim)
	}
	_ = os.RemoveAll(stage)
	return nil, fmt.Errorf("failed to acquire lock %s", lockDir)
}

func (l *recordLock) release() {
	if l == nil {
		return
	}
	raw, err := os.ReadFile(filepath.Join(l.dir, "owner"))
	if err != nil {
		return
	}
	if strings.TrimSpace(string(raw)) == strconv.Itoa(l.pid) {
		_ = os.RemoveAll(l.dir)
	}
}
