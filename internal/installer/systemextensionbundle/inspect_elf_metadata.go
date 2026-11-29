package systemextensionbundle

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// Dynamic tables are bounded by the size of their object, which the image
	// limits bound. These limits bound a single string within them.
	maxELFName   = 4 << 10 // SONAME, RUNPATH and version names.
	maxELFSymbol = 64 << 10
)

// elfTables holds the loader-visible tables of one dynamic object.
type elfTables struct {
	order   binary.ByteOrder
	dynamic map[elf.DynTag][]uint64
	strings *dynstr
	symbols []byte
	// versym holds one version index per symbol, or is nil without version
	// tables.
	versym   []byte
	versions map[uint16]symbolVersion
}

// symbolVersion names a version index. The library is empty for a version
// that the object defines itself.
type symbolVersion struct{ version, library string }

// dynstr reads names from a dynamic string table without copying the table
// once per reference. A name is allocated once per offset, and the bytes
// scanned and the strings allocated are charged to the inspection budget, so
// a hostile table cannot make the inspector allocate more than the budget.
type dynstr struct {
	data  []byte
	named map[uint64]string
	spend func(int) error
}

// scan returns the NUL-terminated name at offset without copying it.
func (d *dynstr) scan(offset uint64, limit int) ([]byte, error) {
	if offset >= uint64(len(d.data)) {
		return nil, errors.New("name offset lies outside the string table")
	}
	rest := d.data[offset:]
	if len(rest) > limit+1 {
		rest = rest[:limit+1]
	}
	end := bytes.IndexByte(rest, 0)
	scanned := len(rest)
	if end >= 0 {
		scanned = end + 1
	}
	if err := d.spend(scanned); err != nil {
		return nil, err
	}
	switch {
	case end >= 0:
		return rest[:end], nil
	case len(rest) > limit:
		return nil, fmt.Errorf("name exceeds %d bytes", limit)
	default:
		return nil, errors.New("name is not terminated")
	}
}

func (d *dynstr) get(offset uint64, limit int) (string, error) {
	if name, ok := d.named[offset]; ok {
		return name, nil
	}
	data, err := d.scan(offset, limit)
	if err != nil {
		return "", err
	}
	if err := d.spend(len(data)); err != nil {
		return "", err
	}
	name := string(data)
	d.named[offset] = name
	return name, nil
}

// names reads the names that the entries with a tag refer to.
func (t *elfTables) names(tag elf.DynTag) ([]string, error) {
	var names []string
	for _, offset := range t.dynamic[tag] {
		name, err := t.strings.get(offset, maxELFName)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tag, err)
		}
		names = append(names, name)
	}
	return names, nil
}

// checkDynamicSections reads the dynamic tables from the sections debug/elf
// exposes. Reject objects whose loader-visible dynamic tables would instead
// come from a different part of the file. Every table lies within the object,
// so its size is bounded by the image limits, and its bytes are charged to the
// inspection budget through the reader.
func checkDynamicSections(file *elf.File, dynamic *elf.Prog, fileSize uint64, spend func(int) error) (*elfTables, error) {
	selected := make(map[elf.SectionType]*elf.Section)
	for _, section := range file.Sections {
		switch section.Type {
		case elf.SHT_DYNAMIC, elf.SHT_DYNSYM, elf.SHT_GNU_VERSYM, elf.SHT_GNU_VERNEED, elf.SHT_GNU_VERDEF:
		default:
			continue
		}
		if selected[section.Type] != nil {
			return nil, fmt.Errorf("duplicate %s", section.Type)
		}
		selected[section.Type] = section
		if !loaderSection(file, section, fileSize) {
			return nil, fmt.Errorf("invalid extent for %s", section.Type)
		}
	}
	table := selected[elf.SHT_DYNAMIC]
	if table == nil || table.Offset != dynamic.Off || table.Addr != dynamic.Vaddr || table.Size != dynamic.Filesz {
		return nil, fmt.Errorf("SHT_DYNAMIC disagrees with PT_DYNAMIC")
	}
	const maxDynamicTable = 128 << 10
	if table.Size > maxDynamicTable {
		return nil, fmt.Errorf("dynamic table exceeds %d bytes", maxDynamicTable)
	}
	if int(table.Link) >= len(file.Sections) {
		return nil, fmt.Errorf("invalid dynamic string table link")
	}
	strtab := file.Sections[table.Link]
	if strtab.Type != elf.SHT_STRTAB || !loaderSection(file, strtab, fileSize) {
		return nil, fmt.Errorf("invalid dynamic string table")
	}

	// The loader stops at DT_NULL, so reject live entries past that
	// terminator.
	raw, err := table.Data()
	dynamicEntrySize := binary.Size(elf.Dyn64{})
	if err != nil || len(raw)%dynamicEntrySize != 0 {
		return nil, fmt.Errorf("invalid dynamic table entries")
	}
	tables := &elfTables{order: file.ByteOrder, dynamic: make(map[elf.DynTag][]uint64)}
	terminated := false
	for len(raw) > 0 {
		entry := raw[:dynamicEntrySize]
		raw = raw[dynamicEntrySize:]
		tag := elf.DynTag(file.ByteOrder.Uint64(entry[:8]))
		switch {
		case tag == elf.DT_NULL:
			terminated = true
		case terminated:
			return nil, fmt.Errorf("dynamic entry after DT_NULL")
		default:
			tables.dynamic[tag] = append(tables.dynamic[tag], file.ByteOrder.Uint64(entry[8:]))
		}
	}
	if !terminated {
		return nil, fmt.Errorf("missing DT_NULL")
	}
	for _, binding := range []struct {
		tag     elf.DynTag
		section *elf.Section
	}{
		{elf.DT_STRTAB, strtab},
		{elf.DT_SYMTAB, selected[elf.SHT_DYNSYM]},
		{elf.DT_VERSYM, selected[elf.SHT_GNU_VERSYM]},
		{elf.DT_VERNEED, selected[elf.SHT_GNU_VERNEED]},
		{elf.DT_VERDEF, selected[elf.SHT_GNU_VERDEF]},
	} {
		values := tables.dynamic[binding.tag]
		if binding.section == nil && len(values) != 0 ||
			binding.section != nil && (len(values) != 1 || values[0] != binding.section.Addr) {
			return nil, fmt.Errorf("%s disagrees with its section", binding.tag)
		}
	}
	if sizes := tables.dynamic[elf.DT_STRSZ]; len(sizes) != 1 || sizes[0] != strtab.Size {
		return nil, fmt.Errorf("DT_STRSZ disagrees with its section")
	}
	symbolCount := uint64(0)
	if symbols := selected[elf.SHT_DYNSYM]; symbols != nil {
		const symbolSize = elf.Sym64Size
		if symbols.Link != table.Link || symbols.Size < symbolSize || symbols.Size%symbolSize != 0 {
			return nil, fmt.Errorf("invalid dynamic symbol table")
		}
		if sizes := tables.dynamic[elf.DT_SYMENT]; len(sizes) != 1 || sizes[0] != symbolSize {
			return nil, fmt.Errorf("DT_SYMENT disagrees with the dynamic symbol table")
		}
		symbolCount = symbols.Size / symbolSize
	}
	if err := checkSymbolRelocations(file, tables.dynamic, symbolCount, fileSize); err != nil {
		return nil, err
	}
	versions := selected[elf.SHT_GNU_VERSYM]
	if versions != nil && versions.Size != 2*symbolCount {
		return nil, fmt.Errorf("version indexes do not cover the dynamic symbol table")
	}

	data, err := strtab.Data()
	if err != nil {
		return nil, err
	}
	tables.strings = &dynstr{data: data, named: make(map[uint64]string), spend: spend}
	if symbols := selected[elf.SHT_DYNSYM]; symbols != nil {
		if tables.symbols, err = symbols.Data(); err != nil {
			return nil, err
		}
	}
	if versions != nil {
		if tables.versym, err = versions.Data(); err != nil {
			return nil, err
		}
	}
	tables.versions = make(map[uint16]symbolVersion)
	// A symbol resolves its version index to a needed version first and to a
	// version the object defines second.
	for _, spec := range []struct {
		section                                     *elf.Section
		countTag                                    elf.DynTag
		headerSize, auxSize, countOffset, auxOffset int
		needed                                      bool
	}{
		{selected[elf.SHT_GNU_VERNEED], elf.DT_VERNEEDNUM, 16, 16, 2, 8, true},
		{selected[elf.SHT_GNU_VERDEF], elf.DT_VERDEFNUM, 20, 8, 6, 12, false},
	} {
		if spec.section == nil {
			continue
		}
		if versions == nil || spec.section.Link != table.Link {
			return nil, fmt.Errorf("%s is missing its version indexes or dynamic string table", spec.section.Type)
		}
		counts := tables.dynamic[spec.countTag]
		if len(counts) != 1 || counts[0] != uint64(spec.section.Info) {
			return nil, fmt.Errorf("%s disagrees with its section", spec.countTag)
		}
		if err := tables.readVersions(spec.section, counts[0], spec.headerSize, spec.auxSize, spec.countOffset, spec.auxOffset, spec.needed); err != nil {
			return nil, err
		}
	}
	return tables, nil
}

// readVersions verifies that version and auxiliary lists make progress without
// overlap, and records the names of the versions they declare.
func (t *elfTables) readVersions(section *elf.Section, records uint64, headerSize, auxSize, countOffset, auxOffset int, needed bool) error {
	data, err := section.Data()
	if err != nil {
		return err
	}
	order := t.order
	for record := uint64(0); record < records; record++ {
		if len(data) < headerSize {
			return fmt.Errorf("truncated %s", section.Type)
		}
		count := int(order.Uint16(data[countOffset:]))
		aux := int(order.Uint32(data[auxOffset:]))
		next := int(order.Uint32(data[headerSize-4:]))
		end := len(data)
		if next != 0 {
			end = next
		}
		if order.Uint16(data) != 1 || end > len(data) || (next == 0) != (record+1 == records) ||
			count == 0 || aux < headerSize || aux > end-auxSize {
			return fmt.Errorf("invalid record in %s", section.Type)
		}
		library := ""
		if needed {
			if library, err = t.strings.get(uint64(order.Uint32(data[4:])), maxELFName); err != nil {
				return fmt.Errorf("%s file name: %w", section.Type, err)
			}
		}
		for index := 0; index < count; index++ {
			if aux > end-auxSize {
				return fmt.Errorf("truncated auxiliary record in %s", section.Type)
			}
			stride := int(order.Uint32(data[aux+auxSize-4:]))
			if index+1 == count && stride != 0 || index+1 < count && stride < auxSize {
				return fmt.Errorf("invalid auxiliary record in %s", section.Type)
			}
			// A verneed auxiliary names the version it needs under its own
			// index. The first auxiliary of a verdef names the version.
			var number uint16
			var name uint32
			switch {
			case needed:
				number, name = order.Uint16(data[aux+6:]), order.Uint32(data[aux+8:])
			case index == 0:
				number, name = order.Uint16(data[4:]), order.Uint32(data[aux:])
			default:
				aux += stride
				continue
			}
			if _, exists := t.versions[number]; !exists {
				version, err := t.strings.get(uint64(name), maxELFName)
				if err != nil {
					return fmt.Errorf("%s version name: %w", section.Type, err)
				}
				t.versions[number] = symbolVersion{version: version, library: library}
			}
			aux += stride
		}
		data = data[end:]
	}
	return nil
}

// Relocations use indexes from PT_LOAD data, even if a forged section table
// hides the matching symbol and version entries from debug/elf.
func checkSymbolRelocations(file *elf.File, dynamic map[elf.DynTag][]uint64, symbols, maxBytes uint64) error {
	relaSize, relSize := uint64(binary.Size(elf.Rela64{})), uint64(binary.Size(elf.Rel64{}))
	pltEntrySize := relaSize
	if kinds := dynamic[elf.DT_PLTREL]; len(kinds) != 0 {
		switch {
		case len(kinds) == 1 && kinds[0] == uint64(elf.DT_RELA):
		case len(kinds) == 1 && kinds[0] == uint64(elf.DT_REL):
			pltEntrySize = relSize
		default:
			return fmt.Errorf("invalid DT_PLTREL")
		}
	}
	for _, table := range []struct {
		address, size elf.DynTag
		entrySize     uint64
	}{
		{elf.DT_RELA, elf.DT_RELASZ, relaSize},
		{elf.DT_REL, elf.DT_RELSZ, relSize},
		{elf.DT_JMPREL, elf.DT_PLTRELSZ, pltEntrySize},
	} {
		addresses, sizes := dynamic[table.address], dynamic[table.size]
		if len(addresses) == 0 && (len(sizes) == 0 || len(sizes) == 1 && sizes[0] == 0) {
			continue
		}
		if len(addresses) != 1 || len(sizes) != 1 || sizes[0] > maxBytes || sizes[0]%table.entrySize != 0 {
			return fmt.Errorf("invalid %s extent", table.address)
		}
		if sizes[0] == 0 {
			continue
		}

		var data []byte
		for _, load := range file.Progs {
			if load.Type != elf.PT_LOAD || addresses[0] < load.Vaddr {
				continue
			}
			offset := addresses[0] - load.Vaddr
			if offset <= load.Filesz && sizes[0] <= load.Filesz-offset {
				data = make([]byte, sizes[0])
				if _, err := load.ReadAt(data, int64(offset)); err != nil {
					return fmt.Errorf("read %s: %w", table.address, err)
				}
				break
			}
		}
		if data == nil {
			return fmt.Errorf("%s lies outside file-backed load segments", table.address)
		}
		for len(data) > 0 {
			symbol := elf.R_SYM64(file.ByteOrder.Uint64(data[8:]))
			if symbol != 0 && uint64(symbol) >= symbols {
				return fmt.Errorf("%s refers to symbol index %d outside the dynamic symbol table", table.address, symbol)
			}
			data = data[table.entrySize:]
		}
	}
	return nil
}

func loaderSection(file *elf.File, section *elf.Section, fileSize uint64) bool {
	if section.Flags&elf.SHF_COMPRESSED != 0 || section.Offset > fileSize || section.Size > fileSize-section.Offset {
		return false
	}
	for _, load := range file.Progs {
		if load.Type != elf.PT_LOAD || section.Addr < load.Vaddr || section.Offset < load.Off {
			continue
		}
		offset := section.Offset - load.Off
		if section.Addr-load.Vaddr == offset && offset <= load.Filesz && section.Size <= load.Filesz-offset {
			return true
		}
	}
	return false
}

func mappedByNote(file *elf.File, section *elf.Section) bool {
	for _, prog := range file.Progs {
		if prog.Type != elf.PT_NOTE && prog.Type != elf.PT_GNU_PROPERTY || section.Offset < prog.Off {
			continue
		}
		offset := section.Offset - prog.Off
		if offset <= prog.Filesz && section.FileSize <= prog.Filesz-offset {
			return true
		}
	}
	return false
}

// ADR-020, Baselines. debug/elf locates the note; the GNU property format
// uses ELF64-aligned records inside the note descriptor.
func (i *inspector) isa(name string, reader io.Reader, size uint64, file *elf.File, alignment uint64) {
	const maxELFNotes = 1 << 20
	if size > maxELFNotes {
		i.reject("ELF ISA note", name, "note data exceeds inspection limit. Remove excessive ELF notes")
		return
	}
	data, err := io.ReadAll(io.LimitReader(reader, int64(size)+1))
	if err == nil && uint64(len(data)) != size {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = checkISANotes(data, file, alignment)
	}
	if err != nil {
		i.reject("ELF ISA note", name, "%v. Rebuild for x86-64-v1", err)
	}
}

func checkISANotes(data []byte, file *elf.File, alignment uint64) error {
	const ntGNUProperty = 5
	order := file.ByteOrder
	if alignment != 8 {
		alignment = 4
	}
	padded := func(size uint64) uint64 { return (size + alignment - 1) &^ (alignment - 1) }
	for len(data) != 0 {
		if len(data) < 12 {
			return io.ErrUnexpectedEOF
		}
		namesz, descsz := uint64(order.Uint32(data[:4])), uint64(order.Uint32(data[4:8]))
		descStart := padded(12 + namesz)
		end := descStart + padded(descsz)
		if end > uint64(len(data)) {
			return io.ErrUnexpectedEOF
		}
		if order.Uint32(data[8:12]) == ntGNUProperty && bytes.Equal(data[12:12+namesz], []byte("GNU\x00")) {
			desc := data[descStart : descStart+descsz]
			for len(desc) > 0 {
				if len(desc) < 8 {
					return io.ErrUnexpectedEOF
				}
				kind, size := order.Uint32(desc[:4]), uint64(order.Uint32(desc[4:8]))
				next := 8 + (size+7)&^7
				if next > uint64(len(desc)) {
					return io.ErrUnexpectedEOF
				}
				const (
					isaNeeded = 0xc0008002
					isaUsed   = 0xc0010002
					isaV1     = 1
				)
				if kind == isaNeeded || kind == isaUsed {
					if size != 4 {
						return fmt.Errorf("malformed x86 ISA property %#x", kind)
					}
					if bits := order.Uint32(desc[8:12]); bits&^isaV1 != 0 {
						return fmt.Errorf("x86 ISA property %#x exceeds v1 (mask %#x)", kind, bits)
					}
				}
				desc = desc[next:]
			}
		}
		data = data[end:]
	}
	return nil
}

const (
	// elf.NewFile copies the name of every section out of the section name
	// table, once per header, so headers that name the same long string
	// multiply it. These limits bound the headers and the names it copies.
	maxELFSections     = 1 << 20
	maxSectionNameSize = 16 << 20
	// sectionOverhead approximates the memory elf.NewFile holds per header.
	sectionOverhead = 256
)

// checkSectionHeaders bounds what elf.NewFile allocates for the section headers
// and their names, and charges it to the inspection budget. It runs first so
// that no object makes elf.NewFile allocate more than the limits below, which
// is at most 16 MiB of names. Malformed headers that elf.NewFile rejects
// without allocating names are left for it to report. The headers and names it
// has read are returned, so that elf.NewFile reads them from memory rather than
// being charged for them again.
func checkSectionHeaders(r io.ReaderAt, fileSize int64, spend func(int) error) ([]loadedRange, error) {
	var header [64]byte
	n := min(int64(len(header)), fileSize)
	if _, err := r.ReadAt(header[:n], 0); err != nil {
		return nil, nil
	}
	var order binary.ByteOrder
	switch elf.Data(header[elf.EI_DATA]) {
	case elf.ELFDATA2LSB:
		order = binary.LittleEndian
	case elf.ELFDATA2MSB:
		order = binary.BigEndian
	default:
		return nil, nil
	}

	// Offsets of the fields in the ELF header and in a section header.
	var shoff int64
	var shentsize, shnum, shstrndx int
	var layout sectionLayout
	switch elf.Class(header[elf.EI_CLASS]) {
	case elf.ELFCLASS64:
		if n < 64 {
			return nil, nil
		}
		shoff = int64(order.Uint64(header[40:]))
		shentsize, shnum, shstrndx = int(order.Uint16(header[58:])), int(order.Uint16(header[60:])), int(order.Uint16(header[62:]))
		layout = sectionLayout{order: order, wide: true, size: 64}
	case elf.ELFCLASS32:
		if n < 52 {
			return nil, nil
		}
		shoff = int64(order.Uint32(header[32:]))
		shentsize, shnum, shstrndx = int(order.Uint16(header[46:])), int(order.Uint16(header[48:])), int(order.Uint16(header[50:]))
		layout = sectionLayout{order: order, size: 40}
	default:
		return nil, nil
	}
	if shoff <= 0 || shoff > fileSize {
		return nil, nil
	}

	// A table of SHN_LORESERVE or more headers keeps its count in the size of
	// the first header.
	if shnum == 0 {
		first := make([]byte, layout.size)
		if _, err := r.ReadAt(first, shoff); err != nil {
			return nil, nil
		}
		section := layout.parse(first)
		if section.kind != uint32(elf.SHT_NULL) || section.size < uint64(elf.SHN_LORESERVE) {
			return nil, nil
		}
		if section.size > maxELFSections {
			return nil, fmt.Errorf("%d section headers exceed the limit of %d", section.size, maxELFSections)
		}
		shnum = int(section.size)
		if shstrndx == int(elf.SHN_XINDEX) {
			shstrndx = int(section.link)
		}
	}
	if shnum > maxELFSections {
		return nil, fmt.Errorf("%d section headers exceed the limit of %d", shnum, maxELFSections)
	}
	if shnum == 0 || shentsize < layout.size || shstrndx <= 0 || shstrndx >= shnum {
		return nil, nil
	}
	if uint64(shnum)*uint64(shentsize) > uint64(fileSize-shoff) {
		return nil, nil
	}
	if err := spend(shnum * sectionOverhead); err != nil {
		return nil, err
	}

	table := make([]byte, shnum*shentsize)
	budget := elfReadBudget{reader: r, spend: spend}
	if _, err := budget.ReadAt(table, shoff); err != nil {
		return nil, budgetError(err)
	}
	names := layout.parse(table[shstrndx*shentsize:])
	if names.kind != uint32(elf.SHT_STRTAB) || names.offset > uint64(fileSize) || names.size > uint64(fileSize)-names.offset {
		return nil, nil
	}
	if names.flags&uint64(elf.SHF_COMPRESSED) != 0 {
		return nil, errors.New("the section name table is compressed")
	}
	strtab := make([]byte, names.size)
	if _, err := budget.ReadAt(strtab, int64(names.offset)); err != nil {
		return nil, budgetError(err)
	}
	loaded := []loadedRange{{shoff, table}, {int64(names.offset), strtab}}

	// Each name is scanned until the running total passes the limit, so the
	// scanning is bounded as well as the copies.
	total := 0
	for i := range shnum {
		start := int(min(uint64(order.Uint32(table[i*shentsize:])), uint64(len(strtab))))
		length := len(strtab) - start
		if end := bytes.IndexByte(strtab[start:], 0); end >= 0 {
			length = end
		}
		total += length
		if total > maxSectionNameSize {
			return nil, fmt.Errorf("section names total more than %d bytes", maxSectionNameSize)
		}
	}
	return loaded, spend(total)
}

// sectionLayout reads a section header of either ELF class.
type sectionLayout struct {
	order binary.ByteOrder
	wide  bool
	size  int
}

type sectionFields struct {
	kind, link   uint32
	flags        uint64
	offset, size uint64
}

func (l sectionLayout) parse(raw []byte) sectionFields {
	if l.wide {
		return sectionFields{
			kind: l.order.Uint32(raw[4:]), flags: l.order.Uint64(raw[8:]),
			offset: l.order.Uint64(raw[24:]), size: l.order.Uint64(raw[32:]), link: l.order.Uint32(raw[40:]),
		}
	}
	return sectionFields{
		kind: l.order.Uint32(raw[4:]), flags: uint64(l.order.Uint32(raw[8:])),
		offset: uint64(l.order.Uint32(raw[16:])), size: uint64(l.order.Uint32(raw[20:])), link: l.order.Uint32(raw[24:]),
	}
}

// budgetError returns err when it is the exhaustion of the inspection budget.
// Other read failures are left for elf.NewFile to report.
func budgetError(err error) error {
	if errors.Is(err, errELFBudget) {
		return err
	}
	return nil
}
