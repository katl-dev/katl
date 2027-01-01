package systemextensionbundle

import (
	"debug/elf"
	"errors"
	"fmt"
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
	// image is the file name of the image the object comes from, and path is
	// the object's path in it.
	image, path string
	shared      bool
	needed      []string
	// defined lists the symbols the object exports. unbound lists the
	// strong undefined symbols that carry no version, which bind to whatever
	// definition the loader finds first.
	defined map[string]struct{}
	unbound []string
	// links caches the distinct libraries that needed resolves to.
	links *elfLinks
}

// elfLinks are the distinct libraries an object needs. A dynamic table may
// repeat an entry thousands of times, so searches walk these, not needed.
type elfLinks struct {
	baseline []string
	bundled  []*elfObject
	// invalid are entries that do not name a library, and missing are the
	// plain names that neither the baseline nor the bundle provides.
	invalid, missing []string
	err              error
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
	loaded, err := checkSectionHeaders(reader, reader.Size(), i.spendELF)
	if err != nil {
		i.reject("ELF section headers", name, "invalid ELF section headers: %v. Relink the object", err)
		return nil
	}
	file, err := elf.NewFile(elfReadBudget{reader, i.spendELF, loaded})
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
	tables, err := checkDynamicSections(file, dynamic, uint64(reader.Size()), i.spendELF)
	if err != nil {
		i.reject("ELF dynamic metadata", name, "%v. Relink with intact, uncompressed dynamic tables", err)
		return nil
	}

	// ADR-020, Library closure. Only the object's own RUNPATH is in scope.
	dynamicNames := make(map[elf.DynTag][]string)
	for _, tag := range []elf.DynTag{elf.DT_NEEDED, elf.DT_SONAME, elf.DT_RUNPATH, elf.DT_RPATH} {
		values, err := tables.names(tag)
		if err != nil {
			i.reject("ELF dynamic metadata", name, "cannot read strings: %v. Relink with valid dynamic strings", err)
			return nil
		}
		dynamicNames[tag] = values
	}
	needed, sonames, runpaths, rpaths := dynamicNames[elf.DT_NEEDED], dynamicNames[elf.DT_SONAME], dynamicNames[elf.DT_RUNPATH], dynamicNames[elf.DT_RPATH]
	if len(rpaths) != 0 {
		i.reject("ELF RPATH", name, "DT_RPATH is forbidden. Relink with DT_RUNPATH")
	}
	for _, tag := range []elf.DynTag{elf.DT_AUDIT, elf.DT_DEPAUDIT, elf.DT_FILTER, elf.DT_AUXILIARY} {
		if len(tables.dynamic[tag]) != 0 {
			i.reject("ELF library closure", name, "%s introduces dependencies outside DT_NEEDED. Remove the tag", tag)
		}
	}
	pie := slices.ContainsFunc(tables.dynamic[elf.DT_FLAGS_1], func(flags uint64) bool { return flags&uint64(elf.DF_1_PIE) != 0 })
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
		i.reject("ELF RUNPATH", name, "expected one $ORIGIN-relative path to %s, found %d entries %q. Relink with that RUNPATH", i.libraryDir, len(runpaths), abbreviate(strings.Join(runpaths[:min(len(runpaths), 4)], ":")))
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
		i.symbols(name, tables, needed, object)
	}
	return object
}

// Expanded file bytes are counted once per inode by the image reader. Every
// read of ELF metadata, including the section headers and the names that
// elf.NewFile copies for them, and every symbol name that the inspector keeps
// is charged to elfBudget, which bounds the total across all objects.
// Ranges in loaded were charged when they were read and are served from memory.
type elfReadBudget struct {
	reader io.ReaderAt
	spend  func(int) error
	loaded []loadedRange
}

type loadedRange struct {
	offset int64
	data   []byte
}

func (b elfReadBudget) ReadAt(data []byte, off int64) (int, error) {
	for _, r := range b.loaded {
		if off >= r.offset && off-r.offset <= int64(len(r.data)) && int64(len(data)) <= int64(len(r.data))-(off-r.offset) {
			return copy(data, r.data[off-r.offset:]), nil
		}
	}
	if err := b.spend(len(data)); err != nil {
		return 0, err
	}
	return b.reader.ReadAt(data, off)
}

var errELFBudget = errors.New("bundle ELF metadata budget exhausted")

func (i *inspector) spendELF(n int) error {
	if int64(n) > i.elfBudget {
		return errELFBudget
	}
	i.elfBudget -= int64(n)
	return nil
}

// abbreviate bounds a value that an error quotes.
func abbreviate(value string) string {
	const limit = 128
	if len(value) > limit {
		return value[:limit] + "..."
	}
	return value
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

// symbols checks the dynamic symbols of an object against the baseline and
// records the symbols that it defines or binds without a version. A name is
// copied only when it is kept or quoted, and every copy is charged to the
// inspection budget.
func (i *inspector) symbols(name string, tables *elfTables, needed []string, object *elfObject) {
	if tables.symbols == nil {
		return // Static PIE can lack a dynamic symbol table.
	}
	neededSet := make(map[string]bool, len(needed))
	for _, library := range needed {
		neededSet[library] = true
	}
	order := tables.order
	fail := func(rule, message string, args ...any) {
		i.reject(rule, name, message, args...)
	}
	unbound := make(map[string]bool)
	object.defined = make(map[string]struct{})
	// Skip the null symbol at index zero.
	for index := 1; index*elf.Sym64Size < len(tables.symbols); index++ {
		if i.exhausted(name) {
			return
		}
		raw := tables.symbols[index*elf.Sym64Size:]
		nameOffset, info, section := order.Uint32(raw), raw[4], elf.SectionIndex(order.Uint16(raw[6:]))
		symbolName, err := tables.strings.scan(uint64(nameOffset), maxELFSymbol)
		if err != nil {
			fail("ELF symbols", "symbol %d: %v. Relink with valid dynamic symbols", index, err)
			continue
		}

		// debug/elf clears the version of a symbol whose index no version
		// record declares. That index is invalid.
		var version symbolVersion
		versionIndex := uint16(0)
		if tables.versym != nil {
			versionIndex = order.Uint16(tables.versym[2*index:]) & 0x7fff
			if versionIndex > 1 {
				var ok bool
				if version, ok = tables.versions[versionIndex]; !ok {
					fail("ELF symbols", "%s refers to nonexistent version index %d. Relink with a complete version table", abbreviate(string(symbolName)), versionIndex)
					continue
				}
			}
		}

		// Executable copy relocations appear defined but still bind to a
		// versioned library symbol. A provider is enough to check both cases.
		if version.library == "" {
			switch {
			case section == elf.SHN_UNDEF && versionIndex > 1:
				fail("ELF symbols", "%s has a version without a supplying library. Relink the object", abbreviate(string(symbolName)))
			case section == elf.SHN_UNDEF:
				if elf.ST_BIND(info) != elf.STB_WEAK && len(symbolName) != 0 && !unbound[string(symbolName)] {
					symbol := string(symbolName)
					if err := i.spendELF(len(symbol)); err != nil {
						fail("ELF symbols", "%v", err)
						return
					}
					unbound[symbol] = true
					object.unbound = append(object.unbound, symbol)
				}
			case len(symbolName) != 0 && elf.ST_BIND(info) != elf.STB_LOCAL:
				if _, kept := object.defined[string(symbolName)]; !kept {
					symbol := string(symbolName)
					if err := i.spendELF(len(symbol)); err != nil {
						fail("ELF symbols", "%v", err)
						return
					}
					object.defined[symbol] = struct{}{}
				}
			}
			continue
		}
		symbol := elf.Symbol{Name: string(symbolName), Info: info, Section: section, Size: order.Uint64(raw[16:]), Version: version.version, Library: version.library}
		if err := i.spendELF(len(symbol.Name)); err != nil {
			fail("ELF symbols", "%v", err)
			return
		}
		if !neededSet[symbol.Library] {
			fail("ELF library closure", "%s refers to %s without DT_NEEDED. Link the defining library explicitly", abbreviate(symbol.Name), abbreviate(symbol.Library))
		}
		if i.baseline.HasSONAME(symbol.Library) && !i.baseline.MatchesImport(symbol) {
			fail("glibc baseline symbol", "%s@%s from %s is outside the baseline. Relink against the KatlOS SDK", abbreviate(symbol.Name), abbreviate(symbol.Version), abbreviate(symbol.Library))
		}
	}
}

// plainSONAME reports whether a dependency names a library rather than a path.
func plainSONAME(dependency string) bool {
	return dependency != "" && dependency != "." && dependency != ".." && !strings.ContainsAny(dependency, "/$")
}

func (i *inspector) closure(plugins []string) {
	// Every object is a root, including libraries loaded through dlopen.
	// Checking each outgoing edge once covers grandchildren and cycles.
	definers := i.definers()
	for _, name := range slices.Sorted(maps.Keys(i.objects)) {
		links, err := i.links(i.objects[name])
		if err != nil {
			i.reject("ELF library closure", name, "%v. Reduce the bundle's libraries", err)
			continue
		}
		for _, dependency := range links.invalid {
			i.reject("ELF library closure", name, "dependency %q must be a plain SONAME. Relink the object", abbreviate(dependency))
		}
		for _, dependency := range links.missing {
			i.reject("ELF library closure", name, "%q is unavailable. Bundle it at %q and relink", abbreviate(dependency), abbreviate(i.libraryDir+"/"+dependency))
		}
		i.bindSymbols(name, i.objects[name], definers)
	}
	for _, plugin := range plugins {
		if path.Dir(plugin) != i.libraryDir || path.Clean(plugin) != plugin || i.bundledLibrary(plugin) == nil {
			i.reject("ELF plugin", plugin, "declared plugin does not resolve to a bundled shared object. Install it flat under %s", i.libraryDir)
		}
	}
}

// bindSymbols checks the strong undefined symbols that carry no version. They
// bind to the first definition the loader finds, so ADR-020, Library closure,
// requires one in the object's own resolution set: the bundled libraries it
// needs transitively, and the baseline libraries that it or any of those needs
// when the baseline manifest lists the symbol. The set does not depend on which
// program loads the object, so a definition in an executable never resolves a
// shared object's reference.
func (i *inspector) bindSymbols(name string, object *elfObject, definers map[string][]*elfObject) {
	if len(object.unbound) == 0 {
		return
	}
	baseline := make(map[string]struct{})
	resolution := map[*elfObject]bool{object: true}
	queue := []*elfObject{object}
	for len(queue) != 0 {
		current := queue[0]
		queue = queue[1:]
		links, err := i.links(current)
		if err != nil {
			i.reject("ELF library closure", name, "%v. Reduce the bundle's libraries", err)
			return
		}
		for _, soname := range links.baseline {
			baseline[soname] = struct{}{}
		}
		for _, library := range links.bundled {
			if !resolution[library] {
				resolution[library] = true
				queue = append(queue, library)
			}
		}
	}
	sonames := slices.Sorted(maps.Keys(baseline))

	for _, symbol := range object.unbound {
		if i.exhausted(name) {
			return
		}
		if slices.ContainsFunc(definers[symbol], func(provider *elfObject) bool { return provider != object && resolution[provider] }) ||
			slices.ContainsFunc(sonames, func(soname string) bool { return i.baselineExports(soname, symbol) }) {
			continue
		}
		i.reject("ELF symbols", name, "%s", i.unresolved(object, symbol, definers[symbol]))
	}
}

// unresolved explains why a symbol does not bind and what the author can do. It
// looks beyond the object's resolution set only to name a definer.
func (i *inspector) unresolved(object *elfObject, symbol string, definers []*elfObject) string {
	quoted := abbreviate(symbol)
	var libraries []string
	for _, provider := range definers {
		if provider != object {
			libraries = append(libraries, provider.path)
		}
	}
	if len(libraries) > 0 {
		return fmt.Sprintf("%s is undefined in the object's DT_NEEDED closure. Link %s", quoted, linkChoice(libraries, "defines"))
	}
	i.exportLookups++
	if sonames := i.baseline.ExportingSONAMEs(symbol); len(sonames) > 0 {
		return fmt.Sprintf("%s is undefined in the object's DT_NEEDED closure. Link %s", quoted, linkChoice(sonames, "exports"))
	}
	if object.shared {
		var executables []string
		for _, other := range i.objects {
			if _, ok := other.defined[symbol]; ok && !other.shared {
				executables = append(executables, other.path)
			}
		}
		if len(executables) > 0 {
			slices.Sort(executables)
			noun := "the executable"
			if len(executables) > 1 {
				noun = "the executables"
			}
			return fmt.Sprintf("%s is defined only by %s %s, and a library cannot rely on the program that loads it. Move the definition to a bundled library and link it", quoted, noun, nameList(executables))
		}
	}
	return fmt.Sprintf("%s is undefined and no bundled or baseline library defines it. Link the defining library or remove the reference", quoted)
}

// linkChoice names the libraries of which an object has to link one.
func linkChoice(names []string, verb string) string {
	if len(names) == 1 {
		return fmt.Sprintf("%s, which %s it", nameList(names), verb)
	}
	return fmt.Sprintf("one of %s, each of which %s it", nameList(names), verb)
}

// nameList bounds the names that a refusal quotes.
func nameList(names []string) string {
	const limit = 3
	quoted := make([]string, 0, limit)
	for _, name := range names[:min(len(names), limit)] {
		quoted = append(quoted, abbreviate(name))
	}
	list := strings.Join(quoted, ", ")
	if more := len(names) - len(quoted); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return list
}

// baselineExports is the one lookup of a symbol in a baseline library's exports.
func (i *inspector) baselineExports(soname, symbol string) bool {
	i.exportLookups++
	return i.baseline.HasExport(soname, symbol)
}

// links resolves the libraries that an object needs, once per object, and is
// the only resolver of its DT_NEEDED entries. The result is charged to the
// inspection budget.
func (i *inspector) links(object *elfObject) (*elfLinks, error) {
	if object.links != nil {
		return object.links, object.links.err
	}
	links := &elfLinks{}
	object.links = links
	seen := make(map[string]struct{})
	libraries := make(map[*elfObject]struct{})
	for _, dependency := range object.needed {
		if _, ok := seen[dependency]; ok {
			continue
		}
		seen[dependency] = struct{}{}
		if err := i.spendELF(linkOverhead); err != nil {
			links.err = err
			return links, err
		}
		if !plainSONAME(dependency) {
			links.invalid = append(links.invalid, dependency)
		} else if i.baseline.HasSONAME(dependency) {
			links.baseline = append(links.baseline, dependency)
		} else if library := i.bundledLibrary(i.libraryDir + "/" + dependency); library == nil {
			links.missing = append(links.missing, dependency)
		} else if _, ok := libraries[library]; !ok {
			libraries[library] = struct{}{}
			links.bundled = append(links.bundled, library)
		}
	}
	return links, nil
}

// linkOverhead approximates the memory that one resolved library costs.
const linkOverhead = 16

// definers lists the shared objects that define each symbol, which are all that
// can resolve an unversioned reference. It is built once per bundle and charged
// to the inspection budget.
func (i *inspector) definers() map[string][]*elfObject {
	definers := make(map[string][]*elfObject)
	for _, name := range slices.Sorted(maps.Keys(i.objects)) {
		object := i.objects[name]
		if !object.shared {
			continue
		}
		for symbol := range object.defined {
			if err := i.spendELF(len(symbol) + linkOverhead); err != nil {
				i.reject("ELF symbols", name, "%v. Reduce the bundle's symbols", err)
				return definers
			}
			definers[symbol] = append(definers[symbol], object)
		}
	}
	return definers
}

// bundledLibrary returns the shared object that a path resolves to within the
// bundle's library directory, or nil.
func (i *inspector) bundledLibrary(name string) *elfObject {
	resolved, ok := resolvePrivateLink(name, path.Dir(i.libraryDir), i.sysext)
	if !ok || path.Dir(resolved) != i.libraryDir || i.objects[resolved] == nil || !i.objects[resolved].shared {
		return nil
	}
	return i.objects[resolved]
}
