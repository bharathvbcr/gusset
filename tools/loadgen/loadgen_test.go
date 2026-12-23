package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestCLI_AllSixScenariosEndToEnd(t *testing.T) {
	dir := t.TempDir()

	cases := []struct {
		name string
		args []string
	}{
		{
			name: "oversubscribed",
			args: []string{"run", "--scenario=oversubscribed", "--rate=200", "--spin-iters=50000", "--duration=600ms", "--interval=250ms", "--pool-size=2"},
		},
		{
			name: "deadline-storm",
			args: []string{"run", "--scenario=deadline-storm", "--rate=60", "--duration=600ms", "--interval=250ms", "--pool-size=4"},
		},
		{
			name: "panic-storm",
			args: []string{"run", "--scenario=panic-storm", "--rate=80", "--duration=600ms", "--interval=250ms", "--pool-size=2"},
		},
		{
			name: "large-transfer",
			args: []string{"run", "--scenario=large-transfer", "--max-payload-mib=4", "--concurrency=2", "--duration=600ms", "--interval=250ms", "--pool-size=2"},
		},
		{
			name: "memlimit",
			args: []string{"run", "--scenario=memlimit", "--rate=20", "--max-payload-mib=2", "--mem-budget-mib=256", "--duration=600ms", "--interval=250ms", "--pool-size=2"},
		},
		{
			name: "soak-mixed",
			args: []string{"run", "--scenario=soak-mixed", "--rate=60", "--spin-iters=50000", "--max-payload-mib=2", "--duration=800ms", "--interval=250ms", "--pool-size=2"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			outFile := filepath.Join(dir, c.name+".json")
			args := append(append([]string{}, c.args...), "--out="+outFile)
			var stdout, stderr bytes.Buffer
			code := runCLI(args, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("runCLI(%v) exited %d\nstdout: %s\nstderr: %s", args, code, stdout.String(), stderr.String())
			}

			raw, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatalf("read %s: %v", outFile, err)
			}
			var r Report
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatalf("unmarshal %s: %v", outFile, err)
			}
			if r.SchemaVersion != reportSchemaVersion {
				t.Errorf("schema_version = %d, want %d", r.SchemaVersion, reportSchemaVersion)
			}
			if r.Config.Scenario != c.name {
				t.Errorf("config.scenario = %q, want %q", r.Config.Scenario, c.name)
			}
			if r.Provenance.GoVersion == "" || r.Provenance.GOOS == "" || r.Provenance.NumCPU <= 0 {
				t.Errorf("incomplete provenance: %+v", r.Provenance)
			}
			if r.Summary.TotalRequests == 0 {
				t.Errorf("total_requests = 0")
			}
			if r.Summary.Errors != 0 {
				t.Errorf("unexpected errors = %d", r.Summary.Errors)
			}
			if len(r.Samples) == 0 {
				t.Errorf("samples slice is empty")
			}

			// Verify compare policy check passes on the freshly generated report.
			stdout.Reset()
			stderr.Reset()
			// These runs sample every 250 ms, so a 0.5 s stall interval can only come
			// from a starved host. The stall gate has its own case in
			// TestCompare_DetectsRegressionsOnSyntheticFailingReports.
			cmpCode := runCLI([]string{"compare", "--max-rss-slope-mib-per-min=0", "--max-ring-stalls=10", outFile}, &stdout, &stderr)
			if cmpCode != 0 {
				t.Errorf("compare %s exited %d\nstdout: %s\nstderr: %s", outFile, cmpCode, stdout.String(), stderr.String())
			}
		})
	}
}
