package main

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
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
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("no archive written: %v", err)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(out) {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("output dir entries = %v, want only [%s]", names, filepath.Base(out))
	}
	obj := extractSingleMember(t, out)
	if err := verifyObject(obj, "ea_"); err != nil {
		t.Fatalf("sealed object does not verify: %v", err)
	}
}

// extractSingleMember writes the sole object member of archive into a fresh
// temp file and returns its path, so tests can inspect the sealed object now
// that seal() cleans up its own staging directory.
func extractSingleMember(t *testing.T, archive string) string {
	t.Helper()
	members, err := archiveMembers(archive)
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 {
		t.Fatalf("%s holds %d members, want 1", archive, len(members))
	}
	obj := filepath.Join(t.TempDir(), "member.o")
	if err := os.WriteFile(obj, members[0].data, 0o644); err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestSealLeavesNoSideFiles(t *testing.T) {
	sealable(t)

	t.Run("success path", func(t *testing.T) {
		dir := t.TempDir()
		in := archive(t, dir, engineC)
		outDir := mkdirAll(t, dir, "out")
		out := filepath.Join(outDir, "libengine.a")
		if err := seal(in, "ea_", out); err != nil {
			t.Fatalf("seal: %v", err)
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
			t.Fatalf("unexpected files in output dir after success: %v, want only [libengine.a]", names)
		}
	})

	t.Run("error path", func(t *testing.T) {
		dir := t.TempDir()
		// Archive with no ea_* exports fails verifyObject after producing the staged .o/.exports.
		in := archive(t, dir, `static int helper(int x) { return x; } int (*keep)(int) = 0;`)
		outDir := mkdirAll(t, dir, "out")
		out := filepath.Join(outDir, "libengine.a")
		if err := seal(in, "ea_", out); err == nil {
			t.Fatal("seal succeeded on archive with no ea_* exports")
		}
		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("leftover files in output dir after error: %v, want none", names)
		}
	})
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
		f, ferr := elf.Open(extractSingleMember(t, out))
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

func assertNoArtifacts(t *testing.T, outDir, out string) {
	t.Helper()
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("os.Stat(%s) = %v, want os.ErrNotExist", out, err)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("os.ReadDir(%s): %v", outDir, err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected %s to be empty after failed seal, found %v", outDir, names)
	}
}

func TestSealForensicNonEmissionOnVerifyFailure(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	in := archive(t, dir, engineC)
	outDir := mkdirAll(t, dir, "out")
	out := filepath.Join(outDir, "libengine.a")

	err := seal(in, "other_", out)
	if err == nil || !strings.Contains(err.Error(), "export nothing") {
		t.Fatalf("seal with non-matching prefix: err = %v, want export nothing refusal", err)
	}
	assertNoArtifacts(t, outDir, out)
}

func TestSealForensicNonEmissionRemovesStaleOutput(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	in := archive(t, dir, engineC)
	outDir := mkdirAll(t, dir, "out")
	out := filepath.Join(outDir, "libengine.a")

	// Pre-populate out with a valid sealed archive from an earlier run.
	if err := seal(in, "ea_", out); err != nil {
		t.Fatalf("initial seal: %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("initial seal did not write %s: %v", out, err)
	}

	// Re-seal with a failing prefix; the stale archive must be removed and no
	// intermediates or staging directories may remain.
	err := seal(in, "other_", out)
	if err == nil || !strings.Contains(err.Error(), "export nothing") {
		t.Fatalf("re-seal with non-matching prefix: err = %v, want export nothing refusal", err)
	}
	assertNoArtifacts(t, outDir, out)
}

func TestSealForensicNonEmissionOnArchiveMismatch(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	in := archive(t, mkdirAll(t, dir, "in"), engineC)
	other := archive(t, mkdirAll(t, dir, "other"), commonC)
	outDir := mkdirAll(t, dir, "out")
	out := filepath.Join(outDir, "libengine.a")

	// Fake AR that exits 0 but writes a different archive instead of packing obj.
	fakeAR := filepath.Join(dir, "fake-ar.sh")
	script := fmt.Sprintf("#!/bin/sh\ncp %q \"$2\"\n", other)
	if err := os.WriteFile(fakeAR, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AR", fakeAR)

	err := seal(in, "ea_", out)
	if err == nil || !strings.Contains(err.Error(), "does not hold the verified object") {
		t.Fatalf("seal with mismatched ar output: err = %v, want archiveHoldsExactly refusal", err)
	}
	if strings.Contains(err.Error(), "removed") {
		t.Fatalf("error %q still contains misleading 'removed' wording", err)
	}
	assertNoArtifacts(t, outDir, out)
}

func TestSealInPlacePreservesInputOnFailureAndReplacesOnSuccess(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	workDir := mkdirAll(t, dir, "work")
	in := archive(t, workDir, engineC)
	origBytes, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}

	// Failed in-place seal must not delete the input archive or leave staging files.
	if err := seal(in, "other_", in); err == nil {
		t.Fatal("in-place seal with non-matching prefix succeeded, want error")
	}
	gotBytes, err := os.ReadFile(in)
	if err != nil {
		t.Fatalf("input archive missing after failed in-place seal: %v", err)
	}
	if !bytes.Equal(gotBytes, origBytes) {
		t.Fatal("input archive was modified by failed in-place seal")
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".gussetseal-") || strings.HasSuffix(e.Name(), ".exports") || e.Name() == "libengine.o" {
			t.Fatalf("unexpected staging artifact %q left after failed in-place seal", e.Name())
		}
	}

	// Successful in-place seal replaces the archive atomically.
	if err := seal(in, "ea_", in); err != nil {
		t.Fatalf("in-place seal: %v", err)
	}
	if err := verifyObject(extractSingleMember(t, in), "ea_"); err != nil {
		t.Fatalf("in-place sealed object does not verify: %v", err)
	}
}

func TestSealMissingParentDirFailsCleanly(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	in := archive(t, dir, engineC)
	out := filepath.Join(dir, "does-not-exist", "libengine.a")
	if err := seal(in, "ea_", out); err == nil {
		t.Fatal("seal into missing parent directory succeeded, want error")
	}
	if _, err := os.Stat(filepath.Dir(out)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing parent directory should not be created: stat err = %v", err)
	}
}

func TestSeal_TreatsAtAndDashPrefixedRelativePathsAsFiles(t *testing.T) {
	sealable(t)
	dir := t.TempDir()
	validArchive := archive(t, dir, engineC)
	validBytes, err := os.ReadFile(validArchive)
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)

	// Case 1: @file response-file injection into ld / toolchain.
	if err := os.WriteFile("inert_rsp.a", []byte("--inert-marker-flag\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("@inert_rsp.a", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := seal("@inert_rsp.a", "eng_", "out1.a"); err == nil {
		t.Fatal("seal of empty @inert_rsp.a unexpectedly succeeded")
	} else if strings.Contains(err.Error(), "--inert-marker-flag") || strings.Contains(err.Error(), "unrecognized option") {
		t.Fatalf("seal expanded @inert_rsp.a as a response file: %v", err)
	}

	// Case 2: leading '-' flag injection into ld / toolchain.
	if err := os.WriteFile("--inert-dash-marker.a", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := seal("--inert-dash-marker.a", "eng_", "out2.a"); err == nil {
		t.Fatal("seal of empty --inert-dash-marker.a unexpectedly succeeded")
	} else if strings.Contains(err.Error(), "unrecognized option") || strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("seal parsed --inert-dash-marker.a as a CLI option: %v", err)
	}

	// Valid archives with @-prefixed and --prefixed relative input/output paths must seal cleanly.
	for _, tc := range []struct {
		name string
		in   string
		out  string
	}{
		{name: "at-prefixed", in: "@valid_rsp.a", out: "@sealed_out.a"},
		{name: "dash-prefixed", in: "--valid-dash.a", out: "--sealed-out.a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasPrefix(tc.in, "@") {
				if err := os.WriteFile(strings.TrimPrefix(tc.in, "@"), []byte("--inert-marker-flag\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(tc.in, validBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := seal(tc.in, "ea_", tc.out); err != nil {
				t.Fatalf("seal(%q, ea_, %q): %v", tc.in, tc.out, err)
			}
			members, err := archiveMembers(tc.out)
			if err != nil || len(members) != 1 {
				t.Fatalf("archiveMembers(%q) = %d members, %v; want 1", tc.out, len(members), err)
			}
			obj := filepath.Join(t.TempDir(), "sealed.o")
			if err := os.WriteFile(obj, members[0].data, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := verifyObject(obj, "ea_"); err != nil {
				t.Fatalf("verifyObject: %v", err)
			}
		})
	}
}

func TestValidateELFSymbol(t *testing.T) {
	for _, good := range []string{
		"DW.ref.rust_eh_personality",
		"helper_common",
		"_ZN3foo3barE",
		"___asan_globals_registered",
		"sym$1",
	} {
		if err := validateELFSymbol(good); err != nil {
			t.Errorf("validateELFSymbol(%q) = %v, want nil", good, err)
		}
	}
	for _, bad := range []string{
		"",
		"@rspfile",
		"-flag",
		"--redefine-sym",
		"a=b",
		"sym with space",
		"sym\ttab",
		"sym\nnewline",
		"sym\x00nul",
	} {
		if err := validateELFSymbol(bad); err == nil {
			t.Errorf("validateELFSymbol(%q) = nil, want error", bad)
		}
	}
}

func TestLinuxObjcopyArgs(t *testing.T) {
	args, err := linuxObjcopyArgs("ea_", []string{"DW.ref.rust_eh_personality"}, []string{"helper_common", "___asan_globals_registered"}, "--obj.o")
	if err != nil {
		t.Fatalf("linuxObjcopyArgs: %v", err)
	}
	if len(args) < 2 || args[len(args)-2] != "--" || !filepath.IsAbs(args[len(args)-1]) {
		t.Fatalf("args = %q, want trailing \"--\" followed by absolute obj path", args)
	}
	wantSub := []string{
		"--redefine-sym=DW.ref.rust_eh_personality=DW.ref.rust_eh_personality.ea_",
		"--redefine-sym=helper_common=helper_common.ea_",
		"--keep-global-symbol=helper_common.ea_",
		"--keep-global-symbol=___asan_globals_registered",
	}
	joined := "\n" + strings.Join(args, "\n") + "\n"
	for _, w := range wantSub {
		if !strings.Contains(joined, "\n"+w+"\n") {
			t.Errorf("args %q missing %q", args, w)
		}
	}

	for _, bad := range []string{"@rsp", "-opt", "old=new", "has space"} {
		if _, err := linuxObjcopyArgs("ea_", []string{bad}, nil, "obj.o"); err == nil {
			t.Errorf("linuxObjcopyArgs accepted bad COMDAT group %q", bad)
		}
		if _, err := linuxObjcopyArgs("ea_", nil, []string{bad}, "obj.o"); err == nil {
			t.Errorf("linuxObjcopyArgs accepted bad common symbol %q", bad)
		}
	}
}

func TestDarwinLinkArgs_HandlesCommaAndSpecialPaths(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "dir,with,comma", "@in.a")
	obj := filepath.Join(dir, "dir,with,comma", "--out.o")
	list := filepath.Join(dir, "dir,with,comma", "--out.exports")

	args, err := darwinLinkArgs("arm64", obj, in, list)
	if err != nil {
		t.Fatalf("darwinLinkArgs: %v", err)
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-Wl,") {
			t.Fatalf("darwinLinkArgs used -Wl, (vulnerable to comma splitting): %q", args)
		}
	}
	// Verify -Xlinker pairs pass the exact comma-containing absolute paths intact.
	foundForceLoad := false
	foundExports := false
	for i := 0; i+3 < len(args); i++ {
		if args[i] == "-Xlinker" && args[i+1] == "-force_load" && args[i+2] == "-Xlinker" && args[i+3] == in {
			foundForceLoad = true
		}
		if args[i] == "-Xlinker" && args[i+1] == "-exported_symbols_list" && args[i+2] == "-Xlinker" && args[i+3] == list {
			foundExports = true
		}
	}
	if !foundForceLoad || !foundExports {
		t.Fatalf("darwinLinkArgs did not pass -Xlinker pairs with intact comma paths: %q", args)
	}

	if _, err := darwinLinkArgs("arm64", obj, "bad\x00.a", list); err == nil {
		t.Error("darwinLinkArgs accepted NUL byte in archive path")
	}
	if _, err := darwinLinkArgs("-badarch", obj, in, list); err == nil {
		t.Error("darwinLinkArgs accepted dash-prefixed arch")
	}
}
