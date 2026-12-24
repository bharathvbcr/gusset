package ci_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestTipWorkflowRunsProcmemAndCgoBindingsChecks ensures the weekly Go tip
// workflow enforces the Go 1.28 /debug/pprof/procmem probe and runs go vet,
// gussetvet, and unit tests under GOEXPERIMENT=cgobindings (Go issue #81662).
func TestTipWorkflowRunsProcmemAndCgoBindingsChecks(t *testing.T) {
	tip := string(mustRead(t, filepath.Join(moduleRoot(t), ".github", "workflows", "tip.yml")))
	for _, want := range []string{
		"GUSSET_REQUIRE_PROCMEM_PROFILE: '1'",
		"GOEXPERIMENT: cgobindings",
		"go vet ./...",
		"go -C tools/gussetvet run .",
	} {
		if !strings.Contains(tip, want) {
			t.Errorf("tip.yml is missing %q", want)
		}
	}
}
