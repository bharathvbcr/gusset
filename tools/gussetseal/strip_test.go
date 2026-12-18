package main

import (
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
)

// ltoSource is C that defines sym and carries the LTO section a Rust staticlib's
// std members carry, as this host's objcopy names it.
func ltoSource(sym string) string {
	asm := `.section .llvmbc,\"\",%progbits\n.byte 1,2,3,4\n.text\n`
	if runtime.GOOS == "darwin" {
		asm = `.section __LLVM,__bitcode\n.byte 1,2,3,4\n.text\n`
	}
	return "int " + sym + " = 1;\n__asm__(\"" + asm + "\");\n"
}

func TestStripLTOMain_FileMode(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("sym_a"))
	if found, err := ltostrip.Scan(in); err != nil || len(found) == 0 {
		t.Fatalf("setup: the input should carry an LTO section: %v, %v", found, err)
	}
	out := filepath.Join(dir, "out.a")
	if code := stripLTOMain(out, "", "", "", []string{in}); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Errorf("the output still carries LTO sections: %v, %v", found, err)
	}
	if found, _ := ltostrip.Scan(in); len(found) == 0 {
		t.Error("the input was modified; -o must leave it alone")
	}
}

func TestStripLTOMain_EmitHashGoAndIdempotentRewrite(t *testing.T) {
	need(t, "cc", "ar")
	dir := t.TempDir()
	in := archive(t, dir, ltoSource("sym_a"))
	out := filepath.Join(dir, "out.a")
	hashGo := filepath.Join(dir, "generated", "zz_archive_hash.go")

	if code := stripLTOMain(out, "", hashGo, "native", []string{in}); code != 0 {
		t.Fatalf("first run: exit %d, want 0", code)
	}

	outBytes, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read out.a: %v", err)
	}
	wantSum := sha256.Sum256(outBytes)
	wantHex := hex.EncodeToString(wantSum[:])

	gotPkg, gotHash := parseArchiveHashGo(t, hashGo)
	if gotPkg != "native" {
		t.Errorf("package = %q, want %q", gotPkg, "native")
	}
	if gotHash != wantHex {
		t.Errorf("ArchiveHash = %q, want %q", gotHash, wantHex)
	}

	// Set an older mtime so an unnecessary rewrite would noticeably advance it.
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(hashGo, past, past); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	// Identical rebuild must skip rewriting so mtime stays untouched.
	if code := stripLTOMain(out, "", hashGo, "native", []string{in}); code != 0 {
		t.Fatalf("second run: exit %d, want 0", code)
	}
	info, err := os.Stat(hashGo)
	if err != nil {
		t.Fatalf("stat hashGo: %v", err)
	}
	if !info.ModTime().Equal(past) {
		t.Errorf("identical rebuild rewrote %s: mtime %v, want %v", hashGo, info.ModTime(), past)
	}

	// Rebuilding with a different archive must update ArchiveHash.
	dir2 := t.TempDir()
	in2 := archive(t, dir2, ltoSource("sym_different_symbol"))
	if code := stripLTOMain(out, "", hashGo, "native", []string{in2}); code != 0 {
		t.Fatalf("changed rebuild: exit %d, want 0", code)
	}
	outBytes2, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read updated out.a: %v", err)
	}
	wantSum2 := sha256.Sum256(outBytes2)
	wantHex2 := hex.EncodeToString(wantSum2[:])
	if wantHex2 == wantHex {
		t.Fatalf("setup: updated archive produced identical sha256 %s", wantHex2)
	}
	_, gotHash2 := parseArchiveHashGo(t, hashGo)
	if gotHash2 != wantHex2 {
		t.Errorf("updated ArchiveHash = %q, want %q", gotHash2, wantHex2)
	}
}

func parseArchiveHashGo(t *testing.T, path string) (pkg, hash string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name == "ArchiveHash" && i < len(vs.Values) {
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Fatalf("ArchiveHash is not a string literal")
					}
					v, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("unquote ArchiveHash: %v", err)
					}
					return file.Name.Name, v
				}
			}
		}
	}
	t.Fatalf("%s does not declare const ArchiveHash", path)
	return "", ""
}

func TestStripLTOMain_TreeModeRewritesInPlace(t *testing.T) {
	need(t, "cc", "ar")
	root := t.TempDir()
	nested := filepath.Join(root, "build", "pkg", "out")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	a := archive(t, nested, ltoSource("sym_a"))
	if code := stripLTOMain("", root, "", "", nil); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if found, err := ltostrip.Scan(a); err != nil || len(found) != 0 {
		t.Errorf("the archive under the tree still carries LTO sections: %v, %v", found, err)
	}
}

// Anything that is not exactly one of the two modes is a usage error, never a
// silent no-op.
func TestStripLTOMain_UsageErrors(t *testing.T) {
	dir := t.TempDir()
	hashGo := filepath.Join(dir, "zz_archive_hash.go")
	for name, c := range map[string]struct {
		out, tree, emitHashGo, pkg string
		args                       []string
	}{
		"nothing":                   {},
		"output but no input":       {out: filepath.Join(dir, "o.a")},
		"tree and output":           {out: filepath.Join(dir, "o.a"), tree: dir},
		"tree and an input":         {tree: dir, args: []string{"in.a"}},
		"two inputs":                {out: filepath.Join(dir, "o.a"), args: []string{"a.a", "b.a"}},
		"tree with emit-hash-go":    {tree: dir, emitHashGo: hashGo, pkg: "native"},
		"tree with pkg":             {tree: dir, pkg: "native"},
		"pkg without emit-hash-go":  {out: filepath.Join(dir, "o.a"), pkg: "native", args: []string{"in.a"}},
		"emit-hash-go without pkg":  {out: filepath.Join(dir, "o.a"), emitHashGo: hashGo, args: []string{"in.a"}},
		"invalid pkg keyword":       {out: filepath.Join(dir, "o.a"), emitHashGo: hashGo, pkg: "func", args: []string{"in.a"}},
		"invalid pkg blank":         {out: filepath.Join(dir, "o.a"), emitHashGo: hashGo, pkg: "_", args: []string{"in.a"}},
		"invalid pkg leading digit": {out: filepath.Join(dir, "o.a"), emitHashGo: hashGo, pkg: "1pkg", args: []string{"in.a"}},
		"invalid pkg hyphen":        {out: filepath.Join(dir, "o.a"), emitHashGo: hashGo, pkg: "my-pkg", args: []string{"in.a"}},
	} {
		if code := stripLTOMain(c.out, c.tree, c.emitHashGo, c.pkg, c.args); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
}
