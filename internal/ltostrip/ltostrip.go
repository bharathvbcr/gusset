// Package ltostrip finds and removes the LTO intermediate-representation
// sections that the go command refuses in cgo linker inputs.
//
// Go 1.26.11 and 1.27.4 (GO-2026-6853) walk every -L directory a #cgo LDFLAGS
// line or a pkg-config --libs answer names, when the directory is local to the
// build, and reject any library or object file in it that carries LTO IR: an
// ELF .llvmbc or .llvmcmd, a Mach-O __LLVM segment. A Rust staticlib always
// carries them, because it bundles the prebuilt std rlibs, which embed their
// bitcode; no rustc flag reaches those objects. The archive has to be rewritten
// without the sections before the go command sees it.
//
// The rules here are the go command's own (cmd/go/internal/work/security.go,
// isDisallowedLTOSection and the ELF and Mach-O checks), restated so that a
// check on this repository does not depend on which Go patch release ran it.
// Stripping is done member by member by the host's objcopy, and the result is
// re-read with debug/elf and debug/macho: it is written only when no member
// carries a disallowed section and every global symbol the input defined is
// still defined.
package ltostrip

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// toolTimeout bounds one objcopy run over a whole archive; ten minutes is a
// hung tool, not a slow one. probeTimeout bounds `tool --version`.
const (
	toolTimeout  = 10 * time.Minute
	probeTimeout = 30 * time.Second

	maxLongNamesBytes = 16 << 20 // 16 MiB cap on the GNU "//" long-name table
	maxBSDNameBytes   = 1 << 20  // 1 MiB cap on a single BSD "#1/len" name
)

// MaxArchiveBytes and MaxMemberBytes bound the size of archives and individual
// members that OpenArchive, ReadArchive, Scan, Strip, StripObject, and
// ObjectSectionsFile will process. Tests may override them to exercise
// size-cap enforcement without allocating multi-gigabyte fixtures.
var (
	MaxArchiveBytes int64 = 2 << 30 // 2 GiB
	MaxMemberBytes  int64 = 1 << 30 // 1 GiB
)

// shtLLVMLTO is SHT_LLVM_LTO, which debug/elf has no name for.
const shtLLVMLTO = elf.SectionType(0x6fff4c0c)

// Finding is one disallowed section in one archive member.
type Finding struct {
	Member  string
	Section string // as objcopy names it: ".llvmbc", or "__LLVM,__bitcode" on Mach-O
}

func (f Finding) String() string { return f.Member + ": " + f.Section }

// disallowedName is the go command's isDisallowedLTOSection.
func disallowedName(name string) bool {
	return strings.HasPrefix(name, ".gnu.lto_") ||
		strings.HasPrefix(name, ".gnu.debuglto_") ||
		strings.HasPrefix(name, ".llvm.lto") ||
		name == ".llvmbc" ||
		name == ".llvmcmd"
}

func disallowedSegment(name string) bool { return name == "__LLVM" || name == "__GNU_LTO" }

// openRegularFile verifies path is a regular file within maxSize bytes without
// blocking on non-regular files (such as FIFOs), then opens it and re-verifies
// via f.Stat() to avoid TOCTOU races.
func openRegularFile(path string, maxSize int64) (*os.File, int64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s is not a regular file (mode %s)", path, st.Mode())
	}
	if maxSize > 0 && st.Size() > maxSize {
		return nil, 0, fmt.Errorf("%s size %d exceeds limit %d", path, st.Size(), maxSize)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, 0, fmt.Errorf("%s is not a regular file (mode %s)", path, info.Mode())
	}
	if maxSize > 0 && info.Size() > maxSize {
		f.Close()
		return nil, 0, fmt.Errorf("%s size %d exceeds limit %d", path, info.Size(), maxSize)
	}
	return f, info.Size(), nil
}

// ObjectSections returns the disallowed sections of one object file, in the
// form objcopy takes them. An object that is neither ELF nor Mach-O is an
// error, not a clean result: a check that could not read a file must not
// report what a check that read it and found nothing reports.
func ObjectSections(data []byte) ([]string, error) {
	return ObjectSectionsReader(bytes.NewReader(data), int64(len(data)))
}

// ObjectSectionsFile opens path as a regular file bounded by MaxMemberBytes
// and returns its disallowed LTO sections without reading the full file into
// memory.
func ObjectSectionsFile(path string) ([]string, error) {
	f, size, err := openRegularFile(path, MaxMemberBytes)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ObjectSectionsReader(f, size)
}

// ObjectSectionsReader inspects an object file via io.ReaderAt without loading
// the full object payload into memory.
func ObjectSectionsReader(r io.ReaderAt, size int64) ([]string, error) {
	if size < 4 {
		return nil, errors.New("member is neither ELF nor Mach-O, so it cannot be inspected")
	}
	var magic [4]byte
	if _, err := r.ReadAt(magic[:], 0); err != nil {
		return nil, fmt.Errorf("reading object header: %w", err)
	}
	switch {
	case magic == [4]byte{'\x7f', 'E', 'L', 'F'}:
		f, err := elf.NewFile(r)
		if err != nil {
			return nil, fmt.Errorf("unreadable ELF object: %w", err)
		}
		defer f.Close()
		var out []string
		for _, s := range f.Sections {
			if disallowedName(s.Name) || s.Type == shtLLVMLTO {
				out = append(out, s.Name)
			}
		}
		return out, nil
	case isMachOMagic(magic):
		f, err := macho.NewFile(r)
		if err != nil {
			return nil, fmt.Errorf("unreadable Mach-O object: %w", err)
		}
		defer f.Close()
		var out []string
		for _, l := range f.Loads {
			if seg, ok := l.(*macho.Segment); ok && disallowedSegment(seg.Name) && seg.Nsect == 0 {
				// An empty segment is rejected too and no section name removes it.
				return nil, fmt.Errorf("empty LTO segment %s", seg.Name)
			}
		}
		for _, s := range f.Sections {
			if disallowedSegment(s.Seg) || disallowedName(s.Name) {
				out = append(out, s.Seg+","+s.Name)
			}
		}
		return out, nil
	case magic == [4]byte{'B', 'C', 0xc0, 0xde}, magic == [4]byte{0xde, 0xc0, 0x17, 0x0b}:
		return nil, errors.New("raw LLVM bitcode member; it has no sections to remove (built with -C linker-plugin-lto?)")
	}
	return nil, errors.New("member is neither ELF nor Mach-O, so it cannot be inspected")
}

// isMachOMagic reports a thin Mach-O object. A universal (fat) object is left
// out on purpose: debug/macho reads one slice only, and a check that read one
// slice would call the other clean.
func isMachOMagic(magic [4]byte) bool {
	switch magic {
	case [4]byte{0xcf, 0xfa, 0xed, 0xfe}, [4]byte{0xce, 0xfa, 0xed, 0xfe}, // little endian, 64 and 32 bit
		[4]byte{0xfe, 0xed, 0xfa, 0xcf}, [4]byte{0xfe, 0xed, 0xfa, 0xce}:
		return true
	}
	return false
}

// definedGlobals returns the sorted global symbols an object defines, commons
// included. Stripping sections must not change this set.
func definedGlobals(data []byte) ([]string, error) {
	return definedGlobalsReader(bytes.NewReader(data), int64(len(data)))
}

func definedGlobalsReader(r io.ReaderAt, size int64) ([]string, error) {
	if size < 4 {
		return nil, errors.New("member is neither ELF nor Mach-O")
	}
	var magic [4]byte
	if _, err := r.ReadAt(magic[:], 0); err != nil {
		return nil, err
	}
	var names []string
	switch {
	case magic == [4]byte{'\x7f', 'E', 'L', 'F'}:
		f, err := elf.NewFile(r)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		syms, err := f.Symbols()
		if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
			return nil, err
		}
		for _, s := range syms {
			if s.Section != elf.SHN_UNDEF && elf.ST_BIND(s.Info) != elf.STB_LOCAL {
				names = append(names, s.Name)
			}
		}
	case isMachOMagic(magic):
		f, err := macho.NewFile(r)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if f.Symtab != nil {
			const nStab, nType, nExt = 0xe0, 0x0e, 0x01
			for _, s := range f.Symtab.Syms {
				if s.Type&nStab != 0 || s.Type&nExt == 0 {
					continue
				}
				if s.Type&nType != 0 || s.Value != 0 { // defined, or a common
					names = append(names, s.Name)
				}
			}
		}
	default:
		return nil, errors.New("member is neither ELF nor Mach-O")
	}
	sort.Strings(names)
	return names, nil
}

// Member is one archive member that is not a symbol table or the GNU long-name
// table. BSD is set when its name was a #1/len one.
type Member struct {
	Name string
	Data []byte
	BSD  bool
}

// Archive is an open ar archive whose members are accessed via io.SectionReader
// without loading the entire archive into memory.
type Archive struct {
	path    string
	file    *os.File
	size    int64
	Members []ArchiveMember
}

// ArchiveMember describes one member of an open Archive (excluding symbol
// tables and the GNU long-name table).
type ArchiveMember struct {
	Name   string
	Size   int64
	Offset int64
	BSD    bool
	Reader *io.SectionReader
}

// Close closes the underlying archive file.
func (a *Archive) Close() error {
	if a == nil || a.file == nil {
		return nil
	}
	f := a.file
	a.file = nil
	return f.Close()
}

// OpenArchive opens an ar archive (GNU/SysV or BSD format) as a regular file
// bounded by MaxArchiveBytes and indexes its members with io.SectionReader
// descriptors without loading member payloads into memory.
func OpenArchive(path string) (*Archive, error) {
	f, size, err := openRegularFile(path, MaxArchiveBytes)
	if err != nil {
		return nil, err
	}
	a, err := openArchiveFile(path, f, size)
	if err != nil {
		f.Close()
		return nil, err
	}
	return a, nil
}

func openArchiveFile(path string, f *os.File, fileSize int64) (*Archive, error) {
	const magic, header = "!<arch>\n", 60
	if fileSize < int64(len(magic)) {
		return nil, fmt.Errorf("%s is not an ar archive", path)
	}
	var magicBuf [len(magic)]byte
	if _, err := f.ReadAt(magicBuf[:], 0); err != nil {
		return nil, err
	}
	if string(magicBuf[:]) != magic {
		return nil, fmt.Errorf("%s is not an ar archive", path)
	}
	var members []ArchiveMember
	var longNames []byte // the GNU "//" table, which precedes the members that name into it
	var hdr [header]byte
	for off := int64(len(magic)); off < fileSize; {
		if off+header > fileSize {
			return nil, fmt.Errorf("%s: malformed member header at offset %d", path, off)
		}
		if _, err := f.ReadAt(hdr[:], off); err != nil {
			return nil, fmt.Errorf("%s: reading member header at offset %d: %w", path, off, err)
		}
		if hdr[58] != '`' || hdr[59] != '\n' {
			return nil, fmt.Errorf("%s: malformed member header at offset %d", path, off)
		}
		name := strings.TrimSpace(string(hdr[0:16]))
		size, err := strconv.ParseInt(strings.TrimSpace(string(hdr[48:58])), 10, 64)
		if err != nil || size < 0 || size > fileSize-(off+header) {
			return nil, fmt.Errorf("%s: bad member size at offset %d", path, off)
		}
		bodyOff := off + header
		bodySize := size
		n, bsd := strings.CutPrefix(name, "#1/")
		if bsd { // BSD: name precedes the data
			nlen, err := strconv.ParseInt(n, 10, 64)
			if err != nil || nlen < 0 || nlen > bodySize || nlen > maxBSDNameBytes {
				return nil, fmt.Errorf("%s: bad BSD name length at offset %d", path, off)
			}
			nameBuf := make([]byte, nlen)
			if _, err := f.ReadAt(nameBuf, bodyOff); err != nil {
				return nil, fmt.Errorf("%s: reading BSD name at offset %d: %w", path, off, err)
			}
			name = strings.TrimRight(string(nameBuf), "\x00")
			bodyOff += nlen
			bodySize -= nlen
		}
		switch name {
		case "//":
			limit := int64(maxLongNamesBytes)
			if MaxMemberBytes > 0 && MaxMemberBytes < limit {
				limit = MaxMemberBytes
			}
			if bodySize > limit {
				return nil, fmt.Errorf("%s: GNU long-name table size %d exceeds limit %d", path, bodySize, limit)
			}
			longNames = make([]byte, bodySize)
			if _, err := f.ReadAt(longNames, bodyOff); err != nil {
				return nil, fmt.Errorf("%s: reading GNU long-name table: %w", path, err)
			}
		case "/", "/SYM64/", "__.SYMDEF", "__.SYMDEF SORTED", "__.SYMDEF_64", "__.SYMDEF_64 SORTED":
		default:
			if !bsd {
				if name, err = gnuName(name, longNames); err != nil {
					return nil, fmt.Errorf("%s: member at offset %d: %w", path, off, err)
				}
			}
			if MaxMemberBytes > 0 && bodySize > MaxMemberBytes {
				return nil, fmt.Errorf("%s(%s): member size %d exceeds limit %d", path, name, bodySize, MaxMemberBytes)
			}
			members = append(members, ArchiveMember{
				Name:   name,
				Size:   bodySize,
				Offset: bodyOff,
				BSD:    bsd,
				Reader: io.NewSectionReader(f, bodyOff, bodySize),
			})
		}
		off += header + size + size%2
	}
	return &Archive{path: path, file: f, size: fileSize, Members: members}, nil
}

// ReadArchive returns every member of an ar archive (GNU/SysV and BSD formats).
// It is a bounded compatibility wrapper around OpenArchive.
func ReadArchive(path string) ([]Member, error) {
	a, err := OpenArchive(path)
	if err != nil {
		return nil, err
	}
	defer a.Close()
	out := make([]Member, len(a.Members))
	for i, m := range a.Members {
		data := make([]byte, m.Size)
		if _, err := io.ReadFull(io.NewSectionReader(a.file, m.Offset, m.Size), data); err != nil {
			return nil, fmt.Errorf("%s(%s): %w", path, m.Name, err)
		}
		out[i] = Member{Name: m.Name, Data: data, BSD: m.BSD}
	}
	return out, nil
}

// gnuName returns a GNU/SysV member's real name: "/123" is an offset into the
// "//" table, whose entries end in "/\n", and a short name carries a trailing
// "/". Objcopy rebuilds that table, so the raw field of the same member differs
// between an archive and its stripped copy; the real name does not.
func gnuName(field string, table []byte) (string, error) {
	if ref, ok := strings.CutPrefix(field, "/"); ok && ref != "" {
		off, err := strconv.Atoi(ref)
		if err != nil || off < 0 || off >= len(table) {
			return "", fmt.Errorf("long name reference %q is outside the %d-byte name table", field, len(table))
		}
		end := bytes.Index(table[off:], []byte("/\n"))
		if end < 0 {
			return "", fmt.Errorf("long name at %d in the name table is unterminated", off)
		}
		return string(table[off : off+end]), nil
	}
	return strings.TrimSuffix(field, "/"), nil
}

// Scan returns every disallowed section in an archive or a single object file.
// A member it cannot read is an error.
func Scan(path string) ([]Finding, error) {
	f, size, err := openRegularFile(path, MaxArchiveBytes)
	if err != nil {
		return nil, err
	}
	var magic [8]byte
	isArchive := false
	if size >= int64(len(magic)) {
		if _, err := f.ReadAt(magic[:], 0); err != nil {
			f.Close()
			return nil, err
		}
		isArchive = string(magic[:]) == "!<arch>\n"
	}
	if !isArchive {
		defer f.Close()
		if MaxMemberBytes > 0 && size > MaxMemberBytes {
			return nil, fmt.Errorf("%s size %d exceeds member limit %d", path, size, MaxMemberBytes)
		}
		secs, err := ObjectSectionsReader(f, size)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return findings(filepath.Base(path), secs), nil
	}
	a, err := openArchiveFile(path, f, size)
	if err != nil {
		f.Close()
		return nil, err
	}
	defer a.Close()
	var out []Finding
	for _, m := range a.Members {
		secs, err := ObjectSectionsReader(m.Reader, m.Size)
		if err != nil {
			return nil, fmt.Errorf("%s(%s): %w", path, m.Name, err)
		}
		out = append(out, findings(m.Name, secs)...)
	}
	return out, nil
}

func findings(member string, sections []string) []Finding {
	var out []Finding
	for _, s := range sections {
		out = append(out, Finding{Member: member, Section: s})
	}
	return out
}

// Result says what a Strip did.
type Result struct {
	Members  int      // members in the archive
	Stripped int      // members that carried a disallowed section
	Removed  []string // distinct section names passed to objcopy
	Tool     string   // the objcopy used; empty when nothing needed removing
}

// Strip writes out as in without its LTO IR sections. out may equal in. It
// writes out only when the stripped archive re-reads clean with every defined
// global symbol intact, and on any error leaves out as it was. An archive with
// nothing to remove is copied unchanged and needs no objcopy.
func Strip(ctx context.Context, in, out string) (Result, error) {
	a, err := OpenArchive(in)
	if err != nil {
		return Result{}, err
	}
	defer a.Close()

	res := Result{Members: len(a.Members)}
	memberNames := make([]string, len(a.Members))
	before := make([][]string, len(a.Members))
	removed := map[string]bool{}
	for i, m := range a.Members {
		memberNames[i] = m.Name
		secs, err := ObjectSectionsReader(m.Reader, m.Size)
		if err != nil {
			return res, fmt.Errorf("%s(%s): %w", in, m.Name, err)
		}
		if before[i], err = definedGlobalsReader(m.Reader, m.Size); err != nil {
			return res, fmt.Errorf("%s(%s): %w", in, m.Name, err)
		}
		if len(secs) > 0 {
			res.Stripped++
		}
		for _, s := range secs {
			removed[s] = true
		}
	}
	for s := range removed {
		res.Removed = append(res.Removed, s)
	}
	sort.Strings(res.Removed)

	ws, err := NewWorkspace(out)
	if err != nil {
		return res, err
	}
	defer ws.Close()

	const workName = "work.a"
	workPath := ws.Path(workName)
	if err := copyBoundedFile(a.file, a.size, workPath); err != nil {
		return res, fmt.Errorf("cannot stage %s: %w", in, err)
	}
	if err := a.Close(); err != nil {
		return res, err
	}

	if len(removed) > 0 {
		tool, err := FindTool(ctx)
		if err != nil {
			return res, err
		}
		res.Tool = tool
		args := make([]string, 0, len(res.Removed)+1)
		for _, s := range res.Removed {
			args = append(args, "--remove-section="+s)
		}
		args = append(args, workName)
		if err := runObjcopyInDir(ctx, ws.Dir, tool, args); err != nil {
			return res, err
		}
		if err := verifyStripped(workPath, memberNames, before); err != nil {
			return res, fmt.Errorf("%s did not produce a clean archive, %s not written: %w", filepath.Base(tool), out, err)
		}
	}
	if err := ws.Commit(workName); err != nil {
		return res, err
	}
	return res, nil
}

// StripObject removes all disallowed LTO sections from a single ELF or Mach-O
// object file in place using a private staging workspace. If the object carries
// no disallowed sections, it is left untouched and no objcopy is invoked.
func StripObject(ctx context.Context, path string) (Result, error) {
	f, size, err := openRegularFile(path, MaxMemberBytes)
	if err != nil {
		return Result{}, err
	}
	defer f.Close()

	secs, err := ObjectSectionsReader(f, size)
	if err != nil {
		return Result{}, fmt.Errorf("%s: %w", path, err)
	}
	res := Result{Members: 1}
	if len(secs) == 0 {
		return res, nil
	}
	before, err := definedGlobalsReader(f, size)
	if err != nil {
		return res, fmt.Errorf("%s: %w", path, err)
	}
	removed := map[string]bool{}
	for _, s := range secs {
		removed[s] = true
	}
	for s := range removed {
		res.Removed = append(res.Removed, s)
	}
	sort.Strings(res.Removed)
	res.Stripped = 1

	ws, err := NewWorkspace(path)
	if err != nil {
		return res, err
	}
	defer ws.Close()

	const workName = "work.o"
	workPath := ws.Path(workName)
	if err := copyBoundedFile(f, size, workPath); err != nil {
		return res, fmt.Errorf("cannot stage %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return res, err
	}

	tool, err := FindTool(ctx)
	if err != nil {
		return res, err
	}
	res.Tool = tool
	args := make([]string, 0, len(res.Removed)+1)
	for _, s := range res.Removed {
		args = append(args, "--remove-section="+s)
	}
	args = append(args, workName)
	if err := runObjcopyInDir(ctx, ws.Dir, tool, args); err != nil {
		return res, err
	}

	af, asize, err := openRegularFile(workPath, MaxMemberBytes)
	if err != nil {
		return res, err
	}
	defer af.Close()
	afterSecs, err := ObjectSectionsReader(af, asize)
	if err != nil {
		return res, fmt.Errorf("%s did not produce a readable object, %s not written: %w", filepath.Base(tool), path, err)
	}
	if len(afterSecs) > 0 {
		return res, fmt.Errorf("%s did not produce a clean object, %s not written: still has %s", filepath.Base(tool), path, strings.Join(afterSecs, ", "))
	}
	afterGlobals, err := definedGlobalsReader(af, asize)
	if err != nil {
		return res, fmt.Errorf("%s did not produce a clean object, %s not written: %w", filepath.Base(tool), path, err)
	}
	if strings.Join(afterGlobals, "\x00") != strings.Join(before, "\x00") {
		return res, fmt.Errorf("%s changed the globals %s defines (%d before, %d after)", filepath.Base(tool), path, len(before), len(afterGlobals))
	}
	if err := af.Close(); err != nil {
		return res, err
	}
	if err := ws.Commit(workName); err != nil {
		return res, err
	}
	return res, nil
}

func runObjcopyInDir(ctx context.Context, dir, tool string, args []string) error {
	rctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, ResolveToolPath(tool), args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w\n%s", filepath.Base(tool), strings.Join(args, " "), err, output)
	}
	return nil
}

// verifyStripped re-reads the archive objcopy wrote: the same members in the
// same order, none with a disallowed section, each defining the same globals.
func verifyStripped(path string, wantNames []string, globals [][]string) error {
	a, err := OpenArchive(path)
	if err != nil {
		return err
	}
	defer a.Close()
	if len(a.Members) != len(wantNames) {
		return fmt.Errorf("%d members, want %d", len(a.Members), len(wantNames))
	}
	for i, m := range a.Members {
		if m.Name != wantNames[i] {
			return fmt.Errorf("member %d is %q, want %q", i, m.Name, wantNames[i])
		}
		secs, err := ObjectSectionsReader(m.Reader, m.Size)
		if err != nil {
			return fmt.Errorf("member %s: %w", m.Name, err)
		}
		if len(secs) > 0 {
			return fmt.Errorf("member %s still has %s", m.Name, strings.Join(secs, ", "))
		}
		got, err := definedGlobalsReader(m.Reader, m.Size)
		if err != nil {
			return fmt.Errorf("member %s: %w", m.Name, err)
		}
		if strings.Join(got, "\x00") != strings.Join(globals[i], "\x00") {
			return fmt.Errorf("member %s changed the globals it defines (%d before, %d after)", m.Name, len(globals[i]), len(got))
		}
	}
	return nil
}

// StripTree strips, in place, every .a file under root that carries a
// disallowed section, and returns how many it rewrote. It exists for a build
// tree that was produced by a revision with no staging step (the bench job's
// base checkout), where the go command walks the whole of cargo's output.
func StripTree(ctx context.Context, root string) (int, error) {
	var rewritten int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".a") {
			return nil
		}
		res, err := Strip(ctx, path, path)
		if err != nil {
			return err
		}
		if res.Stripped > 0 {
			rewritten++
		}
		return nil
	})
	return rewritten, err
}

// FindTool returns an objcopy that accepts --remove-section on this host's
// archives and actually runs. $OBJCOPY wins. Otherwise, in order: llvm-objcopy
// on PATH, the rust-objcopy of rustc's sysroot (the llvm-tools component), and,
// off darwin, the system objcopy. A candidate is probed with --version because
// a rustup component can be present and still fail to load libLLVM.
func FindTool(ctx context.Context) (string, error) {
	if v := os.Getenv("OBJCOPY"); v != "" {
		if err := probe(ctx, v); err != nil {
			return "", fmt.Errorf("$OBJCOPY=%s does not run: %w", v, err)
		}
		return v, nil
	}
	cands := []string{"llvm-objcopy"}
	if p := rustObjcopy(ctx); p != "" {
		cands = append(cands, p)
	}
	if runtime.GOOS != "darwin" { // GNU objcopy cannot rewrite Mach-O
		cands = append(cands, "objcopy")
	}
	var tried []string
	for _, c := range cands {
		err := probe(ctx, c)
		if err == nil {
			return c, nil
		}
		tried = append(tried, fmt.Sprintf("%s (%v)", c, err))
	}
	return "", fmt.Errorf("no objcopy to strip LTO sections with; tried %s; install llvm-tools (`rustup component add llvm-tools`) or set OBJCOPY", strings.Join(tried, ", "))
}

func probe(ctx context.Context, tool string) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, tool, "--version").CombinedOutput()
	if err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		if first == "" {
			return err
		}
		return fmt.Errorf("%w: %s", err, first)
	}
	return nil
}

// rustObjcopy is <sysroot>/lib/rustlib/<host>/bin/rust-objcopy, or "" when
// rustc cannot say.
func rustObjcopy(ctx context.Context) string {
	rustc := os.Getenv("RUSTC")
	if rustc == "" {
		rustc = "rustc"
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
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
	p := filepath.Join(strings.TrimSpace(string(sysroot)), "lib", "rustlib", host, "bin", "rust-objcopy")
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}
