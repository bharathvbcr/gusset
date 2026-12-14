//go:build !linux

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// readRSSBytes reads the current resident set size via ps(1) on macOS and
// other Unix platforms without procfs.
func readRSSBytes() uint64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0
	}
	kib, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0
	}
	return kib * 1024
}
