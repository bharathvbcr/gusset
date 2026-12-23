// Package procstat counts OS-level process resources (open file descriptors
// and OS threads) for resource-leak tests across Linux and Darwin.
//
// Unavailable probes return -1 or skip via testing.TB.Skipf directly rather
// than internal/hostprobe.Skip, because unsupported OS probes are a
// deterministic platform property, not transient host load.
package procstat

import (
	"bytes"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"testing"
)

func countDir(dir string) int {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return -1
	}
	return len(ents)
}

func openFDsFrom(dirs ...string) int {
	for _, dir := range dirs {
		if n := countDir(dir); n >= 0 {
			return n
		}
	}
	return -1
}

// OpenFDs counts the open file descriptors for the current process, reading
// /proc/self/fd first and /dev/fd second. It returns -1 when neither directory
// is readable.
func OpenFDs() int {
	return openFDsFrom("/proc/self/fd", "/dev/fd")
}

func parseDarwinPSThreads(out []byte) int {
	// Subtract 1 for the column header line.
	cnt := bytes.Count(out, []byte("\n")) - 1
	if cnt < 0 {
		return -1
	}
	return cnt
}

// OSThreads counts the current process's OS threads, reading /proc/self/task
// on Linux and "ps -M -p <pid>" on Darwin. It returns -1 when the count is
// unavailable or when the header-adjusted Darwin ps line count is negative.
func OSThreads() int {
	if n := countDir("/proc/self/task"); n >= 0 {
		return n
	}
	if runtime.GOOS != "darwin" {
		return -1
	}
	out, err := exec.Command("ps", "-M", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return -1
	}
	return parseDarwinPSThreads(out)
}

// NonGoThreads computes the number of OS threads that are not Go scheduler Ms.
// It returns -1 when osTasks is negative (unmeasured).
func NonGoThreads(osTasks int, goThreads int64) int64 {
	if osTasks < 0 {
		return -1
	}
	return int64(osTasks) - goThreads
}

func requireCount(tb testing.TB, what string, count int) int {
	tb.Helper()
	if count < 0 {
		tb.Skipf("cannot count %s on %s", what, runtime.GOOS)
	}
	return count
}

// RequireOpenFDs returns OpenFDs() or skips tb if open file descriptors cannot
// be counted on this platform.
func RequireOpenFDs(tb testing.TB) int {
	tb.Helper()
	return requireCount(tb, "open file descriptors", OpenFDs())
}

// RequireOSThreads returns OSThreads() or skips tb if OS threads cannot be
// counted on this platform.
func RequireOSThreads(tb testing.TB) int {
	tb.Helper()
	return requireCount(tb, "OS threads", OSThreads())
}
