package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckVersionParity(t *testing.T) {
	tests := []struct {
		name      string
		goMod     string
		cargoLock string
		wantErr   string
	}{
		{
			name: "matching block require",
			goMod: `module example.com/adopter

go 1.27

require (
	github.com/bharathvbcr/gusset v0.0.3
	golang.org/x/tools v0.52.0
)
`,
			cargoLock: `version = 4

[[package]]
name = "gusset"
version = "0.0.3"
source = "registry+https://github.com/rust-lang/crates.io-index"
`,
		},
		{
			name: "matching single-line require with comment",
			goMod: `module example.com/adopter

go 1.27

require github.com/bharathvbcr/gusset v1.2.3 // indirect
`,
			cargoLock: `version = 4

[[package]]
name = "gusset"
version = "1.2.3"
`,
		},
		{
			name: "mismatched release versions",
			goMod: `module example.com/adopter

require github.com/bharathvbcr/gusset v0.0.4
`,
			cargoLock: `version = 4

[[package]]
name = "gusset"
version = "0.0.3"
`,
			wantErr: "version mismatch",
		},
		{
			name: "pseudo-version vs release mismatch",
			goMod: `module example.com/adopter

require github.com/bharathvbcr/gusset v0.0.4-0.20261110083725-0ab48cae95fe
`,
			cargoLock: `version = 4

[[package]]
name = "gusset"
version = "0.0.3"
`,
			wantErr: "version mismatch",
		},
		{
			name: "missing gusset in go.mod",
			goMod: `module example.com/adopter

go 1.27
`,
			cargoLock: `version = 4

[[package]]
name = "gusset"
version = "0.0.3"
`,
			wantErr: "does not require github.com/bharathvbcr/gusset",
		},
		{
			name: "missing gusset in Cargo.lock",
			goMod: `module example.com/adopter

require github.com/bharathvbcr/gusset v0.0.3
`,
			cargoLock: `version = 4

[[package]]
name = "other"
version = "0.1.0"
`,
			wantErr: `has no [[package]] entry for "gusset"`,
		},
		{
			name: "duplicate gusset entries in Cargo.lock",
			goMod: `module example.com/adopter

require github.com/bharathvbcr/gusset v0.0.3
`,
			cargoLock: `version = 4

[[package]]
name = "gusset"
version = "0.0.3"

[[package]]
name = "gusset"
version = "0.0.4"
`,
			wantErr: "2 [[package]] entries",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			gm := filepath.Join(dir, "go.mod")
			cl := filepath.Join(dir, "Cargo.lock")
			if err := os.WriteFile(gm, []byte(tc.goMod), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cl, []byte(tc.cargoLock), 0o644); err != nil {
				t.Fatal(err)
			}
			err := checkVersionParity(gm, cl, "")
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}
