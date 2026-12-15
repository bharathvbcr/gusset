package gusset

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// verifyWaitRingARM64Lowering checks the `go tool objdump` disassembly of
// `(*ticketReader).waitRing` on arm64 to guarantee the Dekker park handshake
// emits a 32-bit atomic swap with acquire-release semantics (`SWPALW`) before
// the acquire load (`LDAR`) for `ringReady`, and never downgrades to a plain
// store-release (`STLRW`).
//
// On ARM64, `STLRW` followed by `LDAR` to a different address can be reordered
// (StoreLoad), causing missed wake tokens (DECISIONS.md 2026-10-31).
//
// Note: Go's vendored `arm64asm` disassembler in `go tool objdump` prints `?`
// for LSE `SWPALW`, while still printing the 32-bit instruction word. We
// therefore recognize either the `SWPALW`/`SWPAL` mnemonic or the exact ARMv8.1
// LSE encoding for `SWPAL <Ws>, <Wt>, [<Xn|SP>]`:
//
//	bits [31:30] = 10 (32-bit), [29:24] = 111000, [23:21] = 111 (A=1, R=1, 1),
//	[15:10] = 100000 (SWP) => (word & 0xFFE0FC00) == 0xB8E08000.
func verifyWaitRingARM64Lowering(disasm string) error {
	var (
		inWaitRing bool
		foundFunc  bool
		firstSWP   int = -1
		ldarAfter  int = -1
		stlrwLine  string
	)
	lines := strings.Split(disasm, "\n")
	for i, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "TEXT ") {
			inWaitRing = strings.Contains(trimmed, "(*ticketReader).waitRing(")
			if inWaitRing {
				foundFunc = true
			}
			continue
		}
		if !inWaitRing || trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		// Expected objdump format: <file:line> <0xaddr> <hexword> <mnemonic> [operands...]
		if len(fields) < 4 {
			continue
		}
		wordHex := fields[2]
		mnemonic := fields[3]

		if mnemonic == "STLRW" {
			stlrwLine = trimmed
		}
		if isARM64SWPALW(wordHex, mnemonic) {
			if firstSWP == -1 {
				firstSWP = i
			}
		}
		if mnemonic == "LDAR" && firstSWP != -1 && ldarAfter == -1 {
			ldarAfter = i
		}
	}

	if !foundFunc {
		return fmt.Errorf("(*ticketReader).waitRing not found in objdump output")
	}
	if stlrwLine != "" {
		return fmt.Errorf("(*ticketReader).waitRing emitted STLRW (%s); expected SWPALW before LDAR", stlrwLine)
	}
	if firstSWP == -1 {
		return fmt.Errorf("(*ticketReader).waitRing emitted no SWPALW instruction")
	}
	if ldarAfter == -1 {
		return fmt.Errorf("(*ticketReader).waitRing emitted no LDAR after SWPALW (first SWPALW at line %d)", firstSWP+1)
	}
	return nil
}

func isARM64SWPALW(wordHex, mnemonic string) bool {
	if mnemonic == "SWPALW" || mnemonic == "SWPAL" {
		return true
	}
	if len(wordHex) != 8 {
		return false
	}
	w, err := strconv.ParseUint(wordHex, 16, 32)
	if err != nil {
		return false
	}
	return (uint32(w) & 0xFFE0FC00) == 0xB8E08000
}

func TestVerifyWaitRingARM64Lowering(t *testing.T) {
	// Realistic Go 1.27 `go tool objdump` output where SWPALW is printed as `?`
	// with encoding 0xb8e28023 (swpal w2, w3, [x1]).
	validEncoded := `
TEXT github.com/bharathvbcr/gusset.(*ticketReader).waitRing(SB) /app/gusset/ticket_reader.go
  ticket_reader.go:223	0x87f10	f9400001	MOVD (R0), R1
  ticket_reader.go:223	0x87f14	91010021	ADD $64, R1, R1
  ticket_reader.go:226	0x87f24	b24003e2	ORR $1, ZR, R2
  ticket_reader.go:226	0x87f28	b8e28023	?
  ticket_reader.go:226	0x87f2c	14000005	JMP 5(PC)
  ticket_reader.go:226	0x87f34	885ffc23	LDAXRW (R1), R3
  ticket_reader.go:226	0x87f38	881bfc22	STLXRW R2, (R1), R27
  ticket_reader.go:169	0x87f54	c8dffc42	LDAR (R2), R2
  ticket_reader.go:233	0x87f68	b8ff8024	?
  ticket_reader.go:236	0x87f88	d65f03c0	RET
`
	if err := verifyWaitRingARM64Lowering(validEncoded); err != nil {
		t.Fatalf("valid SWPALW (encoded) -> LDAR rejected: %v", err)
	}

	// Future Go objdump where SWPALW is decoded symbolically.
	validMnemonic := strings.Replace(validEncoded, "b8e28023\t?", "b8e28023\tSWPALW R2, (R1), R3", 1)
	if err := verifyWaitRingARM64Lowering(validMnemonic); err != nil {
		t.Fatalf("valid SWPALW (mnemonic) -> LDAR rejected: %v", err)
	}

	// Regression: atomic.SwapUint32(waiting, 1) replaced with atomic.StoreUint32(waiting, 1).
	// Line 226 emits STLRW, line 169 emits LDAR, and line 233 still emits SWPALW after LDAR.
	storeMutation := `
TEXT github.com/bharathvbcr/gusset.(*ticketReader).waitRing(SB) /app/gusset/ticket_reader.go
  ticket_reader.go:223	0x87f90	f9400001	MOVD (R0), R1
  ticket_reader.go:223	0x87f94	91010021	ADD $64, R1, R1
  ticket_reader.go:226	0x87f98	b24003e2	ORR $1, ZR, R2
  ticket_reader.go:226	0x87f9c	889ffc22	STLRW R2, (R1)
  ticket_reader.go:169	0x87fb4	c8dffc42	LDAR (R2), R2
  ticket_reader.go:233	0x87fc8	b8ff8024	?
  ticket_reader.go:236	0x87fe8	d65f03c0	RET
`
	if err := verifyWaitRingARM64Lowering(storeMutation); err == nil {
		t.Fatal("STLRW -> LDAR mutation was accepted; must fail")
	}

	// Regression: SWPALW appears only after LDAR (no STLRW, e.g., reordered or missing first swap).
	swpOnlyAfterLDAR := `
TEXT github.com/bharathvbcr/gusset.(*ticketReader).waitRing(SB) /app/gusset/ticket_reader.go
  ticket_reader.go:169	0x87fb4	c8dffc42	LDAR (R2), R2
  ticket_reader.go:233	0x87fc8	b8ff8024	?
  ticket_reader.go:236	0x87fe8	d65f03c0	RET
`
	if err := verifyWaitRingARM64Lowering(swpOnlyAfterLDAR); err == nil {
		t.Fatal("SWPALW only after LDAR was accepted; must fail")
	}

	// Missing function symbol must fail rather than pass vacuously.
	if err := verifyWaitRingARM64Lowering(""); err == nil {
		t.Fatal("empty disassembly was accepted; must fail")
	}
}
