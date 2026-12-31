// Package elftest builds the x86-64 ELF objects that tests of load checks read.
package elftest

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
)

// Object describes the parts of an ELF object the dynamic loader reads.
type Object struct {
	Interpreter string
	Needed      []string
	// Defines are exported as Name@Version.
	Defines []Symbol
	// Imports are undefined symbols that carry a version of one of Needed.
	Imports []Symbol
}

// Symbol is a versioned symbol. Library names the object an import comes from.
type Symbol struct {
	Library, Name, Version string
	Weak                   bool
}

// Build returns the object without any host compiler.
func Build(object Object) []byte {
	le := binary.LittleEndian
	var stringsTable, dynsym, versym, verdef, verneed, dynamic bytes.Buffer
	write := func(buffer *bytes.Buffer, value any) {
		if err := binary.Write(buffer, le, value); err != nil {
			panic(err)
		}
	}
	stringsTable.WriteByte(0)
	str := func(value string) uint32 {
		offset := uint32(stringsTable.Len())
		stringsTable.WriteString(value)
		stringsTable.WriteByte(0)
		return offset
	}

	for _, soname := range object.Needed {
		write(&dynamic, elf.Dyn64{Tag: int64(elf.DT_NEEDED), Val: uint64(str(soname))})
	}
	write(&dynamic, elf.Dyn64{})

	write(&dynsym, elf.Sym64{})
	write(&versym, uint16(0))
	// Version indexes 0 and 1 are reserved.
	index := uint16(2)

	var defined []string
	definedIndex := map[string]uint16{}
	for _, symbol := range object.Defines {
		if _, ok := definedIndex[symbol.Version]; !ok {
			definedIndex[symbol.Version] = index
			defined = append(defined, symbol.Version)
			index++
		}
	}
	for i, version := range defined {
		// Elf64_Verdef and its one Elf64_Verdaux name.
		next := uint32(28)
		if i == len(defined)-1 {
			next = 0
		}
		write(&verdef, [4]uint16{1, 0, definedIndex[version], 1})
		write(&verdef, [5]uint32{0, 20, next, str(version), 0})
	}

	neededIndex := map[Symbol]uint16{}
	var libraries []string
	versions := map[string][]string{}
	for _, symbol := range object.Imports {
		key := Symbol{Library: symbol.Library, Version: symbol.Version}
		if _, ok := neededIndex[key]; ok {
			continue
		}
		neededIndex[key] = index
		index++
		if versions[symbol.Library] == nil {
			libraries = append(libraries, symbol.Library)
		}
		versions[symbol.Library] = append(versions[symbol.Library], symbol.Version)
	}
	for i, library := range libraries {
		count := uint16(len(versions[library]))
		next := 16 + 16*uint32(count)
		if i == len(libraries)-1 {
			next = 0
		}
		write(&verneed, [2]uint16{1, count})
		write(&verneed, [3]uint32{str(library), 16, next})
		for j, version := range versions[library] {
			following := uint32(16)
			if j == int(count)-1 {
				following = 0
			}
			write(&verneed, uint32(0))
			write(&verneed, [2]uint16{0, neededIndex[Symbol{Library: library, Version: version}]})
			write(&verneed, [2]uint32{str(version), following})
		}
	}

	add := func(symbol Symbol, section, version uint16) {
		binding := elf.STB_GLOBAL
		if symbol.Weak {
			binding = elf.STB_WEAK
		}
		write(&dynsym, elf.Sym64{Name: str(symbol.Name), Info: elf.ST_INFO(binding, elf.STT_FUNC), Shndx: section})
		write(&versym, version)
	}
	for _, symbol := range object.Defines {
		add(symbol, 1, definedIndex[symbol.Version])
	}
	for _, symbol := range object.Imports {
		add(symbol, uint16(elf.SHN_UNDEF), neededIndex[Symbol{Library: symbol.Library, Version: symbol.Version}])
	}

	sections := []struct {
		kind elf.SectionType
		data []byte
		link uint32
	}{
		{elf.SHT_NULL, nil, 0},
		{elf.SHT_PROGBITS, make([]byte, 16), 0},
		{elf.SHT_STRTAB, stringsTable.Bytes(), 0},
		{elf.SHT_DYNSYM, dynsym.Bytes(), 2},
		{elf.SHT_GNU_VERSYM, versym.Bytes(), 3},
		{elf.SHT_GNU_VERDEF, verdef.Bytes(), 2},
		{elf.SHT_GNU_VERNEED, verneed.Bytes(), 2},
		{elf.SHT_DYNAMIC, dynamic.Bytes(), 2},
	}

	programs := 0
	if object.Interpreter != "" {
		programs = 1
	}
	const headerSize, programSize = 64, 56
	body := make([]byte, headerSize+programSize*programs)
	align := func() {
		for len(body)%8 != 0 {
			body = append(body, 0)
		}
	}
	headers := make([]elf.Section64, len(sections))
	for i, section := range sections {
		align()
		headers[i] = elf.Section64{
			Type: uint32(section.kind), Off: uint64(len(body)), Size: uint64(len(section.data)),
			Link: section.link, Addralign: 1,
		}
		body = append(body, section.data...)
	}
	var program bytes.Buffer
	if programs == 1 {
		interpreter := append([]byte(object.Interpreter), 0)
		write(&program, elf.Prog64{
			Type: uint32(elf.PT_INTERP), Off: uint64(len(body)),
			Filesz: uint64(len(interpreter)), Memsz: uint64(len(interpreter)),
		})
		body = append(body, interpreter...)
	}
	align()

	sectionOffset := len(body)
	var sectionTable bytes.Buffer
	for _, header := range headers {
		write(&sectionTable, header)
	}
	body = append(body, sectionTable.Bytes()...)

	header := elf.Header64{
		Type: uint16(elf.ET_DYN), Machine: uint16(elf.EM_X86_64), Version: uint32(elf.EV_CURRENT),
		Shoff: uint64(sectionOffset), Ehsize: headerSize, Phentsize: programSize, Phnum: uint16(programs),
		Shentsize: 64, Shnum: uint16(len(sections)),
	}
	if programs == 1 {
		header.Phoff = headerSize
	}
	copy(header.Ident[:], elf.ELFMAG)
	header.Ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	header.Ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	header.Ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	var head bytes.Buffer
	write(&head, header)
	copy(body, head.Bytes())
	copy(body[headerSize:], program.Bytes())
	return body
}
