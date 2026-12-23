//go:build arm64 && !race

package gusset

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// waitRingSwapLine returns the ticket_reader.go line of waitRing's
// `atomic.OrUint32(waiting, 1)` (or `atomic.SwapUint32(waiting, 1)`), the
// acquire-release RMW the park handshake depends on.
func waitRingSwapLine(src string) (int, error) {
	in := false
	for i, l := range strings.Split(src, "\n") {
		if strings.HasPrefix(l, "func (tr *ticketReader) waitRing(") {
			in = true
			continue
		}
		if in && strings.HasPrefix(l, "}") {
			break
		}
		if in && (strings.Contains(l, "atomic.OrUint32(waiting, 1)") || strings.Contains(l, "atomic.SwapUint32(waiting, 1)")) {
			return i + 1, nil
		}
	}
	return 0, fmt.Errorf("ticket_reader.go: waitRing has no `atomic.OrUint32(waiting, 1)` or `atomic.SwapUint32(waiting, 1)` line")
}

// TestWaitRing_ARM64Lowering confirms on real arm64 binaries that
// ticketReader.waitRing lowers waiting = 1 to an acquire-release atomic swap
// (SWPALW / LDAXRW+STLXRW) and never regresses to STLRW (atomic.StoreUint32).
//
// The package is compiled to an archive and that is disassembled, not the
// running test binary: `go test` links its binary without a symbol table, so
// `go tool objdump -s` finds nothing in it (Go 1.27.5, darwin/arm64), which
// #132's original form of this test reported as a failure. The instructions
// are then picked by source line, the swap's line in ticket_reader.go, so
// the check holds wherever the compiler inlines waitRing.
func TestWaitRing_ARM64Lowering(t *testing.T) {
	src, err := os.ReadFile("ticket_reader.go")
	if err != nil {
		t.Fatal(err)
	}
	line, err := waitRingSwapLine(string(src))
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "gusset.a")
	if out, err := exec.Command("go", "build", "-o", archive, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build -o %s .: %v\n%s", archive, err, out)
	}
	out, err := exec.Command("go", "tool", "objdump", "-s", `\(\*ticketReader\)\.`, archive).CombinedOutput()
	if err != nil {
		t.Fatalf("go tool objdump: %v\n%s", err, out)
	}
	at := fmt.Sprintf("ticket_reader.go:%d", line)
	var picked []string
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == at {
			picked = append(picked, l)
		}
	}
	if err := checkARM64WaitRingLowering(strings.Join(picked, "\n")); err != nil {
		t.Fatalf("%s: %v\n\ninstructions at that line:\n%s", at, err, strings.Join(picked, "\n"))
	}
}
