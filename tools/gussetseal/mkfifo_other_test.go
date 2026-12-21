//go:build !unix

package main

import "testing"

func mkfifoTest(_ *testing.T, _ string) bool {
	return false
}
