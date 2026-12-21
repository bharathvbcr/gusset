//go:build !unix

package ltostrip

import "testing"

func mkfifoTest(_ *testing.T, _ string) bool {
	return false
}
