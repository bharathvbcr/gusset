package main

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
)

// engineC exports one prefixed function and leaks one helper, the shape of a
// Rust staticlib whose std symbols are still global.
const engineC = `
int helper(int x) { return x * 3; }
int ea_call(int x) { return helper(x) + 1; }
`

func need(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH; this check did not run", tool)
		}
	}
}

// archive compiles src into dir/libengine.a and returns its path; cflags go to
// the compiler.
func archive(t *testing.T, dir, src string, cflags ...string) string {
	t.Helper()
	need(t, "cc", "ar")
	c := filepath.Join(dir, "engine.c")
	o := filepath.Join(dir, "engine_member.o")
	a := filepath.Join(dir, "libengine.a")
	if err := os.WriteFile(c, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	args := append(append([]string{"-c", "-fPIC"}, cflags...), "-o", o, c)
	if err := run(context.Background(), "cc", args...); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), "ar", "rcs", a, o); err != nil {
		t.Fatal(err)
	}
	return a
}

func sealable(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		need(t, "cc")
	case "linux":
		need(t, "ld", "objcopy")
	default:
		t.Skipf("no sealing recipe for %s; this check did not run", runtime.GOOS)
	}
}

// sealedObjectBytes extracts the single object member from a sealed archive.
func sealedObjectBytes(t *testing.T, archivePath string) []byte {
	t.Helper()
	members, err := archiveMembers(archivePath)
	if err != nil {
		t.Fatalf("archiveMembers(%s): %v", archivePath, err)
	}
	if len(members) != 1 {
		t.Fatalf("%s has %d members, want 1", archivePath, len(members))
	}
	return members[0].data
}

// extractSealedObject writes the single object member of archivePath to a temp
// file and returns its path for functions like verifyObject.
func extractSealedObject(t *testing.T, archivePath string) string {
	t.Helper()
	objPath := filepath.Join(t.TempDir(), "sealed_member.o")
	if err := os.WriteFile(objPath, sealedObjectBytes(t, archivePath), 0o644); err != nil {
		t.Fatal(err)
	}
	return objPath
}

func TestSealLeavesOnlyThePrefixGlobal(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	in := archive(t, dir, engineC)
	outDir := filepath.Join(dir, "sealed")
	out := filepath.Join(outDir, "libengine.a")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := seal(in, "ea_", out); err != nil {
		t.Fatalf("seal: %v", err)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatalf("no archive written: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("archive permissions = %04o, want 0644", got)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "libengine.a" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("output directory has unexpected artifacts %v, want only [libengine.a]", names)
	}
	if err := verifyObject(extractSealedObject(t, out), "ea_"); err != nil {
		t.Fatalf("sealed object does not verify: %v", err)
	}
}

func TestVerifyRejectsAnUnsealedObject(t *testing.T) {
	need(t, "cc")
	dir := t.TempDir()
	archive(t, dir, engineC)
	err := verifyObject(filepath.Join(dir, "engine_member.o"), "ea_")
	if err == nil || !strings.Contains(err.Error(), "helper") {
		t.Fatalf("verify of an unsealed object: err = %v, want a refusal naming helper", err)
	}
}

func TestVerifyRejectsAnEngineWithNoExports(t *testing.T) {
	need(t, "cc")
	dir := t.TempDir()
	archive(t, dir, `static int helper(int x) { return x; } int (*keep)(int) = 0;`)
	err := verifyObject(filepath.Join(dir, "engine_member.o"), "ea_")
	if err == nil || !strings.Contains(err.Error(), "export nothing") {
		t.Fatalf("err = %v, want a refusal for exporting nothing", err)
	}
}

func TestPrefixMayNotClaimGussetOrRustNames(t *testing.T) {
	for _, p := range []string{"", "gusset_", "gus", "g", "rust_", "_R", "__rust_x", "_", "ea-", "1ea"} {
		if err := checkPrefix(p); err == nil {
			t.Errorf("checkPrefix(%q) accepted a prefix that must be refused", p)
		}
	}
	for _, p := range []string{"ea_", "mylib_", "Vendor"} {
		if err := checkPrefix(p); err != nil {
			t.Errorf("checkPrefix(%q) = %v, want accepted", p, err)
		}
	}
}

func TestSealRefusesAnOutputThatIsNotAnArchive(t *testing.T) {
	if err := seal("in.a", "ea_", "out.o"); err == nil || !strings.Contains(err.Error(), "must end in .a") {
		t.Fatalf("err = %v, want a refusal of a non-.a output", err)
	}
}

// commonC holds a tentative definition, which -fcommon emits as a common symbol.
// ASan instrumentation emits one too (___asan_globals_registered).
const commonC = engineC + `
int helper_common;
int ea_common(void) { return helper_common; }
`

// A common symbol has no section, so objcopy silently leaves it global, and the
// final link merges same-named commons across sealed engines. On ELF the seal
// renames it to a name only this engine has; on Mach-O, where ld64 leaves it a
// private-external common that still binds across objects, it must refuse.
// Before the fix, ELF wrote an archive with helper_common still shared and
// Mach-O passed it as sealed.
func TestCommonSymbolsDoNotCrossTheSeal(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	in := archive(t, dir, commonC, "-fcommon")
	out := filepath.Join(dir, "sealed.a")
	err := seal(in, "ea_", out)
	switch runtime.GOOS {
	case "linux":
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		f, ferr := elf.NewFile(bytes.NewReader(sealedObjectBytes(t, out)))
		if ferr != nil {
			t.Fatal(ferr)
		}
		defer f.Close()
		syms, serr := f.Symbols()
		if serr != nil {
			t.Fatal(serr)
		}
		renamed := false
		for _, sym := range syms {
			if sym.Name == "helper_common" && elf.ST_BIND(sym.Info) != elf.STB_LOCAL {
				t.Fatalf("helper_common is still %v under its shared name after sealing", elf.ST_BIND(sym.Info))
			}
			renamed = renamed || sym.Name == "helper_common.ea_"
		}
		if !renamed {
			t.Fatal("helper_common was not renamed to helper_common.ea_")
		}
	case "darwin":
		if err == nil || !strings.Contains(err.Error(), "helper_common") {
			t.Fatalf("seal: err = %v, want a refusal naming the common helper_common", err)
		}
	}
}

// The seal verified the object and then trusted ar to pack it. An archive whose
// member is not that object, for any reason, must be refused.
func TestArchiveMustHoldTheVerifiedObject(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, mkdirAll(t, dir, "in"), engineC)
	member := filepath.Join(dir, "in", "engine_member.o")
	if err := archiveHoldsExactly(in, member); err != nil {
		t.Fatalf("an archive of exactly that object was refused: %v", err)
	}
	archive(t, mkdirAll(t, dir, "other"), commonC)
	if err := archiveHoldsExactly(in, filepath.Join(dir, "other", "engine_member.o")); err == nil {
		t.Fatal("an archive holding a different object was accepted")
	}
}

func mkdirAll(t *testing.T, parent, name string) string {
	t.Helper()
	d := filepath.Join(parent, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}

// Apple's ar pads a member's data with '\n' to a multiple of 8 inside the size
// it declares, so an object whose length is not already a multiple of 8 comes
// back from the archive longer than it went in. Compiler output is aligned;
// ld -r output need not be, and the seal refused and deleted every such
// archive. GNU ar pads outside the size, so on Linux this passes either way.
func TestArchiveOfAnUnalignedObjectIsAccepted(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	archive(t, dir, engineC)
	obj, err := os.ReadFile(filepath.Join(dir, "engine_member.o"))
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []int{1, 3, 7} {
		t.Run(strconv.Itoa(extra), func(t *testing.T) {
			sub := t.TempDir()
			o := filepath.Join(sub, "odd.o")
			a := filepath.Join(sub, "odd.a")
			odd := append(append([]byte(nil), obj...), make([]byte, roundup8(len(obj))+extra-len(obj))...)
			if err := os.WriteFile(o, odd, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := run(context.Background(), "ar", "rcs", a, o); err != nil {
				t.Fatal(err)
			}
			if err := archiveHoldsExactly(a, o); err != nil {
				t.Fatalf("an archive of exactly that %d-byte object was refused: %v", len(odd), err)
			}
		})
	}
}

// arFile writes an archive of one member with the given header name and data,
// with no symbol table.
func arFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	header := fmt.Sprintf("%-16s%-12s%-6s%-6s%-8s%-10d`\n", name, "0", "0", "0", "644", len(data))
	body := append([]byte("!<arch>\n"+header), data...)
	if len(data)%2 == 1 {
		body = append(body, '\n')
	}
	a := filepath.Join(t.TempDir(), "hand.a")
	if err := os.WriteFile(a, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return a
}

// Padding is accepted only in the form Apple's ar writes it: a BSD member, the
// object's bytes, then '\n' up to the next multiple of 8 and no further.
// Anything else in the tail, or the same tail on a GNU-format member, is a
// member that is not the verified object.
func TestArchiveRefusesWhatIsNotPadding(t *testing.T) {
	obj := bytes.Repeat([]byte{0xcf}, 529)
	o := filepath.Join(t.TempDir(), "odd.o")
	if err := os.WriteFile(o, obj, 0o644); err != nil {
		t.Fatal(err)
	}
	bsd := func(data []byte) []byte { return append([]byte("odd.o\x00\x00\x00"), data...) }
	pad := func(tail string) []byte { return append(append([]byte(nil), obj...), tail...) }
	if err := archiveHoldsExactly(arFile(t, "#1/8", bsd(pad("\n\n\n\n\n\n\n"))), o); err != nil {
		t.Fatalf("Apple's padding was refused: %v", err)
	}
	for what, a := range map[string]string{
		"a non-newline byte in the padding": arFile(t, "#1/8", bsd(pad("\n\n\n\n\n\nx"))),
		"NUL padding":                       arFile(t, "#1/8", bsd(pad("\x00\x00\x00\x00\x00\x00\x00"))),
		"padding short of the multiple":     arFile(t, "#1/8", bsd(pad("\n"))),
		"padding past the multiple":         arFile(t, "#1/8", bsd(pad("\n\n\n\n\n\n\n\n\n\n\n\n\n\n\n"))),
		"padding inside a GNU member":       arFile(t, "odd.o/", pad("\n\n\n\n\n\n\n")),
	} {
		if err := archiveHoldsExactly(a, o); err == nil {
			t.Errorf("a member with %s was accepted", what)
		}
	}
}

// A BSD name length is read from the archive; a negative one sliced the member
// with a negative bound and panicked.
func TestNegativeBSDNameLengthIsRefused(t *testing.T) {
	a := arFile(t, "#1/-5", []byte("abcdefgh"))
	_, err := archiveMembers(a)
	if err == nil || !strings.Contains(err.Error(), "bad BSD name length") {
		t.Fatalf("err = %v, want a refusal of the BSD name length", err)
	}
}

// The padding rule at every length that matters: an aligned object takes no
// padding, and one at 1, 3 or 7 past a multiple of 8 takes exactly the '\n's
// that reach the next multiple. One byte more or less is a member that is not
// the verified object. Lengths straddle 512 because that is where a stray
// 8-byte round-up of an already aligned object would show.
func TestArchivePaddingAtEveryAlignment(t *testing.T) {
	bsd := func(data []byte) []byte { return append([]byte("odd.o\x00\x00\x00"), data...) }
	for n, want := range map[int]int{512: 0, 513: 7, 515: 5, 519: 1, 520: 0} { // want is typed, not computed by roundup8
		obj := bytes.Repeat([]byte{0xcf}, n)
		o := filepath.Join(t.TempDir(), "odd.o")
		if err := os.WriteFile(o, obj, 0o644); err != nil {
			t.Fatal(err)
		}
		withTail := func(k int) []byte { return append(append([]byte(nil), obj...), bytes.Repeat([]byte{'\n'}, k)...) }
		if err := archiveHoldsExactly(arFile(t, "#1/8", bsd(withTail(want))), o); err != nil {
			t.Errorf("%d bytes with the %d-byte padding Apple writes was refused: %v", n, want, err)
		}
		// No padding at all is exactly the object, and stays acceptable.
		if err := archiveHoldsExactly(arFile(t, "#1/8", bsd(withTail(0))), o); err != nil {
			t.Errorf("%d bytes with no padding was refused: %v", n, err)
		}
		for _, k := range []int{want + 1, want + 8} {
			if err := archiveHoldsExactly(arFile(t, "#1/8", bsd(withTail(k))), o); err == nil {
				t.Errorf("%d bytes with %d bytes of padding (longer than roundup8) was accepted", n, k)
			}
		}
		if want > 1 {
			if err := archiveHoldsExactly(arFile(t, "#1/8", bsd(withTail(want-1))), o); err == nil {
				t.Errorf("%d bytes with %d bytes of padding (short of roundup8) was accepted", n, want-1)
			}
		}
	}
}

// A member whose prefix is not the verified object is refused even at the exact
// padded length.
func TestArchiveRefusesAPaddedMemberWithADifferentPrefix(t *testing.T) {
	obj := bytes.Repeat([]byte{0xcf}, 515)
	o := filepath.Join(t.TempDir(), "odd.o")
	if err := os.WriteFile(o, obj, 0o644); err != nil {
		t.Fatal(err)
	}
	other := append([]byte(nil), obj...)
	other[100] ^= 0xff
	data := append(append([]byte("odd.o\x00\x00\x00"), other...), "\n\n\n\n\n"...)
	if err := archiveHoldsExactly(arFile(t, "#1/8", data), o); err == nil {
		t.Fatal("a padded member with one differing byte was accepted")
	}
}

// Archives cut short or lying about their sizes are errors, never a panic and
// never an accepted member.
func TestArchiveMembersRefusesTruncatedAndLyingArchives(t *testing.T) {
	obj := bytes.Repeat([]byte{1}, 64)
	o := filepath.Join(t.TempDir(), "odd.o")
	if err := os.WriteFile(o, obj, 0o644); err != nil {
		t.Fatal(err)
	}
	whole := arFile(t, "#1/8", append([]byte("odd.o\x00\x00\x00"), obj...))
	if err := archiveHoldsExactly(whole, o); err != nil {
		t.Fatalf("the intact archive was refused: %v", err)
	}
	raw, err := os.ReadFile(whole)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"cut inside the data":          raw[:len(raw)-10],
		"cut inside the header":        raw[:8+30],
		"a stray byte after the magic": append([]byte("!<arch>\n"), 'x'),
	}
	for what, b := range cases {
		a := filepath.Join(t.TempDir(), "cut.a")
		if err := os.WriteFile(a, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := archiveMembers(a); err == nil {
			t.Errorf("%s: archiveMembers accepted it", what)
		}
		if err := archiveHoldsExactly(a, o); err == nil {
			t.Errorf("%s: archiveHoldsExactly accepted it", what)
		}
	}
	if _, err := archiveMembers(arFile(t, "#1/4096", []byte("short"))); err == nil || !strings.Contains(err.Error(), "bad BSD name length") {
		t.Errorf("a BSD name longer than its member: err = %v", err)
	}
	if _, err := archiveMembers(arFile(t, "#1/zz", []byte("abcdefgh"))); err == nil {
		t.Error("a non-numeric BSD name length was accepted")
	}
}

func TestSealPreservesExistingOutputAndCleansUpOnFailure(t *testing.T) {
	sealable(t)
	sentinel := []byte("existing-valid-archive-sentinel-bytes")

	t.Run("verify failure", func(t *testing.T) {
		dir := t.TempDir()
		in := archive(t, dir, `static int helper(int x) { return x; } int (*keep)(int) = 0;`)
		outDir := mkdirAll(t, dir, "out")
		out := filepath.Join(outDir, "libengine.a")
		if err := os.WriteFile(out, sentinel, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := seal(in, "ea_", out); err == nil {
			t.Fatal("seal succeeded for an engine with no exports, want failure")
		}
		got, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("existing output was removed on verify failure: %v", err)
		}
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("existing output was modified on verify failure")
		}
		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "libengine.a" {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("leftover artifacts after verify failure: %v, want only [libengine.a]", names)
		}
	})

	t.Run("ar failure", func(t *testing.T) {
		dir := t.TempDir()
		in := archive(t, dir, engineC)
		outDir := mkdirAll(t, dir, "out")
		out := filepath.Join(outDir, "libengine.a")
		if err := os.WriteFile(out, sentinel, 0o644); err != nil {
			t.Fatal(err)
		}
		failAR := filepath.Join(dir, "fail-ar.sh")
		if err := os.WriteFile(failAR, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AR", failAR)

		if err := seal(in, "ea_", out); err == nil {
			t.Fatal("seal succeeded when ar failed, want failure")
		}
		got, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("existing output was removed on ar failure: %v", err)
		}
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("existing output was modified on ar failure")
		}
		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "libengine.a" {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("leftover artifacts after ar failure: %v, want only [libengine.a]", names)
		}
	})
}

func TestSealHandlesPathsWithCommasAndLeadingHyphens(t *testing.T) {
	sealable(t)
	root := t.TempDir()
	inDir := mkdirAll(t, root, "-build")
	outDir := mkdirAll(t, root, "-out")

	// Build an input archive and rename it so its name contains a comma and leading hyphen.
	raw := archive(t, inDir, engineC)
	inAbs := filepath.Join(inDir, "-lib,engine.a")
	if err := os.Rename(raw, inAbs); err != nil {
		t.Fatal(err)
	}

	// Pass relative paths starting with '-' and containing commas from root.
	prevWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prevWD) })

	relIn := filepath.Join("-build", "-lib,engine.a")
	relOut := filepath.Join("-out", "-sealed,engine.a")
	if err := seal(relIn, "ea_", relOut); err != nil {
		t.Fatalf("seal(%q, %q): %v", relIn, relOut, err)
	}
	outAbs := filepath.Join(outDir, "-sealed,engine.a")
	if err := verifyObject(extractSealedObject(t, outAbs), "ea_"); err != nil {
		t.Fatalf("sealed object does not verify: %v", err)
	}
}

func TestRunCLIRejectsConflictingStripLTOFlags(t *testing.T) {
	cases := map[string][]string{
		"strip-lto with prefix and output": {"-strip-lto", "-prefix", "ea_", "-o", "out.a", "in.a"},
		"strip-lto with verify":            {"-strip-lto", "-verify", "obj.o"},
		"strip-lto with prefix and tree":   {"-strip-lto", "-prefix", "ea_", "-tree", "dir"},
		"strip-lto with verify and tree":   {"-strip-lto", "-verify", "-tree", "dir"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runCLI(args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("runCLI(%v) = %d, want 2 (stderr: %s)", args, code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "usage: gussetseal") {
				t.Fatalf("stderr = %q, want usage printed", stderr.String())
			}
		})
	}
}

// buildMachOWithLLVMBitcode constructs a minimal valid 64-bit Mach-O object
// exporting _ea_call and carrying a disallowed __LLVM,__bitcode section so
// verifyObject's Mach-O LTO check is tested on every host OS.
func buildMachOWithLLVMBitcode() []byte {
	const (
		headerSize  = 32
		segCmdSize  = 72 + 2*80 // LC_SEGMENT_64 + 2 Section64 headers
		symCmdSize  = 24        // LC_SYMTAB
		dataOffset  = headerSize + segCmdSize + symCmdSize
		textSize    = 4
		bitcodeSize = 4
		symOffset   = dataOffset + textSize + bitcodeSize
		nlist64Size = 16
		strOffset   = symOffset + nlist64Size
	)
	strtab := []byte("\x00_ea_call\x00")
	buf := new(bytes.Buffer)
	w := func(v any) {
		if err := binary.Write(buf, binary.LittleEndian, v); err != nil {
			panic(err)
		}
	}
	writeName := func(s string) {
		var b [16]byte
		copy(b[:], s)
		buf.Write(b[:])
	}

	// mach_header_64 (32 bytes)
	w(uint32(0xfeedfacf))              // MH_MAGIC_64
	w(uint32(0x01000007))              // CPU_TYPE_X86_64
	w(uint32(3))                       // CPU_SUBTYPE_X86_64_ALL
	w(uint32(1))                       // MH_OBJECT
	w(uint32(2))                       // ncmds
	w(uint32(segCmdSize + symCmdSize)) // sizeofcmds
	w(uint32(0))                       // flags
	w(uint32(0))                       // reserved

	// LC_SEGMENT_64 (72 bytes)
	w(uint32(0x19))                   // LC_SEGMENT_64
	w(uint32(segCmdSize))             // cmdsize
	writeName("")                     // segname (empty for MH_OBJECT)
	w(uint64(0))                      // vmaddr
	w(uint64(textSize + bitcodeSize)) // vmsize
	w(uint64(dataOffset))             // fileoff
	w(uint64(textSize + bitcodeSize)) // filesize
	w(uint32(7))                      // maxprot
	w(uint32(7))                      // initprot
	w(uint32(2))                      // nsects
	w(uint32(0))                      // flags

	// section_64 #1: __TEXT,__text (80 bytes)
	writeName("__text")
	writeName("__TEXT")
	w(uint64(0))          // addr
	w(uint64(textSize))   // size
	w(uint32(dataOffset)) // offset
	w(uint32(0))          // align
	w(uint32(0))          // reloff
	w(uint32(0))          // nreloc
	w(uint32(0x80000400)) // S_ATTR_PURE_INSTRUCTIONS | S_ATTR_SOME_INSTRUCTIONS
	w(uint32(0))          // reserved1
	w(uint32(0))          // reserved2
	w(uint32(0))          // reserved3

	// section_64 #2: __LLVM,__bitcode (80 bytes)
	writeName("__bitcode")
	writeName("__LLVM")
	w(uint64(textSize))              // addr
	w(uint64(bitcodeSize))           // size
	w(uint32(dataOffset + textSize)) // offset
	w(uint32(0))                     // align
	w(uint32(0))                     // reloff
	w(uint32(0))                     // nreloc
	w(uint32(0))                     // flags
	w(uint32(0))                     // reserved1
	w(uint32(0))                     // reserved2
	w(uint32(0))                     // reserved3

	// LC_SYMTAB (24 bytes)
	w(uint32(0x2))         // LC_SYMTAB
	w(uint32(symCmdSize))  // cmdsize
	w(uint32(symOffset))   // symoff
	w(uint32(1))           // nsyms
	w(uint32(strOffset))   // stroff
	w(uint32(len(strtab))) // strsize

	// Section payloads
	buf.Write([]byte{0x90, 0x90, 0x90, 0xc3})
	buf.Write([]byte{1, 2, 3, 4})

	// nlist_64: _ea_call defined in section 1, external (N_SECT|N_EXT = 0x0f)
	w(uint32(1))   // n_strx
	w(uint8(0x0f)) // n_type
	w(uint8(1))    // n_sect
	w(uint16(0))   // n_desc
	w(uint64(0))   // n_value

	// String table
	buf.Write(strtab)
	return buf.Bytes()
}

func TestVerifyRejectsDisallowedLTOSections(t *testing.T) {
	t.Run("mach-o __LLVM,__bitcode", func(t *testing.T) {
		obj := filepath.Join(t.TempDir(), "macho_lto.o")
		if err := os.WriteFile(obj, buildMachOWithLLVMBitcode(), 0o644); err != nil {
			t.Fatal(err)
		}
		err := verifyObject(obj, "ea_")
		if err == nil || !strings.Contains(err.Error(), "__LLVM,__bitcode") {
			t.Fatalf("verifyObject(mach-o with __LLVM,__bitcode) = %v, want error naming __LLVM,__bitcode", err)
		}
	})

	t.Run("host object with LTO section", func(t *testing.T) {
		need(t, "cc", "ar")
		dir := t.TempDir()
		archive(t, dir, ltoSource("ea_call"))
		wantSection := ".llvmbc"
		if runtime.GOOS == "darwin" {
			wantSection = "__LLVM,__bitcode"
		}
		err := verifyObject(filepath.Join(dir, "engine_member.o"), "ea_")
		if err == nil || !strings.Contains(err.Error(), wantSection) {
			t.Fatalf("verifyObject(host LTO object) = %v, want error naming %s", err, wantSection)
		}
	})
}

func TestSealStripsDisallowedLTOSections(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	src := ltoSource("ea_call")
	if runtime.GOOS == "linux" {
		src += "__asm__(\".section .gnu.lto_.inline,\\\"\\\",%progbits\\n.byte 5,6,7,8\\n.text\\n\");\n"
	}
	in := archive(t, dir, src)
	if found, err := ltostrip.Scan(in); err != nil || len(found) == 0 {
		t.Fatalf("setup: input archive should carry LTO sections: %v, %v", found, err)
	}
	out := filepath.Join(dir, "sealed.a")
	if err := seal(in, "ea_", out); err != nil {
		t.Fatalf("seal: %v", err)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Fatalf("sealed archive still carries LTO sections: %v, %v", found, err)
	}
}
