//go:build unix

package main

import (
	"syscall"
	"testing"
)

func mkfifoTest(t *testing.T, path string) bool {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	return true
}
