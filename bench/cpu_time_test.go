package bench_test

import (
	"syscall"
	"testing"
)

// cpuTimeNs returns the process's accumulated user + system CPU time in
// nanoseconds via getrusage(RUSAGE_SELF). Zero external dependencies.
func cpuTimeNs() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return ru.Utime.Nano() + ru.Stime.Nano()
}

// reportCPUTime reports process CPU time per op as "cpu-ns/op".
// Capture start := cpuTimeNs() immediately after b.ResetTimer() and call
// reportCPUTime(b, start) immediately after b.StopTimer().
func reportCPUTime(b *testing.B, start int64) {
	b.Helper()
	if b.N <= 0 {
		return
	}
	elapsed := cpuTimeNs() - start
	if elapsed < 0 {
		elapsed = 0
	}
	b.ReportMetric(float64(elapsed)/float64(b.N), "cpu-ns/op")
}
