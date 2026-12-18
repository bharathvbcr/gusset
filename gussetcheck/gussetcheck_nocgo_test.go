//go:build !unix || !cgo

package gussetcheck_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/bharathvbcr/gusset/gussetcheck"
)

func TestRun_NotLinked(t *testing.T) {
	report, err := gussetcheck.Run(context.Background())
	if !errors.Is(err, gussetcheck.ErrNotLinked) {
		t.Fatalf("err = %v, want ErrNotLinked", err)
	}
	if report.Linked {
		t.Errorf("Linked = true, want false")
	}
	if report.PanicContained || report.PoisonEnforced {
		t.Errorf("unexpected report on unlinked build: %+v", report)
	}
}

func TestRunCLI_NotLinkedExits2(t *testing.T) {
	t.Run("plain", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := gussetcheck.RunCLI(context.Background(), &stdout, &stderr, gussetcheck.WithArgs(nil))
		if code != gussetcheck.ExitNotLinked {
			t.Fatalf("exit code = %d, want %d", code, gussetcheck.ExitNotLinked)
		}
		if stderr.Len() == 0 {
			t.Errorf("expected error message on stderr")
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
		if code != gussetcheck.ExitNotLinked {
			t.Fatalf("exit code = %d, want %d", code, gussetcheck.ExitNotLinked)
		}
		var report gussetcheck.Report
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("stdout is not valid JSON: %v (raw=%q)", err, stdout.String())
		}
		if report.Linked {
			t.Errorf("Linked = true, want false")
		}
	})
}
