package shutdown_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

const lockOSThreadChildEnv = "GUSSET_LOCKOSTHREAD_SHUTDOWN_CHILD"

// TestShutdown_LockOSThreadExitIsClean guards against golang/go#80723-class
// process-exit crashes under Go 1.28's default runtimecgopurego when a
// goroutine calls runtime.LockOSThread, crosses cgo via Open/Call/Close,
// calls Shutdown, and the process exits.
//
// Each iteration runs in a fresh subprocess so the parent process observes the
// real exit status (including SIGSEGV during runtime teardown) and never
// latches Shutdown in the parent test binary.
func TestShutdown_LockOSThreadExitIsClean(t *testing.T) {
	if os.Getenv(lockOSThreadChildEnv) == "1" {
		runLockOSThreadShutdownChild(t)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locating test binary: %v", err)
	}

	const iterations = 10
	for i := 0; i < iterations; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestShutdown_LockOSThreadExitIsClean$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), lockOSThreadChildEnv+"=1")
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("iteration %d/%d: child process exited abnormally: %v\n%s", i+1, iterations, err, out)
		}
		if !strings.Contains(string(out), "--- PASS: TestShutdown_LockOSThreadExitIsClean") || strings.Contains(string(out), "--- SKIP") {
			t.Fatalf("iteration %d/%d: child did not report a clean PASS:\n%s", i+1, iterations, out)
		}
	}
}

func runLockOSThreadShutdownChild(t *testing.T) {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		// Intentionally stay locked on this OS thread through Open, Call, Close,
		// Shutdown, and goroutine exit so runtime thread teardown exercises the
		// locked-M exit path guarded by golang/go#80723.
		runtime.LockOSThread()

		h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
		if err != nil {
			done <- err
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		payload := []byte{0, 1, 2, 3, 4}
		out, callErr := h.Call(ctx, payload)
		cancel()
		if callErr != nil {
			_ = h.Close()
			done <- callErr
			return
		}
		if !bytes.Equal(out, payload) {
			_ = h.Close()
			done <- &mismatchError{got: out, want: payload}
			return
		}

		if err := h.Close(); err != nil {
			done <- err
			return
		}
		if err := gusset.Shutdown(5 * time.Second); err != nil {
			done <- err
			return
		}
		done <- nil
	}()

	if err := <-done; err != nil {
		t.Fatalf("LockOSThread Open/Call/Close/Shutdown failed: %v", err)
	}
}

type mismatchError struct {
	got  []byte
	want []byte
}

func (e *mismatchError) Error() string {
	return "diagnostic echo mismatch"
}
