//go:build arm64 && !race

package gusset

import (
	"os"
	"os/exec"
	"testing"
)

// TestWaitRing_ARM64Lowering confirms on real arm64 binaries that
// ticketReader.waitRing lowers waiting = 1 to an acquire-release atomic swap
// (SWPALW / LDAXRW+STLXRW) and never regresses to STLRW (atomic.StoreUint32).
func TestWaitRing_ARM64Lowering(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	out, err := exec.Command("go", "tool", "objdump", "-s", `\(\*ticketReader\)\.waitRing$`, exe).CombinedOutput()
	if err != nil {
		t.Fatalf("go tool objdump: %v\n%s", err, out)
	}
	if err := checkARM64WaitRingLowering(string(out)); err != nil {
		t.Fatalf("%v\n\ndisassembly:\n%s", err, out)
	}
}
