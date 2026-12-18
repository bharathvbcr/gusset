//go:build unix && cgo

package gussetcheck_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/gussetcheck"
)

func TestRun_HealthyCgo(t *testing.T) {
	report, err := gussetcheck.Run(context.Background())
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !report.Linked {
		t.Errorf("Linked = false, want true")
	}
	if report.ABIVersion != gusset.ExpectedAbiVersion {
		t.Errorf("ABIVersion = %d, want %d", report.ABIVersion, gusset.ExpectedAbiVersion)
	}
	if !report.PanicContained {
		t.Errorf("PanicContained = false, want true")
	}
	if !report.PoisonEnforced {
		t.Errorf("PoisonEnforced = false, want true")
	}
	if report.WorkerStackBytes < 8<<20 {
		t.Errorf("WorkerStackBytes = %d, want >= %d", report.WorkerStackBytes, 8<<20)
	}
	if report.EngineCheckOK != nil {
		t.Errorf("EngineCheckOK = %v, want nil when no engine check is configured", *report.EngineCheckOK)
	}
}

func TestRun_WithEngineCheck(t *testing.T) {
	t.Run("pass", func(t *testing.T) {
		called := false
		report, err := gussetcheck.Run(
			context.Background(),
			gussetcheck.WithEngineCheck(func(ctx context.Context) error {
				called = true
				return nil
			}),
		)
		if err != nil {
			t.Fatalf("Run with passing engine check failed: %v", err)
		}
		if !called {
			t.Fatal("engine check was not invoked")
		}
		if report.EngineCheckOK == nil || !*report.EngineCheckOK {
			t.Fatalf("EngineCheckOK = %v, want true", report.EngineCheckOK)
		}
	})

	t.Run("fail", func(t *testing.T) {
		wantErr := errors.New("domain engine check failed")
		report, err := gussetcheck.Run(
			context.Background(),
			gussetcheck.WithEngineCheck(func(ctx context.Context) error {
				return wantErr
			}),
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if !report.Linked || !report.PanicContained || !report.PoisonEnforced {
			t.Errorf("native self-test fields should remain populated on engine check failure: %+v", report)
		}
		if report.EngineCheckOK == nil || *report.EngineCheckOK {
			t.Fatalf("EngineCheckOK = %v, want false", report.EngineCheckOK)
		}
	})
}

func TestRun_NilAndCanceledContext(t *testing.T) {
	//nolint:staticcheck // Intentionally testing nil context refusal.
	if _, err := gussetcheck.Run(nil); err == nil {
		t.Fatal("Run(nil) succeeded, want error")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gussetcheck.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run(canceled) err = %v, want context.Canceled", err)
	}
}

func TestRunCLI_HealthyAndJSON(t *testing.T) {
	t.Run("plain", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := gussetcheck.RunCLI(context.Background(), &stdout, &stderr, gussetcheck.WithArgs(nil))
		if code != gussetcheck.ExitOK {
			t.Fatalf("exit code = %d, want %d (stderr: %s)", code, gussetcheck.ExitOK, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "ok ") {
			t.Errorf("stdout = %q, want prefix \"ok \"", stdout.String())
		}
		if stderr.Len() != 0 {
			t.Errorf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := gussetcheck.RunCLI(
			context.Background(),
			&stdout,
			&stderr,
			gussetcheck.WithArgs([]string{"--json"}),
		)
		if code != gussetcheck.ExitOK {
			t.Fatalf("exit code = %d, want %d (stderr: %s)", code, gussetcheck.ExitOK, stderr.String())
		}

		var raw map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
			t.Fatalf("stdout is not valid JSON: %v\nraw: %s", err, stdout.String())
		}
		for _, key := range []string{
			"linked",
			"abi_version",
			"panic_contained",
			"poison_enforced",
			"worker_stack_bytes",
			"live_rust_bytes",
		} {
			if _, ok := raw[key]; !ok {
				t.Errorf("JSON output missing required key %q: %s", key, stdout.String())
			}
		}
		if _, ok := raw["engine_check_ok"]; ok {
			t.Errorf("JSON output should omit engine_check_ok when not configured: %s", stdout.String())
		}

		var report gussetcheck.Report
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal Report failed: %v", err)
		}
		if !report.Linked || !report.PanicContained || !report.PoisonEnforced {
			t.Errorf("unexpected Report: %+v", report)
		}
	})

	t.Run("engine_check_failure", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := gussetcheck.RunCLI(
			context.Background(),
			&stdout,
			&stderr,
			gussetcheck.WithArgs([]string{"--json"}),
			gussetcheck.WithEngineCheck(func(context.Context) error {
				return errors.New("boom")
			}),
		)
		if code != gussetcheck.ExitFailed {
			t.Fatalf("exit code = %d, want %d", code, gussetcheck.ExitFailed)
		}
		var report gussetcheck.Report
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal Report failed: %v (stdout=%q)", err, stdout.String())
		}
		if report.EngineCheckOK == nil || *report.EngineCheckOK {
			t.Errorf("EngineCheckOK = %v, want false", report.EngineCheckOK)
		}
		if !strings.Contains(stderr.String(), "boom") {
			t.Errorf("stderr = %q, want error containing \"boom\"", stderr.String())
		}
	})

	t.Run("invalid_flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := gussetcheck.RunCLI(
			context.Background(),
			&stdout,
			&stderr,
			gussetcheck.WithArgs([]string{"--no-such-flag"}),
		)
		if code != gussetcheck.ExitFailed {
			t.Fatalf("exit code = %d, want %d", code, gussetcheck.ExitFailed)
		}
	})
}

func TestRun_ConcurrentWithLiveHandle(t *testing.T) {
	h, err := gusset.Open(gusset.WithPoolSize(2), gusset.WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("gusset.Open failed: %v", err)
	}
	defer func() {
		if err := h.Close(); err != nil {
			t.Errorf("h.Close failed: %v", err)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Background callers hammering the live handle with echo calls (mode 0).
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := []byte{0, 'h', 'e', 'l', 'l', 'o'}
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				out, callErr := h.Call(context.Background(), payload)
				if callErr != nil {
					select {
					case errCh <- callErr:
					default:
					}
					return
				}
				if !bytes.Equal(out, payload) {
					select {
					case errCh <- errors.New("unexpected echo payload"):
					default:
					}
					return
				}
			}
		}()
	}

	// Run gussetcheck.Run several times concurrently with the live handle.
	for i := 0; i < 4; i++ {
		report, runErr := gussetcheck.Run(context.Background())
		if runErr != nil {
			cancel()
			wg.Wait()
			t.Fatalf("concurrent gussetcheck.Run #%d failed: %v", i, runErr)
		}
		if !report.Linked || !report.PanicContained || !report.PoisonEnforced {
			cancel()
			wg.Wait()
			t.Fatalf("unexpected report on run #%d: %+v", i, report)
		}
	}

	cancel()
	wg.Wait()
	close(errCh)
	for liveErr := range errCh {
		t.Fatalf("live handle was affected during gussetcheck.Run: %v", liveErr)
	}
}
