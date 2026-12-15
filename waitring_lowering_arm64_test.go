//go:build arm64 && !race

package gusset

import (
	"os"
	"os/exec"
	"testing"
)

// TestWaitRingARM64AtomicLowering disassembles (*ticketReader).waitRing in the
// compiled test binary on arm64 and asserts that atomic.SwapUint32 emits SWPALW
// before the LDAR load for ringReady (DECISIONS.md 2026-10-31).
//
// Gated on !race because -race replaces inline sync/atomic intrinsics with
// race-runtime calls.
func TestWaitRingARM64AtomicLowering(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	out, err := exec.Command("go", "tool", "objdump", "-s", `\(\*ticketReader\)\.waitRing`, exe).CombinedOutput()
	if err != nil {
		t.Fatalf("go tool objdump failed: %v\n%s", err, out)
	}
	if err := verifyWaitRingARM64Lowering(string(out)); err != nil {
		t.Fatalf("%v\n\ndisassembly:\n%s", err, out)
	}
}
