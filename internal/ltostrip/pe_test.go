package ltostrip

import (
	"bytes"
	"context"
	"debug/pe"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// syntheticCOFFObject builds a minimal valid x86_64 COFF object file with a
// .text section, optional extra sections (such as .llvmbc / .llvmcmd), and a
// COFF symbol table containing one defined global, one common, one local, and
// one undefined external symbol.
func syntheticCOFFObject(t *testing.T, globalSym string, extraSections ...string) []byte {
	t.Helper()

	type secSpec struct {
		name string
		data []byte
	}
	secs := []secSpec{
		{name: ".text", data: []byte{0xc3, 0x90, 0x90, 0x90}},
	}
	for _, name := range extraSections {
		secs = append(secs, secSpec{name: name, data: []byte{1, 2, 3, 4}})
	}

	// Build COFF string table (starts with 4-byte total size).
	var strTab bytes.Buffer
	strTab.Write([]byte{0, 0, 0, 0})
	addStr := func(s string) [8]byte {
		var out [8]byte
		if len(s) <= 8 {
			copy(out[:], s)
			return out
		}
		off := uint32(strTab.Len())
		strTab.WriteString(s)
		strTab.WriteByte(0)
		binary.LittleEndian.PutUint32(out[4:8], off)
		return out
	}

	const (
		fileHdrSize = 20
		secHdrSize  = 40
		symSize     = 18
	)

	dataOff := uint32(fileHdrSize + len(secs)*secHdrSize)
	secOffsets := make([]uint32, len(secs))
	for i, s := range secs {
		secOffsets[i] = dataOff
		dataOff += uint32(len(s.data))
	}
	symTableOff := dataOff

	type coffSym struct {
		name         [8]byte
		value        uint32
		sectionNum   int16
		symType      uint16
		storageClass uint8
		numAux       uint8
	}
	const (
		symClassExternal = 2
		symClassStatic   = 3
	)
	syms := []coffSym{
		{name: addStr(globalSym), value: 0, sectionNum: 1, storageClass: symClassExternal},
		{name: addStr("common_v"), value: 8, sectionNum: 0, storageClass: symClassExternal},
		{name: addStr("local_fn"), value: 0, sectionNum: 1, storageClass: symClassStatic},
		{name: addStr("ext_ref"), value: 0, sectionNum: 0, storageClass: symClassExternal},
	}

	strBytes := strTab.Bytes()
	binary.LittleEndian.PutUint32(strBytes[:4], uint32(len(strBytes)))

	var buf bytes.Buffer
	// COFF FileHeader (20 bytes)
	_ = binary.Write(&buf, binary.LittleEndian, pe.FileHeader{
		Machine:              pe.IMAGE_FILE_MACHINE_AMD64,
		NumberOfSections:     uint16(len(secs)),
		PointerToSymbolTable: symTableOff,
		NumberOfSymbols:      uint32(len(syms)),
	})
	// Section headers (40 bytes each)
	for i, s := range secs {
		var name [8]byte
		copy(name[:], s.name)
		_ = binary.Write(&buf, binary.LittleEndian, pe.SectionHeader32{
			Name:             name,
			SizeOfRawData:    uint32(len(s.data)),
			PointerToRawData: secOffsets[i],
			Characteristics:  0x60000020, // CNT_CODE | MEM_EXECUTE | MEM_READ
		})
	}
	// Section raw data
	for _, s := range secs {
		buf.Write(s.data)
	}
	// Symbol table (18 bytes each)
	for _, sym := range syms {
		buf.Write(sym.name[:])
		_ = binary.Write(&buf, binary.LittleEndian, sym.value)
		_ = binary.Write(&buf, binary.LittleEndian, sym.sectionNum)
		_ = binary.Write(&buf, binary.LittleEndian, sym.symType)
		buf.WriteByte(sym.storageClass)
		buf.WriteByte(sym.numAux)
	}
	// String table
	buf.Write(strBytes)

	return buf.Bytes()
}

func TestPECOFF_ObjectSectionsAndDefinedGlobals(t *testing.T) {
	withLTO := syntheticCOFFObject(t, "gusset_init", ".llvmbc", ".llvmcmd")
	secs, err := ObjectSections(withLTO)
	if err != nil {
		t.Fatalf("ObjectSections(PE/COFF with LTO): %v", err)
	}
	if !slices.Equal(secs, []string{".llvmbc", ".llvmcmd"}) {
		t.Fatalf("ObjectSections(PE/COFF with LTO) = %v; want [.llvmbc .llvmcmd]", secs)
	}

	globals, err := definedGlobals(withLTO)
	if err != nil {
		t.Fatalf("definedGlobals(PE/COFF): %v", err)
	}
	if !slices.Equal(globals, []string{"common_v", "gusset_init"}) {
		t.Fatalf("definedGlobals(PE/COFF) = %v; want [common_v gusset_init]", globals)
	}

	clean := syntheticCOFFObject(t, "gusset_handle_open")
	secs, err = ObjectSections(clean)
	if err != nil || len(secs) != 0 {
		t.Fatalf("ObjectSections(clean PE/COFF) = %v, %v; want none", secs, err)
	}
}

func TestPECOFF_ScanAndStripArchive(t *testing.T) {
	dir := t.TempDir()
	ltoObj := filepath.Join(dir, "with_lto.obj")
	cleanObj := filepath.Join(dir, "clean.obj")
	if err := os.WriteFile(ltoObj, syntheticCOFFObject(t, "gusset_init", ".llvmbc", ".llvmcmd"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cleanObj, syntheticCOFFObject(t, "gusset_handle_open"), 0o644); err != nil {
		t.Fatal(err)
	}

	in := archive(t, dir, "windows.a", ltoObj, cleanObj)
	findings, err := Scan(in)
	if err != nil {
		t.Fatalf("Scan(PE/COFF archive): %v", err)
	}
	if len(findings) != 2 {
		t.Fatalf("Scan(PE/COFF archive) = %v; want 2 findings (.llvmbc, .llvmcmd)", findings)
	}

	out := filepath.Join(dir, "windows_stripped.a")
	res, err := Strip(context.Background(), in, out)
	if err != nil {
		t.Fatalf("Strip(PE/COFF archive): %v", err)
	}
	if res.Members != 2 || res.Stripped != 1 || !slices.Equal(res.Removed, []string{".llvmbc", ".llvmcmd"}) {
		t.Fatalf("Strip result = %+v; want 2 members, 1 stripped, removed [.llvmbc .llvmcmd]", res)
	}
	after, err := Scan(out)
	if err != nil || len(after) != 0 {
		t.Fatalf("Scan(stripped PE/COFF archive) = %v, %v; want clean", after, err)
	}
}
