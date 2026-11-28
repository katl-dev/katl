package glibcabi

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"testing"
)

type fixtureSymbol struct {
	name                               string
	version                            uint16
	kind                               elf.SymType
	size                               uint64
	weakProtected, undefined, absolute bool
	hidden, local                      bool
}

const (
	unversioned    = 1
	oldVersion     = 2
	newVersion     = 3
	privateVersion = 4
	importVersion  = 5
	hiddenVersion  = 0x8000 // non-default alias in the GNU version table
	funcType       = elf.STT_FUNC
	ifuncType      = elf.STT_GNU_IFUNC
	objectType     = elf.STT_OBJECT
	tlsType        = elf.STT_TLS
)

// writeFixtureELF builds only the sections needed for ELF symbol inspection,
// so the fixtures run independently of the host compiler and architecture.
func writeFixtureELF(t *testing.T, path, soname string, symbols []fixtureSymbol, mode os.FileMode) {
	t.Helper()
	le := binary.LittleEndian
	var stringsTable, dynsym, versym, verdef, verneed, dynamic bytes.Buffer
	write := func(buffer *bytes.Buffer, value any) {
		t.Helper()
		if err := binary.Write(buffer, le, value); err != nil {
			t.Fatal(err)
		}
	}
	stringsTable.WriteByte(0)
	str := func(value string) uint32 {
		offset := uint32(stringsTable.Len())
		stringsTable.WriteString(value)
		stringsTable.WriteByte(0)
		return offset
	}

	write(&dynamic, elf.Dyn64{Tag: int64(elf.DT_SONAME), Val: uint64(str(soname))})
	write(&dynamic, elf.Dyn64{})
	for i, label := range []string{"GLIBC_2.2.5", "GLIBC_2.34", "GLIBC_PRIVATE"} {
		// Elf64_Verdef and its one Elf64_Verdaux name.
		write(&verdef, [4]uint16{1, 0, uint16(oldVersion + i), 1})
		var next uint32 = 28
		if i == 2 {
			next = 0
		}
		write(&verdef, [5]uint32{0, 20, next, str(label), 0})
	}
	// One version needed by an undefined symbol in a different SONAME.
	write(&verneed, [2]uint16{1, 1})
	write(&verneed, [3]uint32{str("libdependency.so.1"), 16, 0})
	write(&verneed, uint32(0))
	write(&verneed, [2]uint16{0, importVersion})
	write(&verneed, [2]uint32{str("DEPENDENCY_1"), 0})

	write(&dynsym, elf.Sym64{})
	write(&versym, uint16(0))
	for _, s := range symbols {
		section, binding, visibility := uint16(1), elf.STB_GLOBAL, elf.STV_DEFAULT
		switch {
		case s.undefined:
			section = uint16(elf.SHN_UNDEF)
		case s.absolute:
			section = uint16(elf.SHN_ABS)
		case s.weakProtected:
			binding, visibility = elf.STB_WEAK, elf.STV_PROTECTED
		case s.hidden:
			visibility = elf.STV_HIDDEN
		case s.local:
			binding = elf.STB_LOCAL
		}
		write(&dynsym, elf.Sym64{
			Name: str(s.name), Info: elf.ST_INFO(binding, s.kind), Other: uint8(visibility),
			Shndx: section, Size: s.size,
		})
		write(&versym, s.version)
	}

	sections := []struct {
		kind elf.SectionType
		data []byte
		link uint32
	}{
		{elf.SHT_NULL, nil, 0},
		{elf.SHT_PROGBITS, make([]byte, 64), 0},
		{elf.SHT_STRTAB, stringsTable.Bytes(), 0},
		{elf.SHT_DYNSYM, dynsym.Bytes(), 2},
		{elf.SHT_DYNAMIC, dynamic.Bytes(), 2},
		{elf.SHT_GNU_VERSYM, versym.Bytes(), 3},
		{elf.SHT_GNU_VERDEF, verdef.Bytes(), 2},
		{elf.SHT_GNU_VERNEED, verneed.Bytes(), 2},
	}
	header := elf.Header64{
		Ident:   [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:    uint16(elf.ET_DYN),
		Machine: uint16(elf.EM_X86_64),
		Version: uint32(elf.EV_CURRENT),
		Ehsize:  uint16(binary.Size(elf.Header64{})), Shentsize: uint16(binary.Size(elf.Section64{})),
		Shnum: uint16(len(sections)), Shoff: uint64(binary.Size(elf.Header64{})),
	}
	var image bytes.Buffer
	write(&image, header)
	offset := header.Shoff + uint64(header.Shnum)*uint64(header.Shentsize)
	for _, section := range sections {
		size := uint64(len(section.data))
		write(&image, elf.Section64{Type: uint32(section.kind), Off: offset, Size: size, Link: section.link})
		offset += size
	}
	for _, section := range sections {
		image.Write(section.data)
	}
	if err := os.WriteFile(path, image.Bytes(), mode); err != nil {
		t.Fatal(err)
	}
}
