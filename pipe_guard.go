package gusset

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// blockingPipeFallbackUnsafe reports whether falling back to blocking
// io.ReadAtLeast on a completion pipe without RawConn support is unsafe on
// this Go toolchain (Go issues #81759 and #83882, fixed in Go 1.27.6 and
// Go 1.28). Replaceable so internal tests can exercise the refusal path on
// fixed toolchains as well.
var blockingPipeFallbackUnsafe = defaultBlockingPipeFallbackUnsafe

// pipeSyscallConn obtains a netpoller-backed syscall.RawConn from the
// completion pipe read end. Replaceable so internal tests can simulate a
// pipe that lacks RawConn support.
var pipeSyscallConn = func(f *os.File) (syscall.RawConn, error) {
	return f.SyscallConn()
}

// isBeforeGo127_6 reports whether a runtime.Version() string describes a Go
// toolchain older than Go 1.27.6 (affected by Go issues #81759/#83882 and
// #83389). Go 1.27.6+ and Go 1.28+ (including devel go1.28-...) return false.
// Unparseable version strings fail closed (return true) on pre-1.28 builds.
func isBeforeGo127_6(ver string) bool {
	s := strings.TrimSpace(ver)
	if rest, ok := strings.CutPrefix(s, "devel "); ok {
		s = rest
		if tok, _, found := strings.Cut(s, " "); found {
			s = tok
		}
	}
	s, ok := strings.CutPrefix(s, "go")
	if !ok {
		return true
	}
	major, rest, ok := cutLeadingInt(s)
	if !ok || !strings.HasPrefix(rest, ".") {
		return true
	}
	minor, rest, ok := cutLeadingInt(rest[1:])
	if !ok {
		return true
	}
	if major > 1 || (major == 1 && minor >= 28) {
		return false
	}
	if major < 1 || minor < 27 {
		return true
	}
	// Go 1.27.x: treat missing patch (e.g. "go1.27", "go1.27rc1",
	// "devel go1.27-...") as patch 0 (before 1.27.6).
	if !strings.HasPrefix(rest, ".") {
		return true
	}
	patch, _, ok := cutLeadingInt(rest[1:])
	if !ok {
		return true
	}
	return patch < 6
}

func cutLeadingInt(s string) (int, string, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, s, false
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil {
		return 0, s, false
	}
	return n, s[i:], true
}
