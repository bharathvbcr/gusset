// Command gussetseal seals a Rust staticlib so it can share a Go binary with
// libgusset.a and with other sealed engines (R14, docs/rfc-r14.md).
//
//	gussetseal -prefix PREFIX [-linker MODE] -o OUT.a IN.a   seal IN.a into OUT.a
//	gussetseal -prefix PREFIX -verify OBJ.o                  check an already-sealed object
//	gussetseal -strip-lto -o OUT.a IN.a                      copy IN.a without its LTO IR sections
//	gussetseal -strip-lto -tree DIR                          the same, in place, for every .a under DIR
//	gussetseal -check-lto IN.a                               verify IN.a carries zero disallowed LTO IR sections
//	gussetseal -stage -o DIR/libgusset.a IN.a                stage IN.a into a clean DIR without LTO IR, verify DIR, and print sha256
//
// -strip-lto is unrelated to sealing. Go 1.26.11 and 1.27.4 refuse a library
// with LLVM bitcode sections in a local -L directory (GO-2026-6853), and a
// Rust staticlib always carries them, from the prebuilt std rlibs; see
// internal/ltostrip. The archive keeps every member and every global symbol,
// and is written only after it re-reads clean. It needs an objcopy that
// accepts --remove-section on this host's objects: $OBJCOPY, llvm-objcopy, the
// llvm-tools component's rust-objcopy, or (off darwin) the system objcopy.
//
// Sealing partially links every member of the archive into one relocatable
// object and makes every symbol local except the engine's own C ABI, the names
// starting with PREFIX. The engine keeps a private copy of std, its allocator
// and its panic runtime. On ELF, every COMDAT group is renamed to one only this
// engine has, because the final link keeps only the first group of each name:
// left alone, DW.ref.rust_eh_personality sends the second engine's first panic
// to a garbage address.
//
// The result is then re-read with debug/elf or debug/macho, never trusted from
// the tools' exit codes. The archive is written only when that check passes.
//
// The external tools are the host's own: CC and LIPO (defaults cc, lipo) on
// darwin, LD and OBJCOPY (defaults ld, objcopy) on Linux, and AR (default ar)
// for the output archive. On Linux, a cross target's binutils go in LD, OBJCOPY
// and AR (x86_64-linux-gnu-ld, …); on darwin the architecture comes from the
// archive.
package main

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bharathvbcr/gusset/internal/ltostrip"
	"github.com/bharathvbcr/gusset/tools/internal/cliexit"
)

// toolTimeout bounds each external tool. A fat-LTO archive partially links in a
// few seconds; ten minutes is a hung tool, not a slow one.
const toolTimeout = 10 * time.Minute

// maxReported caps how many offending names one error lists; the count is
// always reported in full.
const maxReported = 20

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func writeUsage(fs *flag.FlagSet, w io.Writer) {
	fs.SetOutput(w)
	fmt.Fprintln(w, "usage: gussetseal -prefix PREFIX [-linker MODE] -o OUT.a IN.a")
	fmt.Fprintln(w, "       gussetseal -prefix PREFIX -verify OBJ.o")
	fmt.Fprintln(w, "       gussetseal -strip-lto -o OUT.a IN.a")
	fmt.Fprintln(w, "       gussetseal -strip-lto -tree DIR")
	fmt.Fprintln(w, "       gussetseal -check-lto IN.a")
	fmt.Fprintln(w, "       gussetseal -stage -o DIR/libgusset.a IN.a")
	fs.PrintDefaults()
}

func realMain(args []string, stdout, stderr io.Writer) int {
	fs := cliexit.NewFlagSet("gussetseal")
	prefix := fs.String("prefix", "", "the engine's C ABI prefix; the only names left global (required)")
	out := fs.String("o", "", "output archive (seal, -strip-lto, or -stage mode)")
	verify := fs.Bool("verify", false, "verify an already-sealed object instead of sealing an archive")
	stripLTO := fs.Bool("strip-lto", false, "remove LTO IR sections (LLVM bitcode) from an archive instead of sealing it")
	checkLTO := fs.Bool("check-lto", false, "verify an archive carries zero disallowed LTO IR sections")
	tree := fs.String("tree", "", "with -strip-lto: strip, in place, every .a under this directory")
	stage := fs.Bool("stage", false, "stage an archive into a clean directory without LTO IR, verify it, and print its sha256")
	linker := fs.String("linker", "auto", "linker driver for sealing: auto, gnu, lld, rust-lld, ld64")
	usage := func(w io.Writer) { writeUsage(fs, w) }

	help, err := cliexit.ParseFlags(fs, args, stdout, usage)
	if help {
		return cliexit.Clean
	}
	if err != nil {
		fmt.Fprintf(stderr, "gussetseal: %v\n", err)
		usage(stderr)
		return cliexit.Code(err)
	}

	prefixSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "prefix" {
			prefixSet = true
		}
	})

	if *checkLTO {
		if *stage || *stripLTO || *verify || *tree != "" || *out != "" || prefixSet {
			fmt.Fprintln(stderr, "gussetseal: -check-lto cannot be combined with -stage, -strip-lto, -verify, -tree, -o or -prefix")
			usage(stderr)
			return cliexit.Usage
		}
		return checkLTOMainIO(fs.Args(), stdout, stderr, usage)
	}
	if *stage {
		if *stripLTO || *verify || *tree != "" || prefixSet {
			fmt.Fprintln(stderr, "gussetseal: -stage cannot be combined with -strip-lto, -verify, -tree or -prefix")
			usage(stderr)
			return cliexit.Usage
		}
		return stageMain(*out, fs.Args(), stdout, stderr, usage)
	}
	if *stripLTO {
		if *verify || prefixSet || *prefix != "" {
			fmt.Fprintln(stderr, "gussetseal: -strip-lto cannot be combined with -verify or -prefix")
			usage(stderr)
			return cliexit.Usage
		}
		return stripLTOMainIO(*out, *tree, fs.Args(), stdout, stderr, usage)
	}
	if *tree != "" {
		fmt.Fprintln(stderr, "gussetseal: -tree requires -strip-lto")
		usage(stderr)
		return cliexit.Usage
	}
	if fs.NArg() != 1 || (*verify == (*out != "")) {
		usage(stderr)
		return cliexit.Usage
	}
	if err := checkPrefix(*prefix); err != nil {
		fmt.Fprintf(stderr, "gussetseal: %v\n", err)
		usage(stderr)
		return cliexit.Usage
	}

	if *verify {
		err = verifyObject(fs.Arg(0), *prefix)
	} else {
		err = sealWithLinker(fs.Arg(0), *prefix, *out, *linker)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gussetseal: %v\n", err)
		return cliexit.Code(err)
	}
	if *verify {
		fmt.Fprintf(stdout, "gussetseal: %s is sealed: only %s* is global\n", fs.Arg(0), *prefix)
	} else {
		fmt.Fprintf(stdout, "gussetseal: sealed %s into %s: only %s* is global\n", fs.Arg(0), *out, *prefix)
	}
	return cliexit.Clean
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedPrefixes are names a sealed engine may not export. gusset_ is the one
// Gusset runtime's (R14: one runtime per process), and the rest belong to Rust's
// runtime, which a seal exists to keep private.
var reservedPrefixes = []string{"gusset", "rust_", "__rust", "_R", "_ZN"}

// imageShared are runtime-protocol commons that must stay one per linked image,
// not one per engine. Every ASan-instrumented module's constructor calls
// __asan_register_elf_globals(&___asan_globals_registered, __start_asan_globals,
// __stop_asan_globals); the start/stop range is the linker's and spans every
// instrumented global in the binary, and the flag is what makes that range
// register once. Given storage per engine, each sealed engine registers the
// whole range again, Gusset's own globals included, and ASan aborts with an
// odr-violation (bench/r14 asan-rust). The seal leaves these exactly as the
// instrumentation emits them, hidden commons, which merge into one at the
// final link the way they already do across an unsealed archive's crates.
var imageShared = []string{"___asan_globals_registered"}

func isImageShared(name string) bool {
	return slices.Contains(imageShared, name)
}

func checkPrefix(prefix string) error {
	if !identifier.MatchString(prefix) {
		return fmt.Errorf("prefix %q is not a C identifier prefix", prefix)
	}
	for _, r := range reservedPrefixes {
		if strings.HasPrefix(prefix, r) || strings.HasPrefix(r, prefix) {
			return fmt.Errorf("prefix %q overlaps the reserved %q: a sealed engine may not export Gusset's or Rust's own names", prefix, r)
		}
	}
	return nil
}

// validateELFSymbol rejects ELF COMDAT group signatures and common symbol names
// that could inject options, response files, or malformed --redefine-sym pairs
// into objcopy.
func validateELFSymbol(name string) error {
	if name == "" {
		return errors.New("empty ELF symbol name")
	}
	if strings.HasPrefix(name, "@") || strings.HasPrefix(name, "-") {
		return fmt.Errorf("ELF symbol name %q starts with an unsafe character", name)
	}
	for _, r := range name {
		if r == '\x00' || r == '=' || unicode.IsSpace(r) {
			return fmt.Errorf("ELF symbol name %q contains disallowed character %q", name, r)
		}
	}
	return nil
}

// darwinLinkArgs builds the compiler driver arguments for partially linking an
// archive on darwin. It uses -Xlinker pairs instead of -Wl,... so commas in
// archive or export-list paths are never split into extra linker flags.
func darwinLinkArgs(arch, obj, archive, list string) ([]string, error) {
	if arch == "" || strings.HasPrefix(arch, "-") || strings.HasPrefix(arch, "@") {
		return nil, fmt.Errorf("invalid darwin architecture %q", arch)
	}
	for _, r := range arch {
		if r == '\x00' || unicode.IsSpace(r) {
			return nil, fmt.Errorf("invalid darwin architecture %q", arch)
		}
	}
	absObj, err := ltostrip.ToolPath(obj)
	if err != nil {
		return nil, err
	}
	absArchive, err := ltostrip.ToolPath(archive)
	if err != nil {
		return nil, err
	}
	absList, err := ltostrip.ToolPath(list)
	if err != nil {
		return nil, err
	}
	return []string{
		"-arch", arch, "-r", "-nostdlib", "-o", absObj,
		"-Xlinker", "-force_load", "-Xlinker", absArchive,
		"-Xlinker", "-exported_symbols_list", "-Xlinker", absList,
	}, nil
}

// linuxObjcopyArgs builds the objcopy arguments for localizing symbols and
// renaming COMDAT groups and common symbols on Linux.
func linuxObjcopyArgs(prefix string, groups, commons []string, obj string) ([]string, error) {
	absObj, err := ltostrip.ToolPath(obj)
	if err != nil {
		return nil, err
	}
	args := []string{
		"--wildcard",
		"--keep-global-symbol=" + prefix + "*",
	}
	for _, g := range groups {
		if err := validateELFSymbol(g); err != nil {
			return nil, fmt.Errorf("invalid COMDAT group signature: %w", err)
		}
		if !engineOwned(g, prefix) {
			args = append(args, "--redefine-sym="+g+"="+g+"."+prefix)
		}
	}
	// A common has no section, so objcopy cannot localize it, and the final
	// link merges same-named commons across engines. Each one is renamed to
	// a name only this engine has, and kept global so it still has storage;
	// the image-wide protocol commons are left to merge on purpose.
	for _, c := range commons {
		if err := validateELFSymbol(c); err != nil {
			return nil, fmt.Errorf("invalid common symbol name: %w", err)
		}
		switch {
		case isImageShared(c):
			args = append(args, "--keep-global-symbol="+c)
		case !engineOwned(c, prefix):
			args = append(args, "--redefine-sym="+c+"="+c+"."+prefix, "--keep-global-symbol="+c+"."+prefix)
		}
	}
	args = append(args, "--", absObj)
	return args, nil
}

func seal(archive, prefix, out string) error {
	return sealWithLinker(archive, prefix, out, "auto")
}

func sealWithLinker(archive, prefix, out, linker string) (retErr error) {
	if err := checkPrefix(prefix); err != nil {
		return err
	}
	if !strings.HasSuffix(out, ".a") {
		return fmt.Errorf("output %q must end in .a", out)
	}
	inInfo, err := os.Stat(archive)
	if err != nil {
		return err
	}
	outInfo, err := os.Stat(out)
	switch {
	case err == nil:
		if !os.SameFile(inInfo, outInfo) {
			// A failed seal must leave nothing to link, not a previous build's
			// archive.
			if err := os.Remove(out); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("cannot remove existing %s: %w", out, err)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	tmpDir, err := os.MkdirTemp(filepath.Dir(out), ".gussetseal-*")
	if err != nil {
		return fmt.Errorf("cannot create staging directory next to %s: %w", out, err)
	}
	defer func() {
		if err := os.RemoveAll(tmpDir); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("cleanup %s: %w", tmpDir, err))
		}
	}()

	// Every path below reaches a tool: absolute, so none is read as an option or
	// a response file.
	if archive, err = ltostrip.ToolPath(archive); err != nil {
		return err
	}
	if tmpDir, err = ltostrip.ToolPath(tmpDir); err != nil {
		return err
	}
	base := strings.TrimSuffix(filepath.Base(out), ".a")
	obj := filepath.Join(tmpDir, base+".o")
	tmpOut := filepath.Join(tmpDir, filepath.Base(out))

	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()

	tool, err := resolveLinker(ctx, linker)
	if err != nil {
		return err
	}

	switch runtime.GOOS {
	case "darwin":
		list := filepath.Join(tmpDir, base+".exports")
		if err := os.WriteFile(list, []byte("_"+prefix+"*\n"), 0o644); err != nil {
			return err
		}
		arch, err := archiveArch(ctx, archive)
		if err != nil {
			return err
		}
		// The compiler driver rather than bare ld, so ld64 gets -platform_version,
		// and -arch from the archive itself: left to default, the driver assumes
		// the host's, and an x86_64 archive sealed on arm64 comes out empty.
		args, err := darwinLinkArgs(arch, obj, archive, list)
		if err != nil {
			return err
		}
		if err := run(ctx, tool, args...); err != nil {
			return err
		}
	case "linux":
		if err := run(ctx, tool, "-r", "--whole-archive", archive, "--no-whole-archive", "-o", obj); err != nil {
			return err
		}
		groups, commons, err := elfSharedNames(obj)
		if err != nil {
			return err
		}
		args, err := linuxObjcopyArgs(prefix, groups, commons, obj)
		if err != nil {
			return err
		}
		if err := run(ctx, env("OBJCOPY", "objcopy"), args...); err != nil {
			return err
		}
	default:
		return fmt.Errorf("no sealing recipe for %s; R14 allows only the single unsealed archive there", runtime.GOOS)
	}

	// Strip every disallowed LTO IR section through internal/ltostrip on both
	// ELF and Mach-O so sealing and staging enforce identical rules.
	if _, err := ltostrip.StripObject(ctx, obj, obj); err != nil {
		return fmt.Errorf("stripping LTO sections from %s: %w", obj, err)
	}

	if err := verifyObject(obj, prefix); err != nil {
		return fmt.Errorf("sealed object failed verification, %s not written: %w", out, err)
	}
	if err := run(ctx, env("AR", "ar"), "rcs", tmpOut, obj); err != nil {
		return err
	}
	// Verify what ships, not only what was verified: the archive must hold
	// exactly the object that passed, byte for byte, plus only the padding
	// Apple's ar writes.
	if err := archiveHoldsExactly(tmpOut, obj); err != nil {
		return fmt.Errorf("staged archive does not hold the verified object, %s not written: %w", out, err)
	}
	if err := os.Chmod(tmpOut, 0o644); err != nil {
		return fmt.Errorf("cannot chmod %s: %w", tmpOut, err)
	}
	if err := os.Rename(tmpOut, out); err != nil {
		return fmt.Errorf("cannot replace %s: %w", out, err)
	}
	return nil
}

// resolveLinker maps -linker (auto, gnu, lld, rust-lld, ld64) to the host
// linker or compiler driver binary for partial linking.
func resolveLinker(ctx context.Context, mode string) (string, error) {
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "gnu", "lld", "rust-lld", "ld64":
	default:
		return "", fmt.Errorf("unknown -linker %q; want auto, gnu, lld, rust-lld, or ld64", mode)
	}

	switch runtime.GOOS {
	case "darwin":
		switch mode {
		case "auto", "ld64":
			return env("CC", "cc"), nil
		default:
			return "", fmt.Errorf("linker %q is not supported on darwin (use auto or ld64)", mode)
		}
	case "linux":
		switch mode {
		case "auto":
			return env("LD", "ld"), nil
		case "gnu":
			if p, err := exec.LookPath("ld.bfd"); err == nil {
				return p, nil
			}
			return exec.LookPath("ld")
		case "lld":
			if p, err := exec.LookPath("ld.lld"); err == nil {
				return p, nil
			}
			if p := rustLLD(ctx); p != "" {
				return p, nil
			}
			return "", errors.New("linker \"lld\" requested, but neither ld.lld on PATH nor <sysroot>/lib/rustlib/<host>/bin/gcc-ld/ld.lld was found")
		case "rust-lld":
			if p := rustLLD(ctx); p != "" {
				return p, nil
			}
			return "", errors.New("linker \"rust-lld\" requested, but <sysroot>/lib/rustlib/<host>/bin/gcc-ld/ld.lld was not found")
		case "ld64":
			return "", errors.New("linker \"ld64\" is only supported on darwin")
		}
	default:
		return "", fmt.Errorf("no sealing recipe for %s; R14 allows only the single unsealed archive there", runtime.GOOS)
	}
	return "", fmt.Errorf("unsupported -linker %q on %s", mode, runtime.GOOS)
}

// rustLLD returns <sysroot>/lib/rustlib/<host>/bin/gcc-ld/ld.lld, or "" when
// rustc cannot say or the binary is absent.
func rustLLD(ctx context.Context) string {
	rustc := env("RUSTC", "rustc")
	sysroot, err := exec.CommandContext(ctx, rustc, "--print", "sysroot").Output()
	if err != nil {
		return ""
	}
	verbose, err := exec.CommandContext(ctx, rustc, "-vV").Output()
	if err != nil {
		return ""
	}
	var host string
	for _, line := range strings.Split(string(verbose), "\n") {
		if h, ok := strings.CutPrefix(line, "host: "); ok {
			host = strings.TrimSpace(h)
		}
	}
	if host == "" {
		return ""
	}
	p := filepath.Join(strings.TrimSpace(string(sysroot)), "lib", "rustlib", host, "bin", "gcc-ld", "ld.lld")
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// archiveHoldsExactly fails unless archive's only member, symbol tables aside,
// has the same bytes as obj. It reads both the GNU/SysV format (ar on Linux)
// and the BSD one with #1/len names (ar on darwin). Apple's ar pads a BSD
// member with '\n' to a multiple of 8 inside its declared size, so there obj
// may be followed by exactly that padding and nothing else.
func archiveHoldsExactly(archive, obj string) error {
	want, err := os.ReadFile(obj)
	if err != nil {
		return err
	}
	members, err := archiveMembers(archive)
	if err != nil {
		return err
	}
	if len(members) != 1 {
		return fmt.Errorf("%d members, want 1", len(members))
	}
	m := members[0]
	padded := m.bsd && len(m.data) == roundup8(len(want)) && bytes.Equal(m.data[:len(want)], want) &&
		len(bytes.Trim(m.data[len(want):], "\n")) == 0
	if !bytes.Equal(m.data, want) && !padded {
		return fmt.Errorf("its member (%d bytes) differs from %s (%d bytes)", len(m.data), obj, len(want))
	}
	return nil
}

func roundup8(n int) int { return (n + 7) &^ 7 }

// arMember is one member's data; bsd is set when its name was a #1/len one.
type arMember struct {
	data []byte
	bsd  bool
}

// archiveMembers returns the contents of every member that is not a symbol
// table or the GNU long-name table. internal/ltostrip owns the ar parser.
func archiveMembers(archive string) ([]arMember, error) {
	members, err := ltostrip.ReadArchive(archive)
	if err != nil {
		return nil, err
	}
	out := make([]arMember, len(members))
	for i, m := range members {
		out[i] = arMember{m.Data, m.BSD}
	}
	return out, nil
}

// archiveArch returns the one architecture a Mach-O archive holds. A universal
// archive is refused: each slice needs its own seal (lipo -thin, seal, lipo
// -create), and sealing only the host's slice would silently drop the rest.
func archiveArch(ctx context.Context, archive string) (string, error) {
	cmd := exec.CommandContext(ctx, env("LIPO", "lipo"), "-archs", archive)
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("lipo -archs %s: %w", archive, err)
	}
	archs := strings.Fields(string(output))
	if len(archs) != 1 {
		return "", fmt.Errorf("%s holds %d architectures %v; seal each slice separately (lipo -thin) and recombine with lipo -create", archive, len(archs), archs)
	}
	return archs[0], nil
}

// engineOwned reports whether a COMDAT signature is already unique to this
// engine: one of its exports, or a name this tool renamed for it.
func engineOwned(sig, prefix string) bool {
	return strings.HasPrefix(sig, prefix) || strings.HasSuffix(sig, "."+prefix)
}

// verifyObject fails unless obj exports at least one PREFIX* name and nothing
// else, carries no disallowed LTO sections, and (ELF) every COMDAT group it
// carries is named for this engine alone.
func verifyObject(obj, prefix string) error {
	if err := checkPrefix(prefix); err != nil {
		return err
	}
	data, err := os.ReadFile(obj)
	if err != nil {
		return err
	}
	var exported, leaked, shared, lto []string
	var ltoErr error
	if f, err := elf.NewFile(bytes.NewReader(data)); err == nil {
		defer f.Close()
		syms, err := f.Symbols()
		if err != nil {
			return fmt.Errorf("%s: reading symbols: %w", obj, err)
		}
		// STB_GNU_UNIQUE is 10; debug/elf has no name for it.
		const stbGNUUnique = elf.SymBind(10)
		for _, s := range syms {
			b := elf.ST_BIND(s.Info)
			if s.Section == elf.SHN_UNDEF || (b != elf.STB_GLOBAL && b != elf.STB_WEAK && b != stbGNUUnique) {
				continue
			}
			switch {
			case strings.HasPrefix(s.Name, prefix):
				exported = append(exported, s.Name)
			case s.Section == elf.SHN_COMMON && (isImageShared(s.Name) || engineOwned(s.Name, prefix)):
				// A protocol common meant to merge image-wide, or a common renamed
				// for this engine alone.
			default:
				leaked = append(leaked, s.Name)
			}
		}
		groups, err := groupSignatures(f)
		if err != nil {
			return fmt.Errorf("%s: %w", obj, err)
		}
		for _, g := range groups {
			if !engineOwned(g, prefix) {
				shared = append(shared, g)
			}
		}
		lto, ltoErr = ltostrip.ObjectSections(data)
	} else if f, merr := macho.NewFile(bytes.NewReader(data)); merr == nil {
		defer f.Close()
		if f.Symtab == nil {
			return fmt.Errorf("%s: no symbol table", obj)
		}
		for _, s := range f.Symtab.Syms {
			// A private external (N_EXT|N_PEXT) still binds across object files
			// in the final link, so it counts as global here. ld -r turns hidden
			// symbols into statics, but leaves a common symbol private external,
			// and ld64 has no -d to give it storage: such an archive is refused.
			const nStab, nType, nExt, nUndf = 0xe0, 0x0e, 0x01, 0x00
			if s.Type&nStab != 0 || s.Type&nExt == 0 {
				continue
			}
			if s.Type&nType == nUndf && s.Value == 0 { // undefined, not common
				continue
			}
			name := strings.TrimPrefix(s.Name, "_")
			if strings.HasPrefix(name, prefix) {
				exported = append(exported, name)
			} else {
				leaked = append(leaked, name)
			}
		}
		lto, ltoErr = ltostrip.ObjectSections(data)
	} else {
		return fmt.Errorf("%s is neither ELF (%v) nor Mach-O (%v)", obj, err, merr)
	}

	var problems []string
	if ltoErr != nil {
		problems = append(problems, fmt.Sprintf("LTO section check failed: %v", ltoErr))
	}
	if len(lto) > 0 {
		problems = append(problems, fmt.Sprintf("%d disallowed LTO section(s): %s", len(lto), capped(lto)))
	}
	if len(leaked) > 0 {
		problems = append(problems, fmt.Sprintf("%d global(s) outside %s*: %s", len(leaked), prefix, capped(leaked)))
	}
	if len(shared) > 0 {
		problems = append(problems, fmt.Sprintf("%d COMDAT group(s) another engine can share, so the final link may discard this engine's copy: %s", len(shared), capped(shared)))
	}
	if len(exported) == 0 {
		problems = append(problems, fmt.Sprintf("no global named %s*: the engine would export nothing", prefix))
	}
	if len(problems) > 0 {
		return cliexit.Findingsf("%s is not sealed: %s", obj, strings.Join(problems, "; "))
	}
	return nil
}

// elfSharedNames returns the names in obj the final link could merge with
// another object's: COMDAT group signatures and global common symbols.
func elfSharedNames(obj string) (groups, commons []string, err error) {
	f, err := elf.Open(obj)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if groups, err = groupSignatures(f); err != nil {
		return nil, nil, err
	}
	syms, err := f.Symbols()
	if err != nil {
		return nil, nil, fmt.Errorf("reading symbols for commons: %w", err)
	}
	for _, s := range syms {
		if s.Section == elf.SHN_COMMON && elf.ST_BIND(s.Info) != elf.STB_LOCAL {
			commons = append(commons, s.Name)
		}
	}
	return groups, commons, nil
}

// groupSignatures returns the signature symbol of every SHT_GROUP section. The
// group's sh_link names the symbol table and sh_info the symbol's index in it;
// debug/elf's Symbols omits index 0, hence the -1.
func groupSignatures(f *elf.File) ([]string, error) {
	var sigs []string
	var syms []elf.Symbol
	for _, sec := range f.Sections {
		if sec.Type != elf.SHT_GROUP {
			continue
		}
		if syms == nil {
			var err error
			if syms, err = f.Symbols(); err != nil {
				return nil, fmt.Errorf("reading symbols for COMDAT groups: %w", err)
			}
		}
		i := int(sec.Info) - 1
		if i < 0 || i >= len(syms) {
			return nil, fmt.Errorf("group %s names symbol %d of %d", sec.Name, sec.Info, len(syms))
		}
		sigs = append(sigs, syms[i].Name)
	}
	return sigs, nil
}

func capped(names []string) string {
	slices.Sort(names)
	if len(names) > maxReported {
		return strings.Join(names[:maxReported], ", ") + fmt.Sprintf(", … (%d more)", len(names)-maxReported)
	}
	return strings.Join(names, ", ")
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func run(ctx context.Context, tool string, args ...string) error {
	cmd := exec.CommandContext(ctx, tool, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w\n%s", filepath.Base(tool), strings.Join(args, " "), err, output)
	}
	return nil
}
