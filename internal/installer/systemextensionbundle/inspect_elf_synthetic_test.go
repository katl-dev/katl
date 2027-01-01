package systemextensionbundle

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/targetfacts"
)

// syntheticSharedObject describes a minimal x86-64 shared object whose
// dynamic tables the test controls exactly.
type syntheticSharedObject struct {
	strtab  []byte // Dynamic string table. It starts with "\x00$ORIGIN\x00".
	needed  []uint32
	symbols []syntheticSymbol
	// relocations is the size in bytes of an empty DT_RELA table.
	relocations int
	// sectionNames is appended to the section name table, and each of extraSections
	// adds an empty section whose name starts at that offset in the table.
	sectionNames  []byte
	extraSections []uint32
}

type syntheticSymbol struct {
	name  uint32
	info  byte
	index uint16
}

// syntheticShstrtab is the section name table of a syntheticSharedObject before
// its sectionNames.
const syntheticShstrtab = "\x00.dynsym\x00.dynstr\x00.dynamic\x00.shstrtab\x00"

const (
	originOffset = 1 // Offset of "$ORIGIN" in a syntheticSharedObject string table.

	globalFunc = byte(elf.STB_GLOBAL)<<4 | byte(elf.STT_FUNC)
	weakFunc   = byte(elf.STB_WEAK)<<4 | byte(elf.STT_FUNC)
)

// newStrtab returns a string table and the offsets of the given names.
func newStrtab(names ...string) ([]byte, []uint32) {
	table := []byte("\x00$ORIGIN\x00")
	offsets := make([]uint32, len(names))
	for i, name := range names {
		offsets[i] = uint32(len(table))
		table = append(table, name+"\x00"...)
	}
	return table, offsets
}

func (o syntheticSharedObject) build() []byte {
	const headerSize, programSize, sectionSize = 64, 56, 64
	sectionCount := 5 + len(o.extraSections)
	align := func(n int) int { return (n + 7) &^ 7 }
	dynsymOffset := headerSize + 2*programSize
	dynsymSize := elf.Sym64Size * (1 + len(o.symbols))
	dynstrOffset := dynsymOffset + dynsymSize
	relaOffset := align(dynstrOffset + len(o.strtab))
	dynamicOffset := align(relaOffset + o.relocations)
	entries := [][2]uint64{}
	for _, offset := range o.needed {
		entries = append(entries, [2]uint64{uint64(elf.DT_NEEDED), uint64(offset)})
	}
	entries = append(entries,
		[2]uint64{uint64(elf.DT_RUNPATH), originOffset},
		[2]uint64{uint64(elf.DT_STRTAB), uint64(dynstrOffset)},
		[2]uint64{uint64(elf.DT_SYMTAB), uint64(dynsymOffset)},
		[2]uint64{uint64(elf.DT_STRSZ), uint64(len(o.strtab))},
		[2]uint64{uint64(elf.DT_SYMENT), elf.Sym64Size},
	)
	if o.relocations != 0 {
		entries = append(entries, [2]uint64{uint64(elf.DT_RELA), uint64(relaOffset)}, [2]uint64{uint64(elf.DT_RELASZ), uint64(o.relocations)})
	}
	entries = append(entries, [2]uint64{uint64(elf.DT_NULL), 0})
	dynamicSize := 16 * len(entries)
	shstrtab := append([]byte(syntheticShstrtab), o.sectionNames...)
	shstrtabOffset := dynamicOffset + dynamicSize
	sectionsOffset := align(shstrtabOffset + len(shstrtab))
	size := sectionsOffset + sectionCount*sectionSize

	data := make([]byte, size)
	le := binary.LittleEndian
	copy(data, "\x7fELF\x02\x01\x01")
	le.PutUint16(data[16:], uint16(elf.ET_DYN))
	le.PutUint16(data[18:], uint16(elf.EM_X86_64))
	le.PutUint32(data[20:], 1)
	le.PutUint64(data[32:], headerSize)
	le.PutUint64(data[40:], uint64(sectionsOffset))
	le.PutUint16(data[52:], headerSize)
	le.PutUint16(data[54:], programSize)
	le.PutUint16(data[56:], 2)
	le.PutUint16(data[58:], sectionSize)
	le.PutUint16(data[60:], uint16(sectionCount))
	le.PutUint16(data[62:], 4)

	program := func(at int, kind elf.ProgType, offset, filesz, alignment int) {
		p := data[at:]
		le.PutUint32(p, uint32(kind))
		le.PutUint32(p[4:], uint32(elf.PF_R))
		le.PutUint64(p[8:], uint64(offset))
		le.PutUint64(p[16:], uint64(offset)) // The address equals the file offset.
		le.PutUint64(p[32:], uint64(filesz))
		le.PutUint64(p[40:], uint64(filesz))
		le.PutUint64(p[48:], uint64(alignment))
	}
	program(headerSize, elf.PT_LOAD, 0, size, 0x1000)
	program(headerSize+programSize, elf.PT_DYNAMIC, dynamicOffset, dynamicSize, 8)

	for i, symbol := range o.symbols {
		s := data[dynsymOffset+elf.Sym64Size*(i+1):]
		le.PutUint32(s, symbol.name)
		s[4] = symbol.info
		le.PutUint16(s[6:], symbol.index)
	}
	copy(data[dynstrOffset:], o.strtab)
	for i, entry := range entries {
		le.PutUint64(data[dynamicOffset+16*i:], entry[0])
		le.PutUint64(data[dynamicOffset+16*i+8:], entry[1])
	}
	copy(data[shstrtabOffset:], shstrtab)

	section := func(index int, name uint32, kind elf.SectionType, flags elf.SectionFlag, offset, size int, link, info uint32, entsize int) {
		s := data[sectionsOffset+index*sectionSize:]
		le.PutUint32(s, name)
		le.PutUint32(s[4:], uint32(kind))
		le.PutUint64(s[8:], uint64(flags))
		if flags&elf.SHF_ALLOC != 0 {
			le.PutUint64(s[16:], uint64(offset))
		}
		le.PutUint64(s[24:], uint64(offset))
		le.PutUint64(s[32:], uint64(size))
		le.PutUint32(s[40:], link)
		le.PutUint32(s[44:], info)
		le.PutUint64(s[48:], 8)
		le.PutUint64(s[56:], uint64(entsize))
	}
	section(1, 1, elf.SHT_DYNSYM, elf.SHF_ALLOC, dynsymOffset, dynsymSize, 2, 1, elf.Sym64Size)
	section(2, 9, elf.SHT_STRTAB, elf.SHF_ALLOC, dynstrOffset, len(o.strtab), 0, 0, 0)
	section(3, 17, elf.SHT_DYNAMIC, elf.SHF_ALLOC|elf.SHF_WRITE, dynamicOffset, dynamicSize, 2, 0, 16)
	section(4, 26, elf.SHT_STRTAB, 0, shstrtabOffset, len(shstrtab), 0, 0, 0)
	for i, name := range o.extraSections {
		section(5+i, name, elf.SHT_PROGBITS, 0, 0, 0, 0, 0, 0)
	}
	return data
}

func inspectSynthetic(t *testing.T, libraries map[string][]byte) error {
	t.Helper()
	_, err := inspectSyntheticStats(t, libraries)
	return err
}

// inspectSyntheticStats also returns the inspector, which counts its work.
func inspectSyntheticStats(t *testing.T, libraries map[string][]byte) (*inspector, error) {
	t.Helper()
	bundle, readers := inspectionBundle(inspectionImage(t, syntheticEntries(libraries)), nil, "core")
	_, check, err := inspect(bundle, readers, targetfacts.Facts{}, nil)
	return check, err
}

func syntheticEntries(libraries map[string][]byte) []tarEntry {
	entries := []tarEntry{{name: inspectSysextPath, content: inspectSysextRelease}}
	for name, content := range libraries {
		entries = append(entries, tarEntry{name: "/opt/katl/demo/lib/" + name, content: string(content)})
	}
	return entries
}

// A dynamic string table is read once, not once for each reference to it.
func TestInspectELFNamesAreNotAmplified(t *testing.T) {
	const references = 512
	table, offsets := newStrtab(strings.Repeat("A", 1<<20))
	object := syntheticSharedObject{strtab: table}
	for range references {
		object.needed = append(object.needed, offsets[0])
	}
	data := object.build()
	bundle, readers := inspectionBundle(inspectionImage(t, syntheticEntries(map[string][]byte{"lib.so": data})), nil, "core")

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := Inspect(bundle, readers, targetfacts.Facts{}, nil)
	runtime.ReadMemStats(&after)

	expectInspection(t, err, `ELF dynamic metadata at "/opt/katl/demo/lib/lib.so"`, "name exceeds")
	if strings.Count(err.Error(), "\n") > 4 {
		t.Errorf("one bad string produced %d error lines", strings.Count(err.Error(), "\n")+1)
	}
	// Reading the table once and keeping the image in memory costs a few
	// times the file's size. Copying the string for each of the references
	// costs references times that size.
	const bound = 8 << 20
	t.Logf("allocated %d bytes inspecting a %d byte object", after.TotalAlloc-before.TotalAlloc, len(data))
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > bound {
		t.Errorf("inspecting a %d byte object allocated %d bytes, want at most %d", len(data), allocated, bound)
	}
}

// Names that start at successive offsets of one long string each scan most of
// it. The bytes scanned are charged to the inspection budget, so a small object
// cannot make the inspector do unbounded work.
func TestInspectELFOverlappingNamesAreBounded(t *testing.T) {
	table, offsets := newStrtab(strings.Repeat("A", 60<<10))
	object := syntheticSharedObject{strtab: table}
	for i := range 40_000 {
		object.symbols = append(object.symbols, syntheticSymbol{name: offsets[0] + uint32(i), info: globalFunc, index: 1})
	}

	err := inspectSynthetic(t, map[string][]byte{"lib.so": object.build()})

	expectInspection(t, err, `ELF symbols at "/opt/katl/demo/lib/lib.so"`, "budget exhausted")
}

// totalAlloc reports the bytes that run allocates.
func totalAlloc(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// elf.NewFile copies a section's name once for each header that names it, so
// headers that share one long name multiply it. The inspector refuses an object
// whose names total more than a limit before elf.NewFile runs, and accepts one
// within it.
func TestInspectELFSectionNamesAreBounded(t *testing.T) {
	longName := append(bytes.Repeat([]byte("A"), 256<<10), 0)
	table, _ := newStrtab()
	for _, test := range []struct {
		name    string
		headers int
		patch   func(data []byte)
		// raw builds the object in place of a syntheticSharedObject.
		raw      func(headers int, longName []byte) []byte
		want     []string
		maxAlloc uint64
	}{
		{
			name:     "headers sharing a long name",
			headers:  4000,
			want:     []string{`ELF section headers at "/opt/katl/demo/lib/lib.so"`, "invalid ELF section headers"},
			maxAlloc: 16 << 20,
		},
		{
			name:     "names within the limit",
			headers:  60,
			maxAlloc: 40 << 20,
		},
		{
			name:     "32-bit big-endian headers sharing a long name",
			headers:  4000,
			raw:      bigEndian32Sections,
			want:     []string{`ELF section headers at "/opt/katl/demo/lib/lib.so"`, "invalid ELF section headers"},
			maxAlloc: 16 << 20,
		},
		{
			name:     "32-bit big-endian names within the limit",
			headers:  60,
			raw:      bigEndian32Sections,
			want:     []string{`ELF architecture at "/opt/katl/demo/lib/lib.so"`},
			maxAlloc: 40 << 20,
		},
		{
			name:    "extended header count beyond the limit",
			headers: 1,
			patch: func(data []byte) {
				// A table of 0xff00 or more headers records its count in
				// the size of header zero.
				sections := binary.LittleEndian.Uint64(data[40:])
				binary.LittleEndian.PutUint16(data[60:], 0)
				binary.LittleEndian.PutUint64(data[sections+32:], 1<<40)
			},
			want:     []string{`ELF section headers at "/opt/katl/demo/lib/lib.so"`, "invalid ELF section headers"},
			maxAlloc: 16 << 20,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			object := syntheticSharedObject{strtab: table, sectionNames: longName}
			for range test.headers {
				object.extraSections = append(object.extraSections, uint32(len(syntheticShstrtab)))
			}
			data := object.build()
			if test.raw != nil {
				data = test.raw(test.headers, longName)
			}
			if test.patch != nil {
				test.patch(data)
			}
			if len(data) >= 1<<20 {
				t.Fatalf("fixture is %d bytes, want under 1 MiB", len(data))
			}

			var err error
			allocated := totalAlloc(func() { err = inspectSynthetic(t, map[string][]byte{"lib.so": data}) })

			t.Logf("allocated %d bytes inspecting a %d byte object", allocated, len(data))
			if len(test.want) == 0 {
				if err != nil {
					t.Fatalf("Inspect refused section names within the limit: %v", err)
				}
			} else {
				expectInspection(t, err, test.want...)
			}
			if refused := slices.ContainsFunc(test.want, func(want string) bool { return strings.Contains(want, "ELF section headers") }); !refused && err != nil && strings.Contains(err.Error(), "ELF section headers") {
				t.Errorf("section names within the limit were refused: %v", err)
			}
			if allocated > test.maxAlloc {
				t.Errorf("inspecting a %d byte object allocated %d bytes, want at most %d", len(data), allocated, test.maxAlloc)
			}
		})
	}
}

// Every unresolved symbol is a failure, so the errors for one object are
// capped, like the other symbol errors.
func TestInspectELFUnresolvedSymbolErrorsAreBounded(t *testing.T) {
	const symbols = 30_000
	names := make([]string, symbols)
	for i := range names {
		names[i] = fmt.Sprintf("not_in_glibc_%08d", i)
	}
	table, offsets := newStrtab(append([]string{"libc.so.6"}, names...)...)
	object := syntheticSharedObject{strtab: table, needed: offsets[:1]}
	for _, offset := range offsets[1:] {
		object.symbols = append(object.symbols, syntheticSymbol{name: offset, info: globalFunc, index: 0})
	}

	libraries := map[string][]byte{"lib.so": object.build()}

	var err error
	allocated := totalAlloc(func() { err = inspectSynthetic(t, libraries) })

	expectInspection(t, err, `ELF symbols at "/opt/katl/demo/lib/lib.so"`, "not_in_glibc_00000000", "further errors are omitted")
	if lines := strings.Count(err.Error(), "\n") + 1; lines > maxObjectFailures+1 {
		t.Errorf("%d unresolved symbols produced %d error lines, want at most %d", symbols, lines, maxObjectFailures+1)
	}
	t.Logf("allocated %d bytes for %d unresolved symbols", allocated, symbols)
	// The fixture and the symbol tables cost about 14 MiB; a message for each
	// symbol costs about as much again.
	const bound = 24 << 20
	if allocated > bound {
		t.Errorf("%d unresolved symbols allocated %d bytes, want at most %d", symbols, allocated, bound)
	}
}

// Tables are bounded by the size of their object, not by a fixed limit, so
// objects with large tables such as helm, cilium and Qt are inspected.
func TestInspectELFLargeTables(t *testing.T) {
	var names []string
	for i := range 100_000 {
		names = append(names, fmt.Sprintf("%s_%08d", strings.Repeat("symbol", 15), i))
	}
	table, offsets := newStrtab(names...)
	object := syntheticSharedObject{strtab: table, relocations: 9 << 20}
	for _, offset := range offsets {
		object.symbols = append(object.symbols, syntheticSymbol{name: offset, info: globalFunc, index: 1})
	}
	if len(table) <= 8<<20 || object.relocations <= 8<<20 {
		t.Fatalf("fixture tables are %d and %d bytes, want both over 8 MiB", len(table), object.relocations)
	}
	if err := inspectSynthetic(t, map[string][]byte{"lib.so": object.build()}); err != nil {
		t.Fatalf("Inspect refused an object with large dynamic tables: %v", err)
	}
}

// ADR-020, Library closure: a strong undefined symbol without a version binds
// to the first definition the loader finds.
func TestInspectELFUnversionedSymbols(t *testing.T) {
	table, offsets := newStrtab("libc.so.6", "b.so", "c.so", "helper", "not_in_glibc", "memcpy", "a.so", "mid.so", "libm.so.6", "other")
	needs := func(needed ...uint32) syntheticSharedObject {
		return syntheticSharedObject{strtab: table, needed: needed}
	}
	provider := syntheticSharedObject{strtab: table, symbols: []syntheticSymbol{{offsets[3], globalFunc, 1}}}.build()
	for _, test := range []struct {
		name      string
		libraries map[string][]byte
		want      []string
		reject    string
	}{
		{
			name: "defined in a needed bundled library",
			libraries: map[string][]byte{
				"a.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[1]}, symbols: []syntheticSymbol{{offsets[3], globalFunc, 0}}}.build(),
				"b.so": provider,
			},
		},
		{
			name: "listed for a needed baseline library",
			libraries: map[string][]byte{
				"a.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[0]}, symbols: []syntheticSymbol{{offsets[5], globalFunc, 0}}}.build(),
			},
		},
		{
			name: "weak",
			libraries: map[string][]byte{
				"a.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[0]}, symbols: []syntheticSymbol{{offsets[4], weakFunc, 0}}}.build(),
			},
		},
		{
			name: "outside the baseline",
			libraries: map[string][]byte{
				"a.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[0]}, symbols: []syntheticSymbol{{offsets[4], globalFunc, 0}}}.build(),
			},
			want:   []string{`/opt/katl/demo/lib/a.so`, "not_in_glibc is undefined and no bundled or baseline library defines it"},
			reject: "which",
		},
		{
			name: "defined by a library the object does not need",
			libraries: map[string][]byte{
				"a.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[0]}, symbols: []syntheticSymbol{{offsets[3], globalFunc, 0}}}.build(),
				"b.so": provider,
			},
			want: []string{`/opt/katl/demo/lib/a.so`, "Link /opt/katl/demo/lib/b.so, which defines it"},
		},
		{
			name: "defined only by a baseline library the object does not need",
			libraries: map[string][]byte{
				"a.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[1]}, symbols: []syntheticSymbol{{offsets[5], globalFunc, 0}}}.build(),
				"b.so": needs().build(),
			},
			want: []string{"memcpy", `/opt/katl/demo/lib/a.so`},
		},
		{
			name: "baseline library's own dependency",
			libraries: map[string][]byte{
				"a.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[8]}, symbols: []syntheticSymbol{{offsets[5], globalFunc, 0}}}.build(),
			},
			want: []string{"Link libc.so.6, which exports it"},
		},
		{
			name: "defined by more libraries than a refusal names",
			libraries: map[string][]byte{
				"a.so":  syntheticSharedObject{strtab: table, symbols: []syntheticSymbol{{offsets[3], globalFunc, 0}}}.build(),
				"e1.so": provider, "e2.so": provider, "e3.so": provider, "e4.so": provider, "e5.so": provider,
			},
			want: []string{"one of /opt/katl/demo/lib/e1.so, /opt/katl/demo/lib/e2.so, /opt/katl/demo/lib/e3.so and 2 more, each of which defines it"},
		},
		{
			name: "defined by a transitively needed library",
			libraries: map[string][]byte{
				"a.so":   syntheticSharedObject{strtab: table, needed: []uint32{offsets[7]}, symbols: []syntheticSymbol{{offsets[3], globalFunc, 0}}}.build(),
				"mid.so": needs(offsets[1]).build(),
				"b.so":   provider,
			},
		},
		{
			name: "libraries that need each other",
			libraries: map[string][]byte{
				"a.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[1]}, symbols: []syntheticSymbol{{offsets[3], globalFunc, 0}, {offsets[9], globalFunc, 1}}}.build(),
				"b.so": syntheticSharedObject{strtab: table, needed: []uint32{offsets[6]}, symbols: []syntheticSymbol{{offsets[9], globalFunc, 0}, {offsets[3], globalFunc, 1}}}.build(),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := inspectSynthetic(t, test.libraries)
			if len(test.want) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			expectInspection(t, err, append([]string{"ELF symbols"}, test.want...)...)
			if test.reject != "" && strings.Contains(err.Error(), test.reject) {
				t.Errorf("inspection reported %q:\n%v", test.reject, err)
			}
		})
	}
}

func TestSyntheticSharedObjectIsValid(t *testing.T) {
	table, _ := newStrtab()
	file, err := elf.NewFile(bytes.NewReader(syntheticSharedObject{strtab: table}.build()))
	if err != nil || file.Type != elf.ET_DYN || file.SectionByType(elf.SHT_DYNSYM) == nil {
		t.Fatalf("fixture is not a shared object with a dynamic symbol table: %v", err)
	}
}

// bigEndian32Sections builds a 32-bit big-endian ELF object whose headers all
// name longName in the section name table.
func bigEndian32Sections(headers int, longName []byte) []byte {
	const headerSize, sectionSize = 52, 40
	shstrtab := append([]byte("\x00.shstrtab\x00"), longName...)
	longOffset := uint32(len(".shstrtab") + 2)
	sectionsOffset := headerSize + len(shstrtab)
	count := 2 + headers

	data := make([]byte, sectionsOffset+count*sectionSize)
	be := binary.BigEndian
	copy(data, "\x7fELF\x01\x02\x01")
	be.PutUint16(data[16:], uint16(elf.ET_DYN))
	be.PutUint16(data[18:], uint16(elf.EM_386))
	be.PutUint32(data[20:], 1)
	be.PutUint32(data[32:], uint32(sectionsOffset))
	be.PutUint16(data[40:], headerSize)
	be.PutUint16(data[46:], sectionSize)
	be.PutUint16(data[48:], uint16(count))
	be.PutUint16(data[50:], 1)
	copy(data[headerSize:], shstrtab)

	section := func(index int, name uint32, kind elf.SectionType, offset, size int) {
		s := data[sectionsOffset+index*sectionSize:]
		be.PutUint32(s, name)
		be.PutUint32(s[4:], uint32(kind))
		be.PutUint32(s[16:], uint32(offset))
		be.PutUint32(s[20:], uint32(size))
	}
	section(1, 1, elf.SHT_STRTAB, headerSize, len(shstrtab))
	for i := range headers {
		section(2+i, longOffset, elf.SHT_PROGBITS, 0, 0)
	}
	return data
}

// A dynamic table may repeat one DT_NEEDED entry thousands of times, and a
// symbol that no bundled library defines is looked up in every baseline library
// that the closure needs. Each baseline library is searched once for a symbol,
// however many entries name it.
func TestInspectELFBaselineLookupsAreBounded(t *testing.T) {
	const neededEntries = 8000
	repeatedNeeds := func(offset uint32) []uint32 {
		needed := make([]uint32, neededEntries)
		for i := range needed {
			needed[i] = offset
		}
		return needed
	}
	unresolved := func(count int, extra ...string) ([]byte, []uint32) {
		names := make([]string, count)
		for i := range names {
			names[i] = fmt.Sprintf("not_in_glibc_%08d", i)
		}
		table, offsets := newStrtab(append(append([]string{"libc.so.6"}, extra...), names...)...)
		return table, offsets
	}

	t.Run("one object", func(t *testing.T) {
		const symbols = 30_000
		table, offsets := unresolved(symbols)
		object := syntheticSharedObject{strtab: table, needed: repeatedNeeds(offsets[0])}
		for _, offset := range offsets[1:] {
			object.symbols = append(object.symbols, syntheticSymbol{name: offset, info: globalFunc})
		}

		var check *inspector
		var err error
		allocated := totalAlloc(func() { check, err = inspectSyntheticStats(t, map[string][]byte{"lib.so": object.build()}) })

		expectInspection(t, err, `ELF symbols at "/opt/katl/demo/lib/lib.so"`, "further errors are omitted")
		t.Logf("%d baseline lookups, %d bytes allocated", check.exportLookups, allocated)
		// One baseline library is needed, so each symbol costs one lookup.
		if check.exportLookups > symbols {
			t.Errorf("%d symbols and %d entries for one baseline library made %d lookups, want at most %d", symbols, neededEntries, check.exportLookups, symbols)
		}
		if allocated > 24<<20 {
			t.Errorf("allocated %d bytes, want at most %d", allocated, 24<<20)
		}
	})

	t.Run("repeated library", func(t *testing.T) {
		const copies, symbols = 50, 1000
		names := make([]string, copies)
		for i := range names {
			names[i] = fmt.Sprintf("lib%02d.so", i)
		}
		libraryTable, libraryOffsets := newStrtab("libc.so.6")
		library := syntheticSharedObject{strtab: libraryTable, needed: repeatedNeeds(libraryOffsets[0])}.build()
		if len(library) < 120<<10 {
			t.Fatalf("library is %d bytes, want about 128 KiB", len(library))
		}

		table, offsets := unresolved(symbols, names...)
		root := syntheticSharedObject{strtab: table, needed: offsets[1 : 1+copies]}
		for _, offset := range offsets[1+copies:] {
			root.symbols = append(root.symbols, syntheticSymbol{name: offset, info: globalFunc})
		}
		libraries := map[string][]byte{"root.so": root.build()}
		for _, name := range names {
			libraries[name] = library
		}

		var check *inspector
		var err error
		allocated := totalAlloc(func() { check, err = inspectSyntheticStats(t, libraries) })

		expectInspection(t, err, `ELF symbols at "/opt/katl/demo/lib/root.so"`, "not_in_glibc_00000000")
		t.Logf("%d baseline lookups, %d bytes allocated", check.exportLookups, allocated)
		if check.exportLookups > symbols {
			t.Errorf("%d symbols and %d copies of a library naming libc.so.6 %d times made %d lookups, want at most %d", symbols, copies, neededEntries, check.exportLookups, symbols)
		}
		// The bundle is about 6.5 MB and its fixtures cost about as much again.
		// Reading each copy's dynamic tables allocates about 10 times its size,
		// so the bound is linear in the bundle, not in its entries and symbols.
		const bound = 160 << 20
		if allocated > bound {
			t.Errorf("allocated %d bytes, want at most %d", allocated, bound)
		}
	})
}

// Budget exhaustion while the section headers are checked is reported as such,
// not as a malformed object.
func TestCheckSectionHeadersReportsBudget(t *testing.T) {
	table, _ := newStrtab()
	data := syntheticSharedObject{strtab: table, extraSections: []uint32{0}}.build()

	// The check charges the header overhead, then reads the header table, then
	// reads the name table.
	for _, test := range []struct {
		name string
		fail int
	}{
		{"header table", 2},
		{"name table", 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			spend := func(int) error {
				if calls++; calls == test.fail {
					return errELFBudget
				}
				return nil
			}
			_, err := checkSectionHeaders(bytes.NewReader(data), int64(len(data)), spend)
			if !errors.Is(err, errELFBudget) {
				t.Fatalf("checkSectionHeaders = %v, want the budget error", err)
			}
		})
	}
}

// The section name table is charged when the headers are checked. elf.NewFile
// reads it from what the check loaded, so it is not charged again.
func TestSectionNameTableIsChargedOnce(t *testing.T) {
	longName := append(bytes.Repeat([]byte("A"), 256<<10), 0)
	table, _ := newStrtab()
	object := syntheticSharedObject{strtab: table, sectionNames: longName, extraSections: []uint32{uint32(len(syntheticShstrtab))}}
	data := object.build()
	reader := bytes.NewReader(data)

	var checked, parsed int
	loaded, err := checkSectionHeaders(reader, int64(len(data)), func(n int) error { checked += n; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := elf.NewFile(elfReadBudget{reader, func(n int) error { parsed += n; return nil }, loaded}); err != nil {
		t.Fatal(err)
	}

	t.Logf("the check charged %d bytes and elf.NewFile %d", checked, parsed)
	if checked < len(longName) {
		t.Errorf("the check charged %d bytes, want at least the %d byte name table", checked, len(longName))
	}
	if parsed >= len(longName) {
		t.Errorf("elf.NewFile charged %d bytes, so it read the %d byte name table again", parsed, len(longName))
	}
}

// A dynamic table may name a library that the bundle lacks thousands of times,
// or name thousands of missing libraries. An object reports each missing
// library once and no more than maxObjectFailures errors.
func TestInspectELFMissingLibraryErrorsAreBounded(t *testing.T) {
	const neededEntries = 8000

	t.Run("one name repeated in many objects", func(t *testing.T) {
		const copies = 200
		table, offsets := newStrtab("missing.so")
		needed := make([]uint32, neededEntries)
		for i := range needed {
			needed[i] = offsets[0]
		}
		object := syntheticSharedObject{strtab: table, needed: needed}.build()
		if len(object) < 120<<10 {
			t.Fatalf("object is %d bytes, want about 128 KiB", len(object))
		}
		libraries := make(map[string][]byte, copies)
		for i := range copies {
			libraries[fmt.Sprintf("lib%03d.so", i)] = object
		}

		var err error
		allocated := totalAlloc(func() { err = inspectSynthetic(t, libraries) })

		expectInspection(t, err, `ELF library closure at "/opt/katl/demo/lib/lib000.so"`, `"missing.so" is unavailable`)
		if lines := strings.Count(err.Error(), "\n") + 1; lines != copies {
			t.Errorf("%d objects naming one missing library produced %d error lines, want %d", copies, lines, copies)
		}
		t.Logf("allocated %d bytes", allocated)
		// Reading an object's dynamic tables costs about 2 MiB, so the bound is linear in the bundle. Naming each missing library once for every entry would cost about 5 MiB for each object.
		const bound = copies * 3 << 20
		if allocated > bound {
			t.Errorf("allocated %d bytes, want at most %d", allocated, bound)
		}
	})

	t.Run("many names in one object", func(t *testing.T) {
		names := make([]string, neededEntries)
		for i := range names {
			names[i] = fmt.Sprintf("missing%05d.so", i)
		}
		table, offsets := newStrtab(names...)
		libraries := map[string][]byte{"lib.so": syntheticSharedObject{strtab: table, needed: offsets}.build()}

		err := inspectSynthetic(t, libraries)

		expectInspection(t, err, `ELF library closure at "/opt/katl/demo/lib/lib.so"`, `"missing00000.so" is unavailable`, "further errors are omitted")
		if lines := strings.Count(err.Error(), "\n") + 1; lines > maxObjectFailures+1 {
			t.Errorf("%d missing libraries produced %d error lines, want at most %d", neededEntries, lines, maxObjectFailures+1)
		}
	})
}

// However an inspection fails, the errors it keeps stay within the budget that
// bounds the rest of its work, and an object reports a bounded number of them.
func TestInspectorFailuresAreBounded(t *testing.T) {
	const budget, reports = 1 << 20, 1_000_000
	message := strings.Repeat("x", 100)
	retained := func(check *inspector) (total int) {
		for _, failure := range check.failures {
			total += len(failure.Error())
		}
		return total
	}

	t.Run("one object", func(t *testing.T) {
		check := &inspector{elfBudget: budget}
		for range reports {
			check.reject("rule", "/opt/katl/demo/lib/lib.so", "%s", message)
		}
		if got := len(check.failures); got > maxObjectFailures+1 {
			t.Errorf("%d reports kept %d errors, want at most %d", reports, got, maxObjectFailures+1)
		}
	})

	t.Run("many objects", func(t *testing.T) {
		check := &inspector{elfBudget: budget}
		for n := range reports {
			check.reject("rule", fmt.Sprintf("/opt/katl/demo/lib/lib%07d.so", n), "%s", message)
		}
		if got := retained(check); got > budget {
			t.Errorf("%d reports kept %d bytes of errors, want at most the %d byte budget", reports, got, budget)
		}
		if err := errors.Join(check.failures...); !strings.Contains(err.Error(), errELFBudget.Error()) {
			t.Errorf("dropping errors for the budget was not reported: %.200s", err)
		}
	})
}
