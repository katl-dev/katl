package systemextensionbundle

import (
	"debug/elf"
	"errors"
	"io"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/glibcabi"
)

type elfObject struct {
	shared bool
	needed []string
}

func (i *inspector) readELF(image *extensionimage.Image, entry extensionimage.Entry) *elfObject {
	reader, err := image.Open(entry)
	if err != nil {
		i.reject("ELF read", entry.Path, "%v. Rebuild the image", err)
		return nil
	}
	var magic [4]byte
	if _, err := io.ReadFull(reader, magic[:]); err != nil {
		if entry.Size >= uint64(len(magic)) {
			i.reject("ELF read", entry.Path, "%v. Rebuild the image", err)
		}
		return nil
	}
	if string(magic[:]) != elf.ELFMAG {
		return nil
	}
	return i.elf(entry.Path, reader)
}

func (i *inspector) elf(name string, reader *io.SectionReader) *elfObject {
	file, err := elf.NewFile(elfReadBudget{reader, &i.elfReads})
	if err != nil {
		i.reject("ELF format", name, "%v. Rebuild the ELF object", err)
		return nil
	}
	// ADR-020, Baselines.
	if file.Machine != elf.EM_X86_64 || file.Class != elf.ELFCLASS64 || file.Data != elf.ELFDATA2LSB {
		i.reject("ELF architecture", name, "expected little-endian x86-64 ELF. Rebuild for x86-64-v1")
		return nil
	}

	var interp, dynamic *elf.Prog
	loads := 0
	for _, program := range file.Progs {
		size := uint64(reader.Size())
		if program.Off > size || program.Filesz > size-program.Off {
			i.reject("ELF segment", name, "%s exceeds the file. Relink the object", program.Type)
			return nil
		}
		switch program.Type {
		case elf.PT_LOAD:
			loads++
		case elf.PT_INTERP:
			if interp != nil {
				i.reject("ELF interpreter", name, "multiple PT_INTERP segments. Relink with %s", glibcabi.Interpreter)
			}
			interp = program
			var data [len(glibcabi.Interpreter) + 1]byte
			if program.Filesz != uint64(len(data)) {
				i.reject("ELF interpreter", name, "expected %s. Relink with the baseline interpreter", glibcabi.Interpreter)
			} else if _, err := io.ReadFull(program.Open(), data[:]); err != nil || string(data[:]) != glibcabi.Interpreter+"\x00" {
				i.reject("ELF interpreter", name, "unexpected PT_INTERP %q. Relink with %s", data, glibcabi.Interpreter)
			}
		case elf.PT_DYNAMIC:
			if dynamic != nil {
				i.reject("ELF dynamic metadata", name, "multiple PT_DYNAMIC segments. Relink the object")
			}
			dynamic = program
		case elf.PT_GNU_PROPERTY, elf.PT_NOTE:
			i.isa(name, program.Open(), program.Filesz, file, program.Align)
		}
	}
	if loads == 0 || file.Type != elf.ET_DYN && file.Type != elf.ET_EXEC {
		i.reject("ELF type", name, "expected a loadable executable or shared object. Install a linked ELF object")
		return nil
	}
	for _, section := range file.Sections {
		if section.Type == elf.SHT_NOTE && !mappedByNote(file, section) {
			i.isa(name, section.Open(), section.Size, file, section.Addralign)
		}
	}

	object := &elfObject{}
	if dynamic == nil {
		if interp != nil || file.Type != elf.ET_EXEC || file.SectionByType(elf.SHT_DYNAMIC) != nil {
			i.reject("ELF dynamic metadata", name, "missing PT_DYNAMIC. Relink the object")
		}
		return object
	}
	if err := checkDynamicSections(file, dynamic, uint64(reader.Size()), &i.elfVersions); err != nil {
		i.reject("ELF dynamic metadata", name, "%v. Relink with intact, uncompressed dynamic tables", err)
		return nil
	}

	// ADR-020, Library closure. Only the object's own RUNPATH is in scope.
	needed := i.dynamicStrings(name, file, elf.DT_NEEDED)
	sonames := i.dynamicStrings(name, file, elf.DT_SONAME)
	runpaths := i.dynamicStrings(name, file, elf.DT_RUNPATH)
	rpaths := i.dynamicStrings(name, file, elf.DT_RPATH)
	if len(rpaths) != 0 {
		i.reject("ELF RPATH", name, "DT_RPATH is forbidden. Relink with DT_RUNPATH")
	}
	for _, tag := range []elf.DynTag{elf.DT_AUDIT, elf.DT_DEPAUDIT, elf.DT_FILTER, elf.DT_AUXILIARY} {
		if values, _ := file.DynValue(tag); len(values) != 0 {
			i.reject("ELF library closure", name, "%s introduces dependencies outside DT_NEEDED. Remove the tag", tag)
		}
	}
	flags, _ := file.DynValue(elf.DT_FLAGS_1)
	pie := slices.ContainsFunc(flags, func(flags uint64) bool { return flags&uint64(elf.DF_1_PIE) != 0 })
	staticPIE := interp == nil && pie && len(needed) == 0
	object.shared = file.Type == elf.ET_DYN && interp == nil && !pie
	object.needed = needed
	if interp == nil && !object.shared && !staticPIE {
		i.reject("ELF interpreter", name, "dynamic executable has no PT_INTERP. Relink with %s", glibcabi.Interpreter)
	}
	if staticPIE {
		if len(runpaths) != 0 {
			i.reject("ELF RUNPATH", name, "a static executable carries no RUNPATH. Remove it")
		}
	} else if len(runpaths) != 1 || !runpathMatches(runpaths[0], path.Dir(name), i.libraryDir) {
		i.reject("ELF RUNPATH", name, "expected one $ORIGIN-relative path to %s, found %q. Relink with that RUNPATH", i.libraryDir, runpaths)
	}
	if object.shared && path.Dir(name) != i.libraryDir {
		i.reject("bundled library layout", name, "shared objects must live flat in %s. Move the library there", i.libraryDir)
	}
	if len(sonames) > 1 {
		i.reject("bundled SONAME", name, "multiple DT_SONAME values. Relink with one SONAME")
	}
	for _, soname := range sonames {
		if i.baseline.HasSONAME(soname) {
			i.reject("bundled SONAME", name, "%s is provided by the baseline. Link to the host copy", soname)
		}
	}
	if file.SectionByType(elf.SHT_DYNSYM) == nil && !staticPIE {
		i.reject("ELF symbols", name, "dynamic object has no symbol table. Relink the object")
	} else {
		i.undefinedSymbols(name, file, needed)
	}
	return object
}

// Expanded file bytes are counted once per inode by the image reader. The
// inspector also bounds metadata reads across repeated ELF aliases and paths.
type elfReadBudget struct {
	reader    io.ReaderAt
	remaining *int64
}

func (b elfReadBudget) ReadAt(data []byte, off int64) (int, error) {
	if int64(len(data)) > *b.remaining {
		return 0, errors.New("bundle ELF metadata read budget exhausted")
	}
	*b.remaining -= int64(len(data))
	return b.reader.ReadAt(data, off)
}

func (i *inspector) dynamicStrings(name string, file *elf.File, tag elf.DynTag) []string {
	values, err := file.DynString(tag)
	raw, _ := file.DynValue(tag)
	if err != nil || len(raw) != len(values) {
		i.reject("ELF dynamic metadata", name, "cannot read %s strings. Relink with valid dynamic strings", tag)
	}
	return values
}

func runpathMatches(runpath, origin, libraryDir string) bool {
	relative, err := filepath.Rel(origin, libraryDir)
	if err != nil {
		return false
	}
	for _, variable := range []string{"$ORIGIN", "${ORIGIN}"} {
		if relative == "." && (runpath == variable || runpath == variable+"/.") ||
			runpath == variable+"/"+relative {
			return true
		}
	}
	return false
}

func (i *inspector) undefinedSymbols(name string, file *elf.File, needed []string) {
	if file.SectionByType(elf.SHT_DYNSYM) == nil {
		return // Static PIE can lack a dynamic symbol table.
	}
	symbols, err := file.DynamicSymbols()
	if err != nil {
		i.reject("ELF symbols", name, "%v. Relink with valid dynamic symbols and versions", err)
		return
	}
	var versionIndexes []byte
	if versions := file.SectionByType(elf.SHT_GNU_VERSYM); versions != nil {
		versionIndexes, err = versions.Data()
		if err != nil {
			i.reject("ELF symbols", name, "%v. Relink with a valid version table", err)
			return
		}
	}
	for index, symbol := range symbols {
		if len(versionIndexes) != 0 {
			// debug/elf clears the index when no version record matches it.
			offset := 2 * (index + 1) // Skip the null symbol at index zero.
			if raw := file.ByteOrder.Uint16(versionIndexes[offset:]); raw&0x7fff > 1 && (!symbol.HasVersion || symbol.Version == "") {
				i.reject("ELF symbols", name, "%s refers to nonexistent version index %d. Relink with a complete version table", symbol.Name, raw&0x7fff)
				continue
			}
		}
		// Executable copy relocations appear defined but still bind to a
		// versioned library symbol. A provider is enough to check both cases.
		if symbol.Library == "" {
			if symbol.Section == elf.SHN_UNDEF && symbol.VersionIndex.Index() > 1 {
				i.reject("ELF symbols", name, "%s has a version without a supplying library. Relink the object", symbol.Name)
			}
			continue
		}
		if !slices.Contains(needed, symbol.Library) {
			i.reject("ELF library closure", name, "%s refers to %s without DT_NEEDED. Link the defining library explicitly", symbol.Name, symbol.Library)
		}
		if i.baseline.HasSONAME(symbol.Library) && !i.baseline.MatchesImport(symbol) {
			i.reject("glibc baseline symbol", name, "%s@%s from %s is outside the baseline. Relink against the KatlOS SDK", symbol.Name, symbol.Version, symbol.Library)
		}
	}
}

func (i *inspector) closure(plugins []string) {
	// Every object is a root, including libraries loaded through dlopen.
	// Checking each outgoing edge once covers grandchildren and cycles.
	for _, name := range slices.Sorted(maps.Keys(i.objects)) {
		for _, dependency := range i.objects[name].needed {
			if dependency == "" || dependency == "." || dependency == ".." || strings.ContainsAny(dependency, "/$") {
				i.reject("ELF library closure", name, "dependency %q must be a plain SONAME. Relink the object", dependency)
				continue
			}
			if i.baseline.HasSONAME(dependency) {
				continue
			}
			library := i.libraryDir + "/" + dependency
			if !i.bundledLibrary(library) {
				i.reject("ELF library closure", name, "%q is unavailable. Bundle it at %q and relink", dependency, library)
			}
		}
	}
	for _, plugin := range plugins {
		if path.Dir(plugin) != i.libraryDir || path.Clean(plugin) != plugin || !i.bundledLibrary(plugin) {
			i.reject("ELF plugin", plugin, "declared plugin does not resolve to a bundled shared object. Install it flat under %s", i.libraryDir)
		}
	}
}

func (i *inspector) bundledLibrary(name string) bool {
	resolved, ok := resolvePrivateLink(name, path.Dir(i.libraryDir), i.sysext)
	return ok && path.Dir(resolved) == i.libraryDir && i.objects[resolved] != nil && i.objects[resolved].shared
}
