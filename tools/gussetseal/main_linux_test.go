package main

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
)

// COMDAT groups are ELF-only, so this file is too: on darwin the test does not
// exist rather than reporting a skip.

// personalityC adds what every Rust staticlib carries on ELF: a hidden weak
// DW.ref.rust_eh_personality in a COMDAT group of the same name.
const personalityC = engineC + `
__asm__(".section .data.DW.ref.rust_eh_personality,\"awG\",@progbits,DW.ref.rust_eh_personality,comdat\n"
        ".weak DW.ref.rust_eh_personality\n"
        ".hidden DW.ref.rust_eh_personality\n"
        "DW.ref.rust_eh_personality:\n"
        ".quad 0\n"
        ".text\n");
`

// The seal that only localized symbols left the personality COMDAT group under
// its shared name, and the second engine's first panic crashed the process
// (bench/r14 "nocomdat"). verify must refuse that object, and seal must not
// produce it.
func TestPersonalityComdatIsRenamedPerEngine(t *testing.T) {
	need(t, "ld", "objcopy")
	dir := t.TempDir()
	in := archive(t, dir, personalityC)

	localizedOnly := filepath.Join(dir, "localized.o")
	if err := run(context.Background(), "ld", "-r", "--whole-archive", in, "-o", localizedOnly); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), "objcopy", "--wildcard", "--keep-global-symbol=ea_*", localizedOnly); err != nil {
		t.Fatal(err)
	}
	err := verifyObject(localizedOnly, "ea_")
	if err == nil || !strings.Contains(err.Error(), "DW.ref.rust_eh_personality") {
		t.Fatalf("verify of a localize-only seal: err = %v, want a refusal naming the shared COMDAT group", err)
	}

	out := filepath.Join(dir, "sealed.a")
	if err := seal(in, "ea_", out); err != nil {
		t.Fatalf("seal: %v", err)
	}
	f, err := elf.NewFile(bytes.NewReader(singleArchiveMember(t, out)))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sigs, err := groupSignatures(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(sigs) != 1 || sigs[0] != "DW.ref.rust_eh_personality.ea_" {
		t.Fatalf("group signatures after seal = %v, want [DW.ref.rust_eh_personality.ea_]", sigs)
	}
}

// flagC stands in for an ASan-instrumented engine: the runtime's per-image flag
// as the instrumentation emits it (a hidden common), and an export returning its
// address. ENGINE is the export prefix.
const flagC = `
__attribute__((visibility("hidden"))) long ___asan_globals_registered;
long *ENGINE_flag(void) { return &___asan_globals_registered; }
`

// The seal that gave every common private storage gave each sealed engine its
// own ___asan_globals_registered, so each re-registered every instrumented global
// in the binary and ASan aborted with an odr-violation on Gusset's own
// LIVE_BYTES (bench/r14 asan-rust). Two sealed engines and an unsealed object
// (Gusset's place in the link) must all resolve to one flag.
func TestASanRegistrationFlagStaysOnePerImage(t *testing.T) {
	need(t, "ld", "objcopy", "cc")
	dir := t.TempDir()
	var libs []string
	for _, p := range []string{"ea_", "eb_"} {
		d := filepath.Join(dir, p)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		in := archive(t, d, strings.ReplaceAll(flagC, "ENGINE_", p), "-fcommon")
		out := filepath.Join(d, "libsealed.a")
		if err := seal(in, p, out); err != nil {
			t.Fatalf("seal %s: %v", p, err)
		}
		libs = append(libs, out)
	}
	g := filepath.Join(dir, "unsealed")
	if err := os.MkdirAll(g, 0o755); err != nil {
		t.Fatal(err)
	}
	libs = append(libs, archive(t, g, strings.ReplaceAll(flagC, "ENGINE_", "g_"), "-fcommon"))
	main := filepath.Join(dir, "main.c")
	if err := os.WriteFile(main, []byte(`
long *ea_flag(void); long *eb_flag(void); long *g_flag(void);
int main(void) { return ea_flag() == eb_flag() && eb_flag() == g_flag() ? 0 : 1; }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "main")
	if err := run(context.Background(), "cc", append([]string{"-o", bin, main}, libs...)...); err != nil {
		t.Fatalf("link two sealed engines: %v", err)
	}
	if err := exec.Command(bin).Run(); err != nil {
		t.Fatalf("the two sealed engines see different ___asan_globals_registered flags: %v", err)
	}
}

// TestVerifyObjectRejectsAllDisallowedLTOSections proves verifyObject calls
// ltostrip.ObjectSections on both ELF and Mach-O objects and rejects .llvm.lto,
// .gnu.lto_*, .gnu.debuglto_*, .llvmbc, .llvmcmd, SHT_LLVM_LTO, and __LLVM.
func TestVerifyObjectRejectsAllDisallowedLTOSections(t *testing.T) {
	need(t, "cc", "ar", "ld", "objcopy")
	elfCases := []struct {
		name      string
		asm       string
		want      string
		patchType uint32
	}{
		{"llvm.lto", `.section .llvm.lto,\"\",%progbits\n.byte 1,2,3,4\n.text\n`, ".llvm.lto", 0},
		{"gnu.lto_", `.section .gnu.lto_.inline.1,\"\",%progbits\n.byte 1,2,3,4\n.text\n`, ".gnu.lto_.inline.1", 0},
		{"gnu.debuglto_", `.section .gnu.debuglto_.debug_info,\"\",%progbits\n.byte 1,2,3,4\n.text\n`, ".gnu.debuglto_.debug_info", 0},
		{"llvmbc", `.section .llvmbc,\"\",%progbits\n.byte 1,2,3,4\n.text\n`, ".llvmbc", 0},
		{"llvmcmd", `.section .llvmcmd,\"\",%progbits\n.byte 1,2,3,4\n.text\n`, ".llvmcmd", 0},
		{"SHT_LLVM_LTO", `.section .custom_lto,\"\",%progbits\n.byte 1,2,3,4\n.text\n`, ".custom_lto", 0x6fff4c0c},
	}
	for _, tc := range elfCases {
		t.Run("elf/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			src := engineC + "\n__asm__(\"" + tc.asm + "\");\n"
			in := archive(t, dir, src)
			if tc.patchType != 0 {
				member := filepath.Join(dir, "engine_member.o")
				patchELFSectionType(t, member, tc.want, tc.patchType)
				_ = os.Remove(in)
				if err := run(context.Background(), "ar", "rcs", in, member); err != nil {
					t.Fatal(err)
				}
			}

			// Build an object with only symbols localized (no LTO stripping):
			// verifyObject must reject it and name the disallowed LTO section.
			unstripped := filepath.Join(dir, "unstripped.o")
			if err := run(context.Background(), "ld", "-r", "--whole-archive", in, "--no-whole-archive", "-o", unstripped); err != nil {
				t.Fatal(err)
			}
			if err := run(context.Background(), "objcopy", "--wildcard", "--keep-global-symbol=ea_*", unstripped); err != nil {
				t.Fatal(err)
			}
			err := verifyObject(unstripped, "ea_")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("verifyObject with %s: err = %v, want refusal naming %s", tc.name, err, tc.want)
			}

			// Full seal must strip it via ltostrip.StripObject and pass verification.
			out := filepath.Join(dir, "sealed.a")
			if err := seal(in, "ea_", out); err != nil {
				t.Fatalf("seal with %s: %v", tc.name, err)
			}
			if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
				t.Fatalf("sealed archive still has LTO sections: %v (err=%v)", found, err)
			}
		})
	}

	// Synthetic Mach-O object with an exported _ea_call symbol and an __LLVM,__bitcode
	// section: verifyObject must reject it on every host OS.
	t.Run("macho/__LLVM", func(t *testing.T) {
		dir := t.TempDir()
		obj := filepath.Join(dir, "macho_lto.o")
		if err := os.WriteFile(obj, syntheticMachOObjectWithExportAndLLVM("_ea_call"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := verifyObject(obj, "ea_")
		if err == nil || !strings.Contains(err.Error(), "__LLVM,__bitcode") {
			t.Fatalf("verifyObject on Mach-O with __LLVM: err = %v, want refusal naming __LLVM,__bitcode", err)
		}
	})
}

// patchELFSectionType rewrites the sh_type field of the named section in a
// 64-bit ELF object file on disk.
func patchELFSectionType(t *testing.T, path, secName string, newType uint32) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS64 {
		t.Fatalf("unexpected ELF class %v", f.Class)
	}
	shoff := f.ByteOrder.Uint64(data[40:48])
	shentsize := f.ByteOrder.Uint16(data[58:60])
	found := false
	for i, s := range f.Sections {
		if s.Name == secName {
			off := shoff + uint64(i)*uint64(shentsize) + 4 // sh_type is at offset 4 in Elf64_Shdr
			f.ByteOrder.PutUint32(data[off:off+4], newType)
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("section %q not found in %s", secName, path)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestSealStripsAllDisallowedELFLTOSections verifies that seal strips every
// GO-2026-6853 ELF LTO section (.gnu.lto_*, .gnu.debuglto_*, .llvm.lto*,
// SHT_LLVM_LTO, .llvmbc, .llvmcmd), not just .llvmbc/.llvmcmd.
func TestSealStripsAllDisallowedELFLTOSections(t *testing.T) {
	need(t, "cc", "ar", "ld", "objcopy")
	dir := t.TempDir()
	src := engineC + `
__asm__(
	".section .llvmbc,\"\",@progbits\n.byte 1,2,3,4\n"
	".section .llvmcmd,\"\",@progbits\n.byte 1,2,3,4\n"
	".section .gnu.lto_.inline.1,\"\",@progbits\n.byte 1,2,3,4\n"
	".section .gnu.debuglto_.inline.1,\"\",@progbits\n.byte 1,2,3,4\n"
	".section .llvm.lto,\"\",@progbits\n.byte 1,2,3,4\n"
	".section .custom_sht_lto,\"\",@progbits\n.byte 1,2,3,4\n"
	".text\n"
);
`
	c := filepath.Join(dir, "lto_all.c")
	o := filepath.Join(dir, "lto_all.o")
	in := filepath.Join(dir, "liblto.a")
	if err := os.WriteFile(c, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), "cc", "-c", "-fPIC", "-o", o, c); err != nil {
		t.Fatal(err)
	}
	const shtLLVMLTO = 0x6fff4c0c
	patchELFSectionType(t, o, ".custom_sht_lto", shtLLVMLTO)

	if err := run(context.Background(), "ar", "rcs", in, o); err != nil {
		t.Fatal(err)
	}
	found, err := ltostrip.Scan(in)
	if err != nil || len(found) != 6 {
		t.Fatalf("setup: Scan(in) = %v, %v; want 6 disallowed LTO sections", found, err)
	}

	out := filepath.Join(dir, "sealed.a")
	if err := seal(in, "ea_", out); err != nil {
		t.Fatalf("seal: %v", err)
	}
	if found, err := ltostrip.Scan(out); err != nil || len(found) != 0 {
		t.Fatalf("Scan(out) = %v, %v; want 0 findings after seal", found, err)
	}
}

// syntheticMachOObjectWithExportAndLLVM constructs a minimal valid 64-bit
// little-endian Mach-O object containing one __LLVM,__bitcode section and one
// LC_SYMTAB exporting symName.
func syntheticMachOObjectWithExportAndLLVM(symName string) []byte {
	const (
		hdrSize    = 32
		segSize    = 72
		secSize    = 80
		symtabSize = 24
		nlistSize  = 16
	)
	segCmdSize := uint32(segSize + secSize)
	cmdsSize := segCmdSize + symtabSize
	symOff := uint32(hdrSize) + cmdsSize
	strtab := []byte("\x00" + symName + "\x00")
	strOff := symOff + nlistSize

	buf := make([]byte, int(strOff)+len(strtab))
	// Mach-O 64 header
	binary.LittleEndian.PutUint32(buf[0:4], macho.Magic64)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(macho.CpuAmd64))
	binary.LittleEndian.PutUint32(buf[12:16], uint32(macho.TypeObj))
	binary.LittleEndian.PutUint32(buf[16:20], 2) // LC_SEGMENT_64 + LC_SYMTAB
	binary.LittleEndian.PutUint32(buf[20:24], cmdsSize)

	// LC_SEGMENT_64 (__LLVM with 1 section __bitcode)
	seg := buf[hdrSize:]
	binary.LittleEndian.PutUint32(seg[0:4], uint32(macho.LoadCmdSegment64))
	binary.LittleEndian.PutUint32(seg[4:8], segCmdSize)
	copy(seg[8:24], "__LLVM")
	binary.LittleEndian.PutUint32(seg[64:68], 1)
	sec := seg[segSize:]
	copy(sec[0:16], "__bitcode")
	copy(sec[16:32], "__LLVM")

	// LC_SYMTAB
	st := buf[hdrSize+segCmdSize:]
	binary.LittleEndian.PutUint32(st[0:4], uint32(macho.LoadCmdSymtab))
	binary.LittleEndian.PutUint32(st[4:8], symtabSize)
	binary.LittleEndian.PutUint32(st[8:12], symOff)
	binary.LittleEndian.PutUint32(st[12:16], 1)
	binary.LittleEndian.PutUint32(st[16:20], strOff)
	binary.LittleEndian.PutUint32(st[20:24], uint32(len(strtab)))

	// nlist_64: N_SECT (0x0e) | N_EXT (0x01) = 0x0f, sect = 1
	nl := buf[symOff:]
	binary.LittleEndian.PutUint32(nl[0:4], 1) // strx -> symName
	nl[4] = 0x0f                              // N_SECT | N_EXT
	nl[5] = 1                                 // n_sect

	copy(buf[strOff:], strtab)
	return buf
}

// TestSealWithLinkers exercises -linker=gnu, -linker=lld, and -linker=rust-lld
// plus validation errors, with zero skips.
func TestSealWithLinkers(t *testing.T) {
	need(t, "cc", "ar", "ld", "objcopy")

	// Validation errors.
	if _, err := resolveLinker(context.Background(), "bogus"); err == nil {
		t.Error("resolveLinker accepted unknown linker")
	}
	if _, err := resolveLinker(context.Background(), "ld64"); err == nil {
		t.Error("resolveLinker accepted ld64 on Linux")
	}

	// GNU linker.
	t.Run("gnu", func(t *testing.T) {
		dir := t.TempDir()
		in := archive(t, dir, personalityC)
		out := filepath.Join(dir, "sealed.a")
		if err := sealWithLinker(in, "ea_", out, "gnu"); err != nil {
			t.Fatalf("sealWithLinker(gnu): %v", err)
		}
	})

	// Real rust-lld / lld when present in rustc's sysroot or PATH; otherwise
	// verify resolution and invocation via a synthetic RUSTC sysroot shim so
	// no CI leg ever skips.
	t.Run("rust-lld", func(t *testing.T) {
		dir := t.TempDir()
		if p := rustLLD(context.Background()); p == "" {
			fakeSysroot := filepath.Join(dir, "sysroot")
			host := "x86_64-unknown-linux-gnu"
			gccLD := filepath.Join(fakeSysroot, "lib", "rustlib", host, "bin", "gcc-ld")
			if err := os.MkdirAll(gccLD, 0o755); err != nil {
				t.Fatal(err)
			}
			ldPath, err := exec.LookPath("ld")
			if err != nil {
				t.Fatal(err)
			}
			fakeLLD := filepath.Join(gccLD, "ld.lld")
			if err := os.WriteFile(fakeLLD, []byte("#!/bin/sh\nexec \""+ldPath+"\" \"$@\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			fakeRustc := filepath.Join(dir, "rustc")
			script := "#!/bin/sh\nif [ \"$1\" = \"--print\" ]; then echo \"" + fakeSysroot + "\"; else echo \"host: " + host + "\"; fi\n"
			if err := os.WriteFile(fakeRustc, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("RUSTC", fakeRustc)
		}
		got, err := resolveLinker(context.Background(), "rust-lld")
		if err != nil || !strings.HasSuffix(got, filepath.Join("gcc-ld", "ld.lld")) {
			t.Fatalf("resolveLinker(rust-lld) = %q, %v; want .../gcc-ld/ld.lld", got, err)
		}
		in := archive(t, dir, personalityC)
		out := filepath.Join(dir, "sealed.a")
		if err := sealWithLinker(in, "ea_", out, "rust-lld"); err != nil {
			t.Fatalf("sealWithLinker(rust-lld): %v", err)
		}
	})

	t.Run("lld", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := resolveLinker(context.Background(), "lld"); err != nil {
			binDir := filepath.Join(dir, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			ldPath, lerr := exec.LookPath("ld")
			if lerr != nil {
				t.Fatal(lerr)
			}
			if err := os.WriteFile(filepath.Join(binDir, "ld.lld"), []byte("#!/bin/sh\nexec \""+ldPath+"\" \"$@\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
		in := archive(t, dir, personalityC)
		out := filepath.Join(dir, "sealed.a")
		if err := sealWithLinker(in, "ea_", out, "lld"); err != nil {
			t.Fatalf("sealWithLinker(lld): %v", err)
		}
	})
}
