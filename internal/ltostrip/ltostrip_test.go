package ltostrip

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// ltoSection is the section a Rust staticlib's std members carry, as this
// host's objcopy names it, and the asm that makes one.
func ltoSection() (name, asm string) {
	if runtime.GOOS == "darwin" {
		return "__LLVM,__bitcode", ".section __LLVM,__bitcode\n.byte 1,2,3,4\n.text\n"
	}
	return ".llvmbc", ".section .llvmbc,\"\",%progbits\n.byte 1,2,3,4\n.text\n"
}

// object compiles one C object defining symbol, with the LTO section when lto.
func object(t *testing.T, dir, file, symbol string, lto bool) string {
	t.Helper()
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Fatalf("no cc on PATH: cgo cannot work here either, so this test cannot run: %v", err)
	}
	src := "int " + symbol + " = 1;\n"
	if lto {
		_, asm := ltoSection()
		src += "__asm__(\"" + strings.NewReplacer("\n", "\\n", "\"", "\\\"").Replace(asm) + "\");\n"
	}
	c := filepath.Join(dir, file+".c")
	if err := os.WriteFile(c, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	o := filepath.Join(dir, file+".o")
	if out, err := exec.Command(cc, "-c", "-o", o, c).CombinedOutput(); err != nil {
		t.Fatalf("cc -c %s: %v\n%s", c, err, out)
	}
	return o
}

// archive builds an ar archive of the objects, with a symbol table.
func archive(t *testing.T, dir, name string, objs ...string) string {
	t.Helper()
	ar, err := exec.LookPath("ar")
	if err != nil {
		t.Fatalf("no ar on PATH: %v", err)
	}
	a := filepath.Join(dir, name)
	args := append([]string{"rcs", a}, objs...)
	if out, err := exec.Command(ar, args...).CombinedOutput(); err != nil {
		t.Fatalf("ar %v: %v\n%s", args, err, out)
	}
	return a
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestObjectSections(t *testing.T) {
	dir := t.TempDir()
	want, _ := ltoSection()

	got, err := ObjectSections(read(t, object(t, dir, "lto", "with_lto", true)))
	if err != nil || !slices.Equal(got, []string{want}) {
		t.Errorf("object with LTO IR: sections = %v, err = %v; want [%s]", got, err, want)
	}
	got, err = ObjectSections(read(t, object(t, dir, "clean", "without_lto", false)))
	if err != nil || len(got) != 0 {
		t.Errorf("clean object: sections = %v, err = %v; want none", got, err)
	}

	// A member the check cannot read is an error, never a clean result.
	for name, data := range map[string][]byte{
		"text":          []byte("not an object file at all"),
		"empty":         nil,
		"raw bitcode":   []byte("BC\xc0\xde and then some bitcode"),
		"truncated":     []byte("\x7fELF\x02\x01"),
		"fat mach-o":    {0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 0},
		"gnu ld script": []byte("INPUT(-lfoo)\n"),
	} {
		if _, err := ObjectSections(data); err == nil {
			t.Errorf("%s: got no error; an unreadable member must not look clean", name)
		}
	}
}

func TestReadArchive_RejectsMalformed(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.a")
	for name, data := range map[string]string{
		"no magic":       "hello",
		"short header":   "!<arch>\nfoo",
		"bad size field": "!<arch>\n" + strings.Repeat("x", 48) + "zzzzzzzzzz" + "`\n",
	} {
		if err := os.WriteFile(bad, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadArchive(bad); err == nil {
			t.Errorf("%s: ReadArchive accepted it", name)
		}
	}
}

func TestStrip_RemovesTheSectionAndKeepsEverythingElse(t *testing.T) {
	dir := t.TempDir()
	in := archive(t, dir, "in.a",
		object(t, dir, "a", "a_sym", true),
		object(t, dir, "b", "b_sym", false),
		object(t, dir, "c", "c_sym", true))
	if f, err := Scan(in); err != nil || len(f) != 2 {
		t.Fatalf("setup: Scan(in) = %v, %v; want two findings", f, err)
	}
	before := read(t, in)

	out := filepath.Join(dir, "out.a")
	res, err := Strip(context.Background(), in, out)
	if err != nil {
		t.Fatalf("Strip: %v", err)
	}
	if res.Members != 3 || res.Stripped != 2 || res.Tool == "" {
		t.Errorf("Result = %+v; want 3 members, 2 stripped, a tool named", res)
	}
	if f, err := Scan(out); err != nil || len(f) != 0 {
		t.Errorf("Scan(out) = %v, %v; want clean", f, err)
	}
	if !bytes.Equal(read(t, in), before) {
		t.Error("Strip changed its input when writing a separate output")
	}
	// Same members, same globals.
	was, _ := ReadArchive(in)
	now, err := ReadArchive(out)
	if err != nil || len(now) != len(was) {
		t.Fatalf("members after = %d (%v), before = %d", len(now), err, len(was))
	}
	for i := range now {
		a, _ := definedGlobals(was[i].Data)
		b, _ := definedGlobals(now[i].Data)
		if now[i].Name != was[i].Name || !slices.Equal(a, b) || len(b) == 0 {
			t.Errorf("member %d: %s %v became %s %v", i, was[i].Name, a, now[i].Name, b)
		}
	}
}

func TestStrip_InPlaceAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	a := archive(t, dir, "x.a", object(t, dir, "a", "a_sym", true))
	if _, err := Strip(context.Background(), a, a); err != nil {
		t.Fatalf("in place: %v", err)
	}
	if f, err := Scan(a); err != nil || len(f) != 0 {
		t.Fatalf("after in-place strip: %v, %v", f, err)
	}
	// A second run finds nothing to remove, so it needs no tool at all.
	t.Setenv("OBJCOPY", filepath.Join(dir, "no-such-objcopy"))
	first := read(t, a)
	res, err := Strip(context.Background(), a, a)
	if err != nil || res.Stripped != 0 || res.Tool != "" {
		t.Fatalf("second strip = %+v, %v; want a no-op with no tool", res, err)
	}
	if !bytes.Equal(read(t, a), first) {
		t.Error("a no-op strip changed the archive")
	}
}

// A tool that exits 0 and removes nothing must not read as success.
func TestStrip_VerifiesWhatTheToolDid(t *testing.T) {
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("no true(1): %v", err)
	}
	dir := t.TempDir()
	in := archive(t, dir, "in.a", object(t, dir, "a", "a_sym", true))
	out := filepath.Join(dir, "out.a")
	if err := os.WriteFile(out, []byte("previous"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBJCOPY", truePath)
	if _, err := Strip(context.Background(), in, out); err == nil || !strings.Contains(err.Error(), "still has") {
		t.Fatalf("Strip with a tool that removes nothing: err = %v; want a 'still has' refusal", err)
	}
	if got := read(t, out); string(got) != "previous" {
		t.Errorf("a refused strip replaced the output: %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*.tmp")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

// rawArchive writes an ar archive of the given members byte by byte, so a
// member the host's ar would refuse or drop (Apple's ranlib silently omits a
// non-object) is still in it.
func rawArchive(t *testing.T, path string, members ...Member) {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("!<arch>\n")
	for _, m := range members {
		fmt.Fprintf(&b, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", m.Name+"/", 0, 0, 0, "644", len(m.Data))
		b.Write(m.Data)
		if len(m.Data)%2 == 1 {
			b.WriteByte('\n')
		}
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStrip_RefusesWhatItCannotInspect(t *testing.T) {
	dir := t.TempDir()
	good := read(t, object(t, dir, "a", "a_sym", true))
	in := filepath.Join(dir, "in.a")
	rawArchive(t, in,
		Member{Name: "a.o", Data: good},
		Member{Name: "notes.o", Data: []byte("plain text, not an object")})
	if _, err := ReadArchive(in); err != nil {
		t.Fatalf("setup: the hand-built archive does not parse: %v", err)
	}
	out := filepath.Join(dir, "out.a")
	if _, err := Strip(context.Background(), in, out); err == nil {
		t.Fatal("Strip accepted an archive with a member it cannot read")
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a refused strip wrote its output")
	}
}

func TestFindTool_ProbesBeforeTrusting(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "objcopy")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho 'dyld: Library not loaded: libLLVM.dylib' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBJCOPY", broken)
	_, err := FindTool(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not run") || !strings.Contains(err.Error(), "libLLVM") {
		t.Fatalf("FindTool with a tool that cannot load: err = %v; want it named with the loader's own message", err)
	}
}

func TestStripTree(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "build", "pkg", "out")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	dirty := archive(t, nested, "libx.a", object(t, nested, "a", "a_sym", true))
	clean := archive(t, root, "liby.a", object(t, root, "b", "b_sym", false))
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("not a library"), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := StripTree(context.Background(), root)
	if err != nil || n != 1 {
		t.Fatalf("StripTree = %d, %v; want one archive rewritten", n, err)
	}
	for _, p := range []string{dirty, clean} {
		if f, err := Scan(p); err != nil || len(f) != 0 {
			t.Errorf("Scan(%s) = %v, %v", p, f, err)
		}
	}
}

// GNU ar stores a name over 15 bytes as "/offset" into the "//" table and ends a
// short one with "/". Objcopy rebuilds that table, so only the resolved name can
// be compared between an archive and its stripped copy; comparing the raw field
// made every Linux strip look like a reordering.
func TestReadArchive_ResolvesGNULongNames(t *testing.T) {
	long1, long2 := "a_very_long_member_name.o", "another_quite_long_name.o"
	build := func(refs ...string) []byte {
		var b bytes.Buffer
		b.WriteString("!<arch>\n")
		member := func(field string, body string) {
			fmt.Fprintf(&b, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", field, 0, 0, 0, "644", len(body))
			b.WriteString(body)
			if len(body)%2 == 1 {
				b.WriteByte('\n')
			}
		}
		table := long1 + "/\n" + long2 + "/\n"
		member("//", table)
		for i, r := range refs {
			member(r, fmt.Sprintf("body%d", i))
		}
		return b.Bytes()
	}
	path := filepath.Join(t.TempDir(), "gnu.a")
	write := func(data []byte) {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(build("/0", fmt.Sprintf("/%d", len(long1)+2), "short.o/"))
	members, err := ReadArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range members {
		got = append(got, m.Name)
	}
	if want := []string{long1, long2, "short.o"}; !slices.Equal(got, want) {
		t.Errorf("names = %q, want %q", got, want)
	}

	// A reference outside the table, or into a table that is not there, is an
	// error: a name it cannot resolve is a name it cannot compare.
	write(build("/9999"))
	if _, err := ReadArchive(path); err == nil {
		t.Error("a long-name reference past the end of the table was accepted")
	}
	write(build("/abc"))
	if _, err := ReadArchive(path); err == nil {
		t.Error("a non-numeric long-name reference was accepted")
	}
}

// syntheticELF64 builds a minimal valid little-endian 64-bit ELF relocatable
// object containing one extra section with the given name and type.
func syntheticELF64(secName string, secType elf.SectionType) []byte {
	shstrtab := []byte("\x00.shstrtab\x00" + secName + "\x00")
	nameOff := uint32(len("\x00.shstrtab\x00"))
	secData := []byte{1, 2, 3, 4}

	const ehdrSize = 64
	const shdrSize = 64
	shstrOff := uint64(ehdrSize)
	dataOff := shstrOff + uint64(len(shstrtab))
	// Align section header table to 8 bytes.
	shoff := (dataOff + uint64(len(secData)) + 7) &^ 7

	buf := make([]byte, shoff+3*shdrSize)
	// ELF header
	copy(buf[0:4], "\x7fELF")
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(elf.ET_REL))
	binary.LittleEndian.PutUint16(buf[18:20], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint64(buf[40:48], shoff)
	binary.LittleEndian.PutUint16(buf[52:54], ehdrSize)
	binary.LittleEndian.PutUint16(buf[58:60], shdrSize)
	binary.LittleEndian.PutUint16(buf[60:62], 3) // 3 section headers: null, .shstrtab, secName
	binary.LittleEndian.PutUint16(buf[62:64], 1) // shstrndx = 1

	copy(buf[shstrOff:], shstrtab)
	copy(buf[dataOff:], secData)

	// Section 1: .shstrtab
	s1 := buf[shoff+shdrSize:]
	binary.LittleEndian.PutUint32(s1[0:4], 1)
	binary.LittleEndian.PutUint32(s1[4:8], uint32(elf.SHT_STRTAB))
	binary.LittleEndian.PutUint64(s1[24:32], shstrOff)
	binary.LittleEndian.PutUint64(s1[32:40], uint64(len(shstrtab)))

	// Section 2: secName
	s2 := buf[shoff+2*shdrSize:]
	binary.LittleEndian.PutUint32(s2[0:4], nameOff)
	binary.LittleEndian.PutUint32(s2[4:8], uint32(secType))
	binary.LittleEndian.PutUint64(s2[24:32], dataOff)
	binary.LittleEndian.PutUint64(s2[32:40], uint64(len(secData)))

	return buf
}

// syntheticMachO64 builds a minimal valid little-endian 64-bit Mach-O object
// with one LC_SEGMENT_64 carrying segName and optional secName (empty means
// Nsect == 0).
func syntheticMachO64(segName, secName string) []byte {
	const (
		hdrSize = 32
		segSize = 72
		secSize = 80
	)
	nsect := uint32(0)
	cmdSize := uint32(segSize)
	if secName != "" {
		nsect = 1
		cmdSize += secSize
	}
	buf := make([]byte, hdrSize+cmdSize)
	binary.LittleEndian.PutUint32(buf[0:4], macho.Magic64)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(macho.CpuAmd64))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(macho.TypeObj))
	binary.LittleEndian.PutUint32(buf[16:20], 1)       // Ncmd
	binary.LittleEndian.PutUint32(buf[20:24], cmdSize) // Cmdsz

	seg := buf[hdrSize:]
	binary.LittleEndian.PutUint32(seg[0:4], uint32(macho.LoadCmdSegment64))
	binary.LittleEndian.PutUint32(seg[4:8], cmdSize)
	copy(seg[8:24], segName)
	binary.LittleEndian.PutUint32(seg[64:68], nsect)

	if secName != "" {
		sec := seg[segSize:]
		copy(sec[0:16], secName)
		copy(sec[16:32], segName)
	}
	return buf
}

func TestObjectSections_AllDisallowedVariants(t *testing.T) {
	elfCases := []struct {
		name    string
		secName string
		secType elf.SectionType
	}{
		{"llvm.lto", ".llvm.lto", elf.SHT_PROGBITS},
		{"gnu.lto_", ".gnu.lto_.inline.1", elf.SHT_PROGBITS},
		{"gnu.debuglto_", ".gnu.debuglto_.debug_info", elf.SHT_PROGBITS},
		{"llvmbc", ".llvmbc", elf.SHT_PROGBITS},
		{"llvmcmd", ".llvmcmd", elf.SHT_PROGBITS},
		{"SHT_LLVM_LTO", ".custom_lto", shtLLVMLTO},
	}
	for _, tc := range elfCases {
		t.Run("elf/"+tc.name, func(t *testing.T) {
			got, err := ObjectSections(syntheticELF64(tc.secName, tc.secType))
			if err != nil || !slices.Equal(got, []string{tc.secName}) {
				t.Errorf("ObjectSections(%s) = %v, %v; want [%s]", tc.name, got, err, tc.secName)
			}
		})
	}

	machoCases := []struct {
		name    string
		segName string
		secName string
		want    string
	}{
		{"__LLVM,__bitcode", "__LLVM", "__bitcode", "__LLVM,__bitcode"},
		{"__GNU_LTO,__lto", "__GNU_LTO", "__lto", "__GNU_LTO,__lto"},
	}
	for _, tc := range machoCases {
		t.Run("macho/"+tc.name, func(t *testing.T) {
			got, err := ObjectSections(syntheticMachO64(tc.segName, tc.secName))
			if err != nil || !slices.Equal(got, []string{tc.want}) {
				t.Errorf("ObjectSections(%s) = %v, %v; want [%s]", tc.name, got, err, tc.want)
			}
		})
	}

	t.Run("macho/empty___LLVM", func(t *testing.T) {
		if _, err := ObjectSections(syntheticMachO64("__LLVM", "")); err == nil || !strings.Contains(err.Error(), "empty LTO segment __LLVM") {
			t.Errorf("empty __LLVM segment: err = %v; want empty LTO segment error", err)
		}
	})
}

func TestStripObject_RemovesLTOAndPreservesGlobals(t *testing.T) {
	dir := t.TempDir()
	in := object(t, dir, "obj", "obj_sym", true)
	before := read(t, in)
	out := filepath.Join(dir, "stripped.o")

	res, err := StripObject(context.Background(), in, out)
	if err != nil {
		t.Fatalf("StripObject: %v", err)
	}
	if res.Members != 1 || res.Stripped != 1 || res.Tool == "" || len(res.Removed) == 0 {
		t.Errorf("Result = %+v; want 1 member, 1 stripped, non-empty tool and removed", res)
	}
	if secs, err := ObjectSections(read(t, out)); err != nil || len(secs) != 0 {
		t.Errorf("stripped object still has sections %v (err=%v)", secs, err)
	}
	if !bytes.Equal(read(t, in), before) {
		t.Error("StripObject modified its input when writing a separate output")
	}
	wasGlobals, _ := definedGlobals(before)
	nowGlobals, _ := definedGlobals(read(t, out))
	if !slices.Equal(wasGlobals, nowGlobals) || len(nowGlobals) == 0 {
		t.Errorf("globals changed: before=%v after=%v", wasGlobals, nowGlobals)
	}

	// Idempotent in-place: second call needs no objcopy.
	t.Setenv("OBJCOPY", filepath.Join(dir, "no-such-objcopy"))
	cleanBefore := read(t, out)
	res2, err := StripObject(context.Background(), out, out)
	if err != nil || res2.Stripped != 0 || res2.Tool != "" {
		t.Fatalf("second StripObject = %+v, %v; want no-op with no tool", res2, err)
	}
	if !bytes.Equal(read(t, out), cleanBefore) {
		t.Error("no-op StripObject changed the object")
	}
}

func TestStripObject_VerifiesWhatTheToolDid(t *testing.T) {
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Fatalf("no true(1) on PATH: %v", err)
	}
	dir := t.TempDir()
	in := object(t, dir, "obj", "obj_sym", true)
	out := filepath.Join(dir, "out.o")
	if err := os.WriteFile(out, []byte("previous"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBJCOPY", truePath)
	if _, err := StripObject(context.Background(), in, out); err == nil || !strings.Contains(err.Error(), "still has") {
		t.Fatalf("StripObject with a tool that removes nothing: err = %v; want a 'still has' refusal", err)
	}
	if got := string(read(t, out)); got != "previous" {
		t.Errorf("a refused StripObject replaced the output: %q", got)
	}
}

func TestStrip_HyphenPrefixedRelativeOutputPath(t *testing.T) {
	dir := t.TempDir()
	in := archive(t, dir, "in.a", object(t, dir, "a", "a_sym", true))
	outDir := filepath.Join(dir, "-out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	relOut := filepath.Join("-out", "lib.a")
	res, err := Strip(context.Background(), in, relOut)
	if err != nil {
		t.Fatalf("Strip to hyphen-prefixed relative path %q: %v", relOut, err)
	}
	if res.Members != 1 || res.Stripped != 1 || res.Tool == "" {
		t.Errorf("Result = %+v; want 1 member, 1 stripped, a tool named", res)
	}
	if f, err := Scan(relOut); err != nil || len(f) != 0 {
		t.Errorf("Scan(%q) = %v, %v; want clean", relOut, f, err)
	}
	if left, _ := filepath.Glob(filepath.Join(outDir, ".*.tmp")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

func TestStripObject_HyphenPrefixedRelativeOutputPath(t *testing.T) {
	dir := t.TempDir()
	in := object(t, dir, "a", "a_sym", true)
	if err := os.MkdirAll(filepath.Join(dir, "-out"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	relOut := filepath.Join("-out", "a.o")
	if _, err := StripObject(context.Background(), in, relOut); err != nil {
		t.Fatalf("StripObject to hyphen-prefixed relative path %q: %v", relOut, err)
	}
	if secs, err := ObjectSections(read(t, relOut)); err != nil || len(secs) != 0 {
		t.Errorf("stripped object still has sections %v (err=%v)", secs, err)
	}
}

func TestStrip_CleanInPlacePreservesModeInodeAndMtime(t *testing.T) {
	dir := t.TempDir()
	p := archive(t, dir, "clean.a", object(t, dir, "b", "b_sym", false))
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}

	// objcopy must not be invoked on a clean archive.
	t.Setenv("OBJCOPY", filepath.Join(dir, "no-such-objcopy"))

	res, err := Strip(context.Background(), p, p)
	if err != nil {
		t.Fatalf("Strip clean in-place: %v", err)
	}
	if res.Stripped != 0 || res.Tool != "" {
		t.Fatalf("Result = %+v; want 0 stripped and empty tool", res)
	}

	checkUnchanged := func(label string) {
		t.Helper()
		after, err := os.Stat(p)
		if err != nil {
			t.Fatalf("%s: Stat: %v", label, err)
		}
		if after.Mode().Perm() != 0o640 {
			t.Errorf("%s: mode = %o, want 0640", label, after.Mode().Perm())
		}
		if !os.SameFile(before, after) {
			t.Errorf("%s: the file was replaced, want it left in place", label)
		}
		if !after.ModTime().Equal(before.ModTime()) {
			t.Errorf("%s: mtime changed from %v to %v", label, before.ModTime(), after.ModTime())
		}
	}
	checkUnchanged("Strip")

	n, err := StripTree(context.Background(), dir)
	if err != nil || n != 0 {
		t.Fatalf("StripTree on clean tree = %d, %v; want 0, nil", n, err)
	}
	checkUnchanged("StripTree")
}

func TestStrip_PreservesPermissions(t *testing.T) {
	for _, perm := range []os.FileMode{0o600, 0o640} {
		t.Run(fmt.Sprintf("%04o", perm), func(t *testing.T) {
			dir := t.TempDir()
			in := archive(t, dir, "in.a", object(t, dir, "a", "a_sym", true))
			if err := os.Chmod(in, perm); err != nil {
				t.Fatal(err)
			}

			out := filepath.Join(dir, "out.a")
			if _, err := Strip(context.Background(), in, out); err != nil {
				t.Fatalf("Strip separate output: %v", err)
			}
			info, err := os.Stat(out)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != perm {
				t.Errorf("separate output mode = %04o, want %04o", got, perm)
			}

			if _, err := Strip(context.Background(), in, in); err != nil {
				t.Fatalf("Strip in-place: %v", err)
			}
			info, err = os.Stat(in)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != perm {
				t.Errorf("in-place output mode = %04o, want %04o", got, perm)
			}
		})
	}
}

func TestStrip_AllowsDashAndAtPrefixedRelativePaths(t *testing.T) {
	dir := t.TempDir()
	in := archive(t, dir, "input_lto.a", object(t, dir, "a", "a_sym", true))
	t.Chdir(dir)

	// Adjacent response file that objcopy would expand if an @-prefixed path were
	// passed uncanonicalized.
	if err := os.WriteFile("inert_rsp_dir", []byte("--inert-marker-flag\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, relOut := range []string{
		"--inert-opt-dir/out.a",
		"@inert_rsp_dir/out.a",
		"--out.a",
		"@inert_rsp_out.a",
	} {
		t.Run(relOut, func(t *testing.T) {
			if d := filepath.Dir(relOut); d != "." {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			res, err := Strip(context.Background(), filepath.Base(in), relOut)
			if err != nil {
				t.Fatalf("Strip(..., %q): %v", relOut, err)
			}
			if res.Stripped != 1 {
				t.Fatalf("Stripped = %d, want 1", res.Stripped)
			}
			if f, err := Scan(relOut); err != nil || len(f) != 0 {
				t.Fatalf("Scan(%q) = %v, %v; want clean", relOut, f, err)
			}
		})
	}
}

func TestBoundedReadsAndParseLimits(t *testing.T) {
	t.Run("exceeds byte limit", func(t *testing.T) {
		orig := maxArchiveBytes
		maxArchiveBytes = 128
		t.Cleanup(func() { maxArchiveBytes = orig })

		dir := t.TempDir()
		in := archive(t, dir, "big.a", object(t, dir, "a", "a_sym", true))
		out := filepath.Join(dir, "out.a")
		if err := os.WriteFile(out, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := ReadArchive(in); err == nil || !strings.Contains(err.Error(), "exceeds maximum archive size") {
			t.Errorf("ReadArchive = %v; want size limit error", err)
		}
		if _, err := Scan(in); err == nil || !strings.Contains(err.Error(), "exceeds maximum archive size") {
			t.Errorf("Scan = %v; want size limit error", err)
		}
		if _, err := Strip(context.Background(), in, out); err == nil || !strings.Contains(err.Error(), "exceeds maximum archive size") {
			t.Errorf("Strip = %v; want size limit error", err)
		}
		if got := string(read(t, out)); got != "keep" {
			t.Errorf("Strip modified existing output on byte-limit rejection: %q", got)
		}
	})

	t.Run("exceeds member limit", func(t *testing.T) {
		orig := maxMembers
		maxMembers = 2
		t.Cleanup(func() { maxMembers = orig })

		dir := t.TempDir()
		obj := read(t, object(t, dir, "a", "a_sym", false))

		okPath := filepath.Join(dir, "ok.a")
		rawArchive(t, okPath,
			Member{Name: "m1.o", Data: obj},
			Member{Name: "m2.o", Data: obj})
		if members, err := ReadArchive(okPath); err != nil || len(members) != 2 {
			t.Fatalf("ReadArchive at exact member limit = %d, %v; want 2, nil", len(members), err)
		}

		tooMany := filepath.Join(dir, "toomany.a")
		rawArchive(t, tooMany,
			Member{Name: "m1.o", Data: obj},
			Member{Name: "m2.o", Data: obj},
			Member{Name: "m3.o", Data: obj})
		out := filepath.Join(dir, "out.a")
		if err := os.WriteFile(out, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := ReadArchive(tooMany); err == nil || !strings.Contains(err.Error(), "member count exceeds maximum") {
			t.Errorf("ReadArchive = %v; want member limit error", err)
		}
		if _, err := Scan(tooMany); err == nil || !strings.Contains(err.Error(), "member count exceeds maximum") {
			t.Errorf("Scan = %v; want member limit error", err)
		}
		if _, err := Strip(context.Background(), tooMany, out); err == nil || !strings.Contains(err.Error(), "member count exceeds maximum") {
			t.Errorf("Strip = %v; want member limit error", err)
		}
		if got := string(read(t, out)); got != "keep" {
			t.Errorf("Strip modified existing output on member-limit rejection: %q", got)
		}
	})

	t.Run("overflow-prone header sizes", func(t *testing.T) {
		dir := t.TempDir()
		out := filepath.Join(dir, "out.a")
		if err := os.WriteFile(out, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, sizeField := range []string{"9999999999", "2147483647"} {
			bad := filepath.Join(dir, "overflow_"+sizeField+".a")
			hdr := fmt.Sprintf("%-16s%-12d%-6d%-6d%-8s%-10s`\n", "a.o/", 0, 0, 0, "644", sizeField)
			if err := os.WriteFile(bad, []byte("!<arch>\n"+hdr+"body"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadArchive(bad); err == nil {
				t.Errorf("size %s: ReadArchive accepted overflow-prone header", sizeField)
			}
			if _, err := Scan(bad); err == nil {
				t.Errorf("size %s: Scan accepted overflow-prone header", sizeField)
			}
			if _, err := Strip(context.Background(), bad, out); err == nil {
				t.Errorf("size %s: Strip accepted overflow-prone header", sizeField)
			}
			if got := string(read(t, out)); got != "keep" {
				t.Errorf("size %s: Strip modified existing output: %q", sizeField, got)
			}
		}
	})

	t.Run("odd-sized final member without trailing pad", func(t *testing.T) {
		hdr := fmt.Sprintf("%-16s%-12d%-6d%-6d%-8s%-10d`\n", "odd.o/", 0, 0, 0, "644", 3)
		data := []byte("!<arch>\n" + hdr + "abc")
		members, err := parseArchive("odd.a", data)
		if err != nil {
			t.Fatalf("parseArchive odd-sized final member: %v", err)
		}
		if len(members) != 1 || members[0].Name != "odd.o" || string(members[0].Data) != "abc" {
			t.Errorf("members = %+v; want single odd.o with 'abc'", members)
		}
	})
}

func TestToolPath_RejectsNUL(t *testing.T) {
	if _, err := ToolPath("bad\x00path.a"); err == nil {
		t.Fatal("ToolPath accepted a path containing a NUL byte")
	}
	abs, err := ToolPath("--relative.a")
	if err != nil {
		t.Fatalf("ToolPath(--relative.a): %v", err)
	}
	if !filepath.IsAbs(abs) || strings.HasPrefix(abs, "-") || strings.HasPrefix(abs, "@") {
		t.Fatalf("ToolPath(--relative.a) = %q, want absolute safe path", abs)
	}
}
