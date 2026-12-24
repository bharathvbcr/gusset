package gusset

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// isARM64SWPALW reports whether a 32-bit AArch64 instruction word encodes
// SWPALW (ARMv8.1 LSE 32-bit atomic swap with acquire-release semantics):
// size=10, 111000, A=1, R=1, 1, Rs[20:16], 100000, Rn[9:5], Rt[4:0].
// Go's `go tool objdump` currently prints `?` for this LSE encoding, so the
// lowering check inspects both the mnemonic and the 32-bit hex word.
func isARM64SWPALW(insn uint32) bool {
	return (insn & 0xffe0fc00) == 0xb8e08000
}

// isARM64LDSETALW reports whether a 32-bit AArch64 instruction word encodes
// LDSETALW (ARMv8.1 LSE 32-bit atomic bitwise-OR with acquire-release semantics):
// size=10, 111000, A=1, R=1, 1, Rs[20:16], 001100, Rn[9:5], Rt[4:0].
// Go's `go tool objdump` currently prints `?` for this LSE encoding as well.
func isARM64LDSETALW(insn uint32) bool {
	return (insn & 0xffe0fc00) == 0xb8e03000
}

// checkARM64WaitRingLowering verifies that `go tool objdump -s waitRing`
// output lowers `waiting` updates in `ticketReader.waitRing` to a 32-bit
// acquire-release atomic RMW (SWPALW, LDSETALW, or the ARMv8.0 LL/SC
// LDAXRW+STLXRW fallback) and does not emit STLRW (atomic.StoreUint32),
// which allows StoreLoad reordering on ARM64 (DECISIONS.md 2026-10-08).
func checkARM64WaitRingLowering(disasm string) error {
	var hasLSEAtomic, hasLDAXRW, hasSTLXRW, hasSTLRW bool
	var insnCount int
	for _, line := range strings.Split(disasm, "\n") {
		fields := strings.Fields(line)
		// Instruction lines look like:
		//   ticket_reader.go:226  0x786b0  b8e18002  ?
		if len(fields) < 4 || !strings.HasPrefix(fields[1], "0x") {
			continue
		}
		insnCount++
		mnemonic := fields[3]
		switch mnemonic {
		case "SWPALW", "LDSETALW":
			hasLSEAtomic = true
		case "LDAXRW":
			hasLDAXRW = true
		case "STLXRW":
			hasSTLXRW = true
		case "STLRW":
			hasSTLRW = true
		}
		if w, err := strconv.ParseUint(fields[2], 16, 32); err == nil && (isARM64SWPALW(uint32(w)) || isARM64LDSETALW(uint32(w))) {
			hasLSEAtomic = true
		}
	}
	if insnCount == 0 {
		return fmt.Errorf("objdump output contained no instructions for waitRing")
	}
	if hasSTLRW {
		return fmt.Errorf("waitRing emitted STLRW (atomic.StoreUint32), which permits ARM64 StoreLoad reordering; must use an acquire-release atomic RMW (OrUint32/SwapUint32)")
	}
	if !hasLSEAtomic && !(hasLDAXRW && hasSTLXRW) {
		return fmt.Errorf("waitRing emitted neither SWPALW/LDSETALW nor LDAXRW+STLXRW atomic RMW instructions")
	}
	return nil
}

func TestWaitRing_ARM64LoweringParser(t *testing.T) {
	// Captured from `GOARCH=arm64 GOARM64=v8.0 go tool objdump` on Go 1.27.
	const v80 = `TEXT github.com/bharathvbcr/gusset.(*ticketReader).waitRing(SB) ticket_reader.go
  ticket_reader.go:226	0x786ac	b24003e1	ORR $1, ZR, R1
  ticket_reader.go:226	0x786b0	b8e18002	?
  ticket_reader.go:226	0x786b4	14000005	JMP 5(PC)
  ticket_reader.go:226	0x786bc	885ffc02	LDAXRW (R0), R2
  ticket_reader.go:226	0x786c0	881bfc01	STLXRW R1, (R0), R27
`
	// Captured from `GOARCH=arm64 GOARM64=v8.1 go tool objdump` on Go 1.27 (SwapUint32 -> SWPALW).
	const v81 = `TEXT github.com/bharathvbcr/gusset.(*ticketReader).waitRing(SB) ticket_reader.go
  ticket_reader.go:226	0x74520	b24003e1	ORR $1, ZR, R1
  ticket_reader.go:226	0x74524	b8e18002	?
  ticket_reader.go:226	0x74528	aa0203e0	MOVD R2, R0
`
	// Captured from `GOARCH=arm64 GOARM64=v8.1 go tool objdump` on Go 1.27 (OrUint32 -> LDSETALW).
	const v81Or = `TEXT github.com/bharathvbcr/gusset.(*ticketReader).waitRing(SB) ticket_reader.go
  ticket_reader.go:231	0x6cc	b24003e1	ORR $1, ZR, R1
  ticket_reader.go:231	0x6d0	b8e13002	?
  ticket_reader.go:231	0x6d4	aa0203e0	MOVD R2, R0
`
	// Planted regression: atomic.StoreUint32 lowers to STLRW.
	const plantedStore = `TEXT github.com/bharathvbcr/gusset.(*ticketReader).waitRing(SB) ticket_reader.go
  ticket_reader.go:226	0x74530	b24003e1	ORR $1, ZR, R1
  ticket_reader.go:226	0x74534	889ffc01	STLRW R1, (R0)
  ticket_reader.go:226	0x74538	d65f03c0	RET
`
	if err := checkARM64WaitRingLowering(v80); err != nil {
		t.Fatalf("v8.0 compliant disassembly rejected: %v", err)
	}
	if err := checkARM64WaitRingLowering(v81); err != nil {
		t.Fatalf("v8.1 SWPALW compliant disassembly rejected: %v", err)
	}
	if err := checkARM64WaitRingLowering(v81Or); err != nil {
		t.Fatalf("v8.1 LDSETALW compliant disassembly rejected: %v", err)
	}
	if err := checkARM64WaitRingLowering(plantedStore); err == nil {
		t.Fatal("planted STLRW regression was not caught")
	}
	if err := checkARM64WaitRingLowering(""); err == nil {
		t.Fatal("empty objdump output was not caught")
	}
}
