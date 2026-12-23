package procstat

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCountDir(t *testing.T) {
	emptyDir := t.TempDir()
	if got := countDir(emptyDir); got != 0 {
		t.Fatalf("countDir(empty) = %d, want 0", got)
	}

	populatedDir := t.TempDir()
	for _, name := range []string{"0", "1", "2"} {
		path := filepath.Join(populatedDir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	if err := os.Mkdir(filepath.Join(populatedDir, "sub"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if got := countDir(populatedDir); got != 4 {
		t.Fatalf("countDir(populated) = %d, want 4", got)
	}

	missing := filepath.Join(emptyDir, "does-not-exist")
	if got := countDir(missing); got != -1 {
		t.Fatalf("countDir(missing) = %d, want -1", got)
	}

	notADir := filepath.Join(populatedDir, "0")
	if got := countDir(notADir); got != -1 {
		t.Fatalf("countDir(file) = %d, want -1", got)
	}
}

func TestOpenFDsFrom(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	for _, name := range []string{"0", "1"} {
		if err := os.WriteFile(filepath.Join(first, name), nil, 0o600); err != nil {
			t.Fatalf("write first/%s: %v", name, err)
		}
	}
	for _, name := range []string{"0", "1", "2", "3"} {
		if err := os.WriteFile(filepath.Join(second, name), nil, 0o600); err != nil {
			t.Fatalf("write second/%s: %v", name, err)
		}
	}
	missing := filepath.Join(t.TempDir(), "missing")

	if got := openFDsFrom(first, second); got != 2 {
		t.Fatalf("openFDsFrom(first, second) = %d, want 2 (first takes precedence)", got)
	}
	if got := openFDsFrom(missing, second); got != 4 {
		t.Fatalf("openFDsFrom(missing, second) = %d, want 4 (fallback to second)", got)
	}
	if got := openFDsFrom(missing, filepath.Join(missing, "other")); got != -1 {
		t.Fatalf("openFDsFrom(missing, missing) = %d, want -1", got)
	}
}

func TestParseDarwinPSThreads(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want int
	}{
		{name: "empty output", out: "", want: -1},
		{name: "header without newline", out: "USER   PID   TT   %CPU STAT PRI     STIME     UTIME COMMAND", want: -1},
		{name: "header only", out: "USER   PID   TT   %CPU STAT PRI     STIME     UTIME COMMAND\n", want: 0},
		{name: "single thread", out: "HEADER\nthread1\n", want: 1},
		{name: "multiple threads", out: "HEADER\nthread1\nthread2\nthread3\nthread4\n", want: 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseDarwinPSThreads([]byte(tc.out)); got != tc.want {
				t.Fatalf("parseDarwinPSThreads(%q) = %d, want %d", tc.out, got, tc.want)
			}
		})
	}
}

func TestNonGoThreads(t *testing.T) {
	cases := []struct {
		name      string
		osTasks   int
		goThreads int64
		want      int64
	}{
		{name: "negative osTasks -1 with zero goThreads", osTasks: -1, goThreads: 0, want: -1},
		{name: "negative osTasks -1 with positive goThreads", osTasks: -1, goThreads: 8, want: -1},
		{name: "negative osTasks -42", osTasks: -42, goThreads: 4, want: -1},
		{name: "zero osTasks and zero goThreads", osTasks: 0, goThreads: 0, want: 0},
		{name: "equal osTasks and goThreads", osTasks: 6, goThreads: 6, want: 0},
		{name: "more osTasks than goThreads", osTasks: 10, goThreads: 6, want: 4},
		{name: "fewer osTasks than goThreads", osTasks: 4, goThreads: 6, want: -2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NonGoThreads(tc.osTasks, tc.goThreads); got != tc.want {
				t.Fatalf("NonGoThreads(%d, %d) = %d, want %d", tc.osTasks, tc.goThreads, got, tc.want)
			}
		})
	}
}

type stubTB struct {
	testing.TB
	helperCalled bool
	skipped      bool
	skipMsg      string
}

func (s *stubTB) Helper() {
	s.helperCalled = true
}

func (s *stubTB) Skipf(format string, args ...any) {
	s.skipped = true
	s.skipMsg = fmt.Sprintf(format, args...)
}

func TestRequireCount(t *testing.T) {
	okTB := &stubTB{TB: t}
	if got := requireCount(okTB, "open file descriptors", 7); got != 7 {
		t.Fatalf("requireCount(7) = %d, want 7", got)
	}
	if !okTB.helperCalled {
		t.Fatal("requireCount did not call tb.Helper()")
	}
	if okTB.skipped {
		t.Fatalf("requireCount(7) unexpectedly skipped: %q", okTB.skipMsg)
	}

	negTB := &stubTB{TB: t}
	_ = requireCount(negTB, "OS threads", -1)
	if !negTB.helperCalled {
		t.Fatal("requireCount(-1) did not call tb.Helper()")
	}
	if !negTB.skipped {
		t.Fatal("requireCount(-1) did not call tb.Skipf")
	}
	if !strings.Contains(negTB.skipMsg, "OS threads") || !strings.Contains(negTB.skipMsg, runtime.GOOS) {
		t.Fatalf("unexpected skip message: %q", negTB.skipMsg)
	}
}

func TestLiveCountersOnSupportedPlatforms(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("live counter assertions target linux and darwin, not %s", runtime.GOOS)
	}
	if fds := RequireOpenFDs(t); fds <= 0 {
		t.Fatalf("RequireOpenFDs() = %d, want > 0", fds)
	}
	if threads := RequireOSThreads(t); threads <= 0 {
		t.Fatalf("RequireOSThreads() = %d, want > 0", threads)
	}
}
