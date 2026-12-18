package ltostrip

import (
	"bytes"
	"context"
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

func TestStrip_HyphenPrefixedPathUsesOptionTerminator(t *testing.T) {
	base := t.TempDir()
	in := archive(t, base, "in.a", object(t, base, "a", "a_sym", true))

	// Relative directory starting with '-' would be parsed as a flag by objcopy
	// without '--' before the temporary path.
	hyphenDir := filepath.Join(base, "-out-dir")
	if err := os.MkdirAll(hyphenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	relOut := filepath.Join("-out-dir", "out.a")
	res, err := Strip(context.Background(), in, relOut)
	if err != nil {
		t.Fatalf("Strip to hyphen-prefixed relative path: %v", err)
	}
	if res.Stripped != 1 {
		t.Fatalf("Stripped = %d, want 1", res.Stripped)
	}
	if f, err := Scan(relOut); err != nil || len(f) != 0 {
		t.Fatalf("Scan(%s) = %v, %v; want clean", relOut, f, err)
	}

	// Also verify via a wrapper script that "--" immediately precedes the temp path.
	realTool, err := FindTool(context.Background())
	if err != nil {
		t.Fatalf("FindTool: %v", err)
	}
	argsLog := filepath.Join(base, "args.log")
	wrapper := filepath.Join(base, "wrap-objcopy")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then exec %q \"$@\"; fi\nprintf '%%s\\n' \"$@\" > %q\nexec %q \"$@\"\n", realTool, argsLog, realTool)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBJCOPY", wrapper)

	relOut2 := filepath.Join("-out-dir", "out2.a")
	if _, err := Strip(context.Background(), in, relOut2); err != nil {
		t.Fatalf("Strip via wrapper: %v", err)
	}
	logged := strings.Split(strings.TrimSpace(string(read(t, argsLog))), "\n")
	if len(logged) < 2 || logged[len(logged)-2] != "--" {
		t.Fatalf("objcopy args = %q; want '--' immediately before the temporary path", logged)
	}
	if !strings.HasPrefix(logged[len(logged)-1], "-out-dir/") {
		t.Fatalf("last arg = %q; want hyphen-prefixed relative path", logged[len(logged)-1])
	}
}

func TestStrip_PreservesPermissions(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		lto  bool
		mode os.FileMode
	}{
		{"stripped 0640", true, 0o640},
		{"stripped 0600", true, 0o600},
		{"clean copy 0640", false, 0o640},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := t.TempDir()
			in := archive(t, sub, "in.a", object(t, sub, "a", "a_sym", tc.lto))
			if err := os.Chmod(in, tc.mode); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".a")
			if _, err := Strip(context.Background(), in, out); err != nil {
				t.Fatalf("Strip: %v", err)
			}
			info, err := os.Stat(out)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tc.mode {
				t.Errorf("output mode = %o, want %o", got, tc.mode)
			}
		})
	}
}

func TestStrip_SkipsNoOpInPlaceRewrite(t *testing.T) {
	dir := t.TempDir()
	clean := archive(t, dir, "clean.a", object(t, dir, "b", "b_sym", false))
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(clean, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(clean)
	if err != nil {
		t.Fatal(err)
	}

	res, err := Strip(context.Background(), clean, clean)
	if err != nil {
		t.Fatalf("Strip clean in-place: %v", err)
	}
	if res.Stripped != 0 || res.Tool != "" {
		t.Fatalf("Result = %+v; want no-op", res)
	}
	afterInfo, err := os.Stat(clean)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		t.Error("clean in-place archive was replaced with a new inode")
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Errorf("clean in-place archive mtime changed: %v -> %v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
}

func TestWalkArchiveReader_EnforcesCeilingsAndOverflowBounds(t *testing.T) {
	makeHeader := func(name string, size int64) []byte {
		return []byte(fmt.Sprintf("%-16s%-12d%-6d%-6d%-8s%-10d`\n", name, 0, 0, 0, "644", size))
	}

	t.Run("member size exceeds default ceiling without allocating", func(t *testing.T) {
		// Forged header claiming 9,999,999,999 bytes (~10 GB) in a 68-byte file.
		var b bytes.Buffer
		b.WriteString(archiveMagic)
		b.Write(makeHeader("huge.o/", 9999999999))
		path := filepath.Join(t.TempDir(), "forged.a")
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadArchive(path); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
			t.Fatalf("ReadArchive err = %v, want exceeds maximum", err)
		}
		if _, err := Scan(path); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
			t.Fatalf("Scan err = %v, want exceeds maximum", err)
		}
		if _, err := Strip(context.Background(), path, filepath.Join(t.TempDir(), "out.a")); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
			t.Fatalf("Strip err = %v, want exceeds maximum", err)
		}
	})

	t.Run("member count ceiling", func(t *testing.T) {
		var b bytes.Buffer
		b.WriteString(archiveMagic)
		for i := range 5 {
			b.Write(makeHeader(fmt.Sprintf("m%d.o/", i), 2))
			b.WriteString("ok")
		}
		limits := archiveLimits{maxArchiveBytes: 4096, maxMemberBytes: 1024, maxMembers: 3}
		err := walkArchiveReader("count.a", bytes.NewReader(b.Bytes()), limits, func(Member) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "maximum member count") {
			t.Fatalf("err = %v, want maximum member count error", err)
		}
	})

	t.Run("total archive size ceiling", func(t *testing.T) {
		var b bytes.Buffer
		b.WriteString(archiveMagic)
		b.Write(makeHeader("a.o/", 10))
		b.Write(bytes.Repeat([]byte{'x'}, 10))
		b.Write(makeHeader("b.o/", 10))
		b.Write(bytes.Repeat([]byte{'y'}, 10))
		// Exact size of 1 member is 8 + 60 + 10 = 78 bytes; 2 members is 148 bytes.
		limits := archiveLimits{maxArchiveBytes: 100, maxMemberBytes: 100, maxMembers: 10}
		err := walkArchiveReader("big.a", bytes.NewReader(b.Bytes()), limits, func(Member) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "archive exceeds maximum size") {
			t.Fatalf("err = %v, want archive exceeds maximum size", err)
		}
	})

	t.Run("single member size ceiling", func(t *testing.T) {
		var b bytes.Buffer
		b.WriteString(archiveMagic)
		b.Write(makeHeader("a.o/", 64))
		b.Write(bytes.Repeat([]byte{'x'}, 64))
		limits := archiveLimits{maxArchiveBytes: 1024, maxMemberBytes: 32, maxMembers: 10}
		err := walkArchiveReader("mem.a", bytes.NewReader(b.Bytes()), limits, func(Member) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
			t.Fatalf("err = %v, want member exceeds maximum", err)
		}
	})

	t.Run("streaming Scan multi-member archive", func(t *testing.T) {
		dir := t.TempDir()
		a := archive(t, dir, "multi.a",
			object(t, dir, "m1", "sym_1", true),
			object(t, dir, "m2", "sym_2", false),
			object(t, dir, "m3", "sym_3", true),
			object(t, dir, "m4", "sym_4", false),
		)
		found, err := Scan(a)
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if len(found) != 2 {
			t.Fatalf("Scan found %d findings (%v), want 2", len(found), found)
		}
	})
}
