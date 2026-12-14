//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
)

// readRSSBytes reads the current resident set size from /proc/self/statm
// without forking a subprocess, keeping soak sampling allocation-minimal.
func readRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * uint64(os.Getpagesize())
}
