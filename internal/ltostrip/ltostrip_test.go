package ltostrip

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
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

// coffObject builds a minimal valid x86_64 COFF relocatable object containing
// a .text section, one defined external global symbol, one undefined external
// symbol, one static local symbol, and optionally .llvmbc and .llvmcmd
// sections.
func coffObject(t *testing.T, globalSym string, withLTO bool) []byte {
	t.Helper()
	if len(globalSym) > 8 {
		t.Fatalf("coffObject helper expects short <=8-byte symbol name, got %q", globalSym)
	}
	type secSpec struct {
		name string
		data []byte
		char uint32
	}
	secs := []secSpec{
		{name: ".text", data: []byte{0xc3, 0x90, 0x90, 0x90}, char: 0x60000020},
	}
	if withLTO {
		secs = append(secs,
			secSpec{name: ".llvmbc", data: []byte{1, 2, 3, 4}, char: 0x00000800},
			secSpec{name: ".llvmcmd", data: []byte{5, 6, 7, 8}, char: 0x00000800},
		)
	}

	const (
		fileHeaderSize    = 20
		sectionHeaderSize = 40
		symbolSize        = 18
	)
	dataStart := uint32(fileHeaderSize + len(secs)*sectionHeaderSize)
	offsets := make([]uint32, len(secs))
	cur := dataStart
	for i, s := range secs {
		offsets[i] = cur
		cur += uint32(len(s.data))
	}
	symTableOff := cur

	type coffSym struct {
		name         string
		value        uint32
		sectionNum   int16
		storageClass uint8
	}
	syms := []coffSym{
		{name: globalSym, value: 0, sectionNum: 1, storageClass: 2},  // defined external
		{name: "ext_ref", value: 0, sectionNum: 0, storageClass: 2},  // undefined external
		{name: "local_s", value: 0, sectionNum: 1, storageClass: 3},  // static local
		{name: "comm_sy", value: 16, sectionNum: 0, storageClass: 2}, // COFF common
	}

	var buf bytes.Buffer
	// IMAGE_FILE_HEADER
	_ = binary.Write(&buf, binary.LittleEndian, pe.FileHeader{
		Machine:              pe.IMAGE_FILE_MACHINE_AMD64,
		NumberOfSections:     uint16(len(secs)),
		PointerToSymbolTable: symTableOff,
		NumberOfSymbols:      uint32(len(syms)),
	})
	// IMAGE_SECTION_HEADER entries
	for i, s := range secs {
		var hdr [sectionHeaderSize]byte
		copy(hdr[0:8], s.name)
		binary.LittleEndian.PutUint32(hdr[16:20], uint32(len(s.data)))
		binary.LittleEndian.PutUint32(hdr[20:24], offsets[i])
		binary.LittleEndian.PutUint32(hdr[36:40], s.char)
		buf.Write(hdr[:])
	}
	// Section raw data
	for _, s := range secs {
		buf.Write(s.data)
	}
	// COFF symbol table
	for _, sym := range syms {
		var rec [symbolSize]byte
		copy(rec[0:8], sym.name)
		binary.LittleEndian.PutUint32(rec[8:12], sym.value)
		binary.LittleEndian.PutUint16(rec[12:14], uint16(sym.sectionNum))
		rec[16] = sym.storageClass
		buf.Write(rec[:])
	}
	// COFF string table (4-byte size field = 4, no long strings)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4))
	return buf.Bytes()
}

func TestPECOFF_ObjectSectionsGlobalsAndStrip(t *testing.T) {
	dirty := coffObject(t, "gus_fn1", true)
	clean := coffObject(t, "gus_fn2", false)

	secs, err := ObjectSections(dirty)
	if err != nil {
		t.Fatalf("ObjectSections(dirty PE/COFF): %v", err)
	}
	if !slices.Equal(secs, []string{".llvmbc", ".llvmcmd"}) {
		t.Fatalf("ObjectSections(dirty PE/COFF) = %v, want [.llvmbc .llvmcmd]", secs)
	}

	cleanSecs, err := ObjectSections(clean)
	if err != nil || len(cleanSecs) != 0 {
		t.Fatalf("ObjectSections(clean PE/COFF) = %v, %v; want empty", cleanSecs, err)
	}

	globals, err := definedGlobals(dirty)
	if err != nil {
		t.Fatalf("definedGlobals(dirty PE/COFF): %v", err)
	}
	if want := []string{"comm_sy", "gus_fn1"}; !slices.Equal(globals, want) {
		t.Fatalf("definedGlobals(dirty PE/COFF) = %v, want %v", globals, want)
	}

	dir := t.TempDir()
	in := filepath.Join(dir, "win.a")
	rawArchive(t, in,
		Member{Name: "a.obj", Data: dirty},
		Member{Name: "b.obj", Data: clean},
	)
	findings, err := Scan(in)
	if err != nil {
		t.Fatalf("Scan(PE/COFF archive): %v", err)
	}
	if len(findings) != 2 {
		t.Fatalf("Scan(PE/COFF archive) = %v; want 2 findings", findings)
	}

	// Verify NUL-terminated COFF long names in "//" table also parse.
	var coffLong bytes.Buffer
	coffLong.WriteString("!<arch>\n")
	table := "very_long_coff_member_name.obj\x00"
	fmt.Fprintf(&coffLong, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", "//", 0, 0, 0, "644", len(table))
	coffLong.WriteString(table)
	if len(table)%2 == 1 {
		coffLong.WriteByte('\n')
	}
	fmt.Fprintf(&coffLong, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", "/0", 0, 0, 0, "644", len(clean))
	coffLong.Write(clean)
	if len(clean)%2 == 1 {
		coffLong.WriteByte('\n')
	}
	longPath := filepath.Join(dir, "long.lib")
	if err := os.WriteFile(longPath, coffLong.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	longMembers, err := ReadArchive(longPath)
	if err != nil || len(longMembers) != 1 || longMembers[0].Name != "very_long_coff_member_name.obj" {
		t.Fatalf("ReadArchive(COFF long names) = %+v, %v", longMembers, err)
	}

	// Strip the PE/COFF archive end-to-end when the host objcopy supports PE/COFF.
	out := filepath.Join(dir, "win_stripped.a")
	res, err := Strip(context.Background(), in, out)
	if err != nil {
		// GNU binutils on some non-Windows hosts may be built without PE/COFF BFD support;
		// llvm-objcopy / rust-objcopy always supports PE/COFF.
		if strings.Contains(err.Error(), "file format not recognized") {
			t.Skipf("host objcopy lacks PE/COFF target support: %v", err)
		}
		t.Fatalf("Strip(PE/COFF archive): %v", err)
	}
	if res.Members != 2 || res.Stripped != 1 || !slices.Equal(res.Removed, []string{".llvmbc", ".llvmcmd"}) {
		t.Fatalf("Strip(PE/COFF) Result = %+v; want Members=2, Stripped=1, Removed=[.llvmbc .llvmcmd]", res)
	}
	if after, err := Scan(out); err != nil || len(after) != 0 {
		t.Fatalf("Scan(stripped PE/COFF) = %v, %v; want clean", after, err)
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
