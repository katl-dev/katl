package systemextensionbundle

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"io"
)

// debug/elf reads section headers. Reject objects whose loader-visible
// dynamic tables would instead come from a different part of the file.
func checkDynamicSections(file *elf.File, dynamic *elf.Prog, fileSize uint64, versionWork *uint64) error {
	const maxELFMetadata = 8 << 20
	selected := make(map[elf.SectionType]*elf.Section)
	for _, section := range file.Sections {
		switch section.Type {
		case elf.SHT_DYNAMIC, elf.SHT_DYNSYM, elf.SHT_GNU_VERSYM, elf.SHT_GNU_VERNEED, elf.SHT_GNU_VERDEF:
		default:
			continue
		}
		if selected[section.Type] != nil {
			return fmt.Errorf("duplicate %s", section.Type)
		}
		selected[section.Type] = section
		if section.Size > maxELFMetadata || !loaderSection(file, section, fileSize) {
			return fmt.Errorf("invalid extent for %s", section.Type)
		}
	}
	table := selected[elf.SHT_DYNAMIC]
	if table == nil || table.Offset != dynamic.Off || table.Addr != dynamic.Vaddr || table.Size != dynamic.Filesz {
		return fmt.Errorf("SHT_DYNAMIC disagrees with PT_DYNAMIC")
	}
	const maxDynamicTable = 128 << 10
	if table.Size > maxDynamicTable {
		return fmt.Errorf("dynamic table exceeds %d bytes", maxDynamicTable)
	}
	if int(table.Link) >= len(file.Sections) {
		return fmt.Errorf("invalid dynamic string table link")
	}
	strings := file.Sections[table.Link]
	if strings.Type != elf.SHT_STRTAB || strings.Size > maxELFMetadata || !loaderSection(file, strings, fileSize) {
		return fmt.Errorf("invalid dynamic string table")
	}

	// DynString and DynValue read the whole section. The loader stops at
	// DT_NULL, so reject live entries past that terminator.
	raw, err := table.Data()
	dynamicEntrySize := binary.Size(elf.Dyn64{})
	if err != nil || len(raw)%dynamicEntrySize != 0 {
		return fmt.Errorf("invalid dynamic table entries")
	}
	terminated := false
	for len(raw) > 0 {
		entry := raw[:dynamicEntrySize]
		raw = raw[dynamicEntrySize:]
		if file.ByteOrder.Uint64(entry[:8]) == uint64(elf.DT_NULL) {
			terminated = true
		} else if terminated {
			return fmt.Errorf("dynamic entry after DT_NULL")
		}
	}
	if !terminated {
		return fmt.Errorf("missing DT_NULL")
	}
	for _, binding := range []struct {
		tag     elf.DynTag
		section *elf.Section
	}{
		{elf.DT_STRTAB, strings},
		{elf.DT_SYMTAB, selected[elf.SHT_DYNSYM]},
		{elf.DT_VERSYM, selected[elf.SHT_GNU_VERSYM]},
		{elf.DT_VERNEED, selected[elf.SHT_GNU_VERNEED]},
		{elf.DT_VERDEF, selected[elf.SHT_GNU_VERDEF]},
	} {
		values, err := file.DynValue(binding.tag)
		if err != nil || binding.section == nil && len(values) != 0 ||
			binding.section != nil && (len(values) != 1 || values[0] != binding.section.Addr) {
			return fmt.Errorf("%s disagrees with its section", binding.tag)
		}
	}
	if sizes, _ := file.DynValue(elf.DT_STRSZ); len(sizes) != 1 || sizes[0] != strings.Size {
		return fmt.Errorf("DT_STRSZ disagrees with its section")
	}
	symbolCount := uint64(0)
	if symbols := selected[elf.SHT_DYNSYM]; symbols != nil {
		const symbolSize = elf.Sym64Size
		if symbols.Link != table.Link || symbols.Size < symbolSize || symbols.Size%symbolSize != 0 {
			return fmt.Errorf("invalid dynamic symbol table")
		}
		if sizes, _ := file.DynValue(elf.DT_SYMENT); len(sizes) != 1 || sizes[0] != symbolSize {
			return fmt.Errorf("DT_SYMENT disagrees with the dynamic symbol table")
		}
		symbolCount = symbols.Size / symbolSize
	}
	if err := checkSymbolRelocations(file, symbolCount, maxELFMetadata); err != nil {
		return err
	}
	versions := selected[elf.SHT_GNU_VERSYM]
	if versions != nil && versions.Size != 2*symbolCount {
		return fmt.Errorf("version indexes do not cover the dynamic symbol table")
	}
	var versionRecords uint64
	for _, spec := range []struct {
		section                                     *elf.Section
		countTag                                    elf.DynTag
		headerSize, auxSize, countOffset, auxOffset int
	}{
		{selected[elf.SHT_GNU_VERNEED], elf.DT_VERNEEDNUM, 16, 16, 2, 8},
		{selected[elf.SHT_GNU_VERDEF], elf.DT_VERDEFNUM, 20, 8, 6, 12},
	} {
		if spec.section == nil {
			continue
		}
		if versions == nil || spec.section.Link != table.Link {
			return fmt.Errorf("%s is missing its version indexes or dynamic string table", spec.section.Type)
		}
		counts, _ := file.DynValue(spec.countTag)
		if len(counts) != 1 || counts[0] != uint64(spec.section.Info) {
			return fmt.Errorf("%s disagrees with its section", spec.countTag)
		}
		data, err := spec.section.Data()
		if err != nil {
			return err
		}
		order := file.ByteOrder
		// Verify that version and auxiliary lists make progress without
		// overlap. debug/elf follows these offsets to derive symbol versions.
		for record := uint64(0); record < counts[0]; record++ {
			if len(data) < spec.headerSize {
				return fmt.Errorf("truncated %s", spec.section.Type)
			}
			count := int(order.Uint16(data[spec.countOffset:]))
			aux := int(order.Uint32(data[spec.auxOffset:]))
			next := int(order.Uint32(data[spec.headerSize-4:]))
			end := len(data)
			if next != 0 {
				end = next
			}
			if end > len(data) || (next == 0) != (record+1 == counts[0]) ||
				count == 0 || aux < spec.headerSize || aux > end-spec.auxSize {
				return fmt.Errorf("invalid record in %s", spec.section.Type)
			}
			versionRecords += uint64(count) + 1
			for index := 0; index < count; index++ {
				if aux > end-spec.auxSize {
					return fmt.Errorf("truncated auxiliary record in %s", spec.section.Type)
				}
				stride := int(order.Uint32(data[aux+spec.auxSize-4:]))
				if index+1 == count && stride != 0 || index+1 < count && stride < spec.auxSize {
					return fmt.Errorf("invalid auxiliary record in %s", spec.section.Type)
				}
				aux += stride
			}
			data = data[end:]
		}
	}
	// debug/elf linearly searches the version records for each symbol. Limit
	// that work across the whole bundle, including hard-linked copies.
	cost := symbolCount * versionRecords
	if cost > *versionWork {
		return fmt.Errorf("bundle ELF symbol version lookup budget exhausted")
	}
	*versionWork -= cost
	return nil
}

// Relocations use indexes from PT_LOAD data, even if a forged section table
// hides the matching symbol and version entries from debug/elf.
func checkSymbolRelocations(file *elf.File, symbols, maxBytes uint64) error {
	relaSize, relSize := uint64(binary.Size(elf.Rela64{})), uint64(binary.Size(elf.Rel64{}))
	pltEntrySize := relaSize
	if kinds, _ := file.DynValue(elf.DT_PLTREL); len(kinds) != 0 {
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
		addresses, _ := file.DynValue(table.address)
		sizes, _ := file.DynValue(table.size)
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
