package systemextensionbundle

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestInspectELFClosure(t *testing.T) {
	link := fixtureLinker(t)
	runpath := "-Wl,-rpath,$ORIGIN"
	lib := "/opt/katl/demo/lib/"
	link("grand.so", "void grand(void) {}", "-shared", "-Wl,-soname,grand.so", runpath)
	link("child.so", "void grand(void); void child(void) { grand(); }", "-shared", "-Wl,-soname,child.so", runpath, "-l:grand.so")
	link("parent.so", "void child(void); void parent(void) { child(); }", "-shared", "-Wl,-soname,parent.so", runpath, "-l:child.so")
	link("plugin.so", "void child(void); void plugin(void) { child(); }", "-shared", "-Wl,-soname,plugin.so", runpath, "-l:child.so")
	link("demo", "void parent(void); void _start(void) { parent(); }", "-pie", "-Wl,--dynamic-linker,/lib64/ld-linux-x86-64.so.2", "-Wl,-rpath,$ORIGIN/../lib", "-l:parent.so")
	link("static", "void _start(void) {}", "-static")

	sy := []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/opt/katl/demo/bin/demo", content: link("demo", "")},
		{name: "/opt/katl/demo/bin/static", content: link("static", "")},
		{name: lib + "parent.so", content: link("parent.so", "")},
		{name: lib + "child.so", content: link("child.so", "")},
		{name: lib + "plugin.so", link: "plugin.so.1"},
		{name: lib + "plugin.so.1", content: link("plugin.so", "")},
		{name: lib + "grand.so", content: link("grand.so", "")},
	}
	bundle, readers := inspectionBundle(inspectionImage(t, sy), nil, "core")
	if _, err := Inspect(bundle, readers, targetfacts.Facts{}, []string{lib + "plugin.so"}); err != nil {
		t.Fatal(err)
	}

	// A one-level dependency check would never see child.so -> grand.so.
	bundle, readers = inspectionBundle(inspectionImage(t, sy[:len(sy)-1]), nil, "core")
	_, err := Inspect(bundle, readers, targetfacts.Facts{}, []string{lib + "plugin.so", lib + "missing.so"})
	expectInspection(t, err, `ELF library closure at "/opt/katl/demo/lib/child.so": "grand.so" is unavailable`, `ELF plugin at "/opt/katl/demo/lib/missing.so"`)
}

func TestInspectELFBaseline(t *testing.T) {
	link := fixtureLinker(t)
	link("version.map", "GLIBC_2.2.5 { global: puts; }; GLIBC_PRIVATE { global: private_api; } GLIBC_2.2.5; GLIBC_99.0 { global: future_api; } GLIBC_PRIVATE;")
	link("libc.so.6", "int puts(const char *s) {return 0;} void private_api(void) {} void future_api(void) {}",
		"-shared", "-Wl,-soname,libc.so.6", "-Wl,-rpath,$ORIGIN", "-Wl,--version-script=version.map")
	goodFlags := []string{"-pie", "-Wl,--dynamic-linker,/lib64/ld-linux-x86-64.so.2", "-Wl,-rpath,$ORIGIN/../lib", "-l:libc.so.6"}
	link("good", "int puts(const char *); void _start(void) { puts(\"never execute this\"); }", goodFlags...)
	sy := []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/opt/katl/demo/bin/good", content: link("good", "")},
	}
	bundle, readers := inspectionBundle(inspectionImage(t, sy), nil, "core")
	if _, err := Inspect(bundle, readers, targetfacts.Facts{}, nil); err != nil {
		t.Fatal(err)
	}

	link("bad", "void private_api(void); void future_api(void); void _start(void) { private_api(); future_api(); }",
		"-pie", "-Wl,--dynamic-linker,/tmp/loader", "-Wl,--disable-new-dtags,-rpath,/tmp", "-l:libc.so.6")
	link("isa", "void _start(void) {}", "-static", "-Wl,-z,x86-64-v3")
	sy = append(sy,
		tarEntry{name: "/opt/katl/demo/bin/bad", content: link("bad", "")},
		tarEntry{name: "/opt/katl/demo/bin/isa", content: link("isa", "")},
		tarEntry{name: "/opt/katl/demo/lib/renamed.so", content: link("libc.so.6", "")},
		tarEntry{name: "/opt/katl/demo/bin/hidden-dynamic", content: hideDynamicSection(t, link("good", ""))},
		tarEntry{name: "/opt/katl/demo/bin/hidden-symbol", content: hideDynamicSymbols(t, link("good", ""))},
	)
	bundle, readers = inspectionBundle(inspectionImage(t, sy), nil, "core")
	_, err := Inspect(bundle, readers, targetfacts.Facts{}, nil)
	expectInspection(t, err,
		`ELF interpreter at "/opt/katl/demo/bin/bad"`, `ELF RPATH at "/opt/katl/demo/bin/bad"`, `ELF RUNPATH at "/opt/katl/demo/bin/bad"`,
		"private_api@GLIBC_PRIVATE", "future_api@GLIBC_99.0", `ELF ISA note at "/opt/katl/demo/bin/isa"`,
		`bundled SONAME at "/opt/katl/demo/lib/renamed.so"`, `ELF dynamic metadata at "/opt/katl/demo/bin/hidden-dynamic"`,
		`ELF dynamic metadata at "/opt/katl/demo/bin/hidden-symbol"`, "outside the dynamic symbol table")
}

func fixtureLinker(t *testing.T) func(string, string, ...string) string {
	t.Helper()
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("ELF fixture linking requires a Linux x86-64 toolchain")
	}
	cc := workstationtest.Tool(t, "cc")
	dir := t.TempDir()
	return func(name, source string, flags ...string) string {
		t.Helper()
		output := filepath.Join(dir, name)
		switch {
		case source == "":
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		case len(flags) == 0:
			if err := os.WriteFile(output, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
		default:
			input := name + ".c"
			if err := os.WriteFile(filepath.Join(dir, input), []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"-nostdlib", "-fPIC", "-fno-builtin", "-o", name, input, "-L.", "-Wl,-rpath-link,."}, flags...)
			cmd := exec.CommandContext(t.Context(), cc, args...)
			cmd.Dir = dir
			cmd.Env = append(cmd.Environ(), "NIX_DONT_SET_RPATH_x86_64_unknown_linux_gnu=1", "NIX_LDFLAGS=")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("link fixture %s: %v\n%s", name, err, out)
			}
		}
		return ""
	}
}

func hideDynamicSection(t *testing.T, content string) string {
	t.Helper()
	data := []byte(content)
	at := sectionHeaderOffset(t, data, elf.SHT_DYNAMIC)
	binary.LittleEndian.PutUint32(data[at+4:], uint32(elf.SHT_PROGBITS))
	return string(data)
}

func hideDynamicSymbols(t *testing.T, content string) string {
	t.Helper()
	data := []byte(content)
	at := sectionHeaderOffset(t, data, elf.SHT_DYNSYM)
	binary.LittleEndian.PutUint64(data[at+32:], elf.Sym64Size) // Keep only the null symbol.
	at = sectionHeaderOffset(t, data, elf.SHT_GNU_VERSYM)
	binary.LittleEndian.PutUint64(data[at+32:], 2)
	return string(data)
}

func sectionHeaderOffset(t *testing.T, data []byte, kind elf.SectionType) uint64 {
	t.Helper()
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	// Alter only the ELF64 section metadata. The program headers and
	// loader-visible dynamic entries still describe the original executable.
	table := binary.LittleEndian.Uint64(data[40:])
	stride := uint64(binary.LittleEndian.Uint16(data[58:]))
	for idx, section := range f.Sections {
		if section.Type == kind {
			return table + uint64(idx)*stride
		}
	}
	t.Fatalf("fixture has no %s section", kind)
	return 0
}

func TestInspectRecordELFSummary(t *testing.T) {
	link := fixtureLinker(t)
	runpath := "-Wl,-rpath,$ORIGIN"
	lib := "/opt/katl/demo/lib/"
	link("grand.so", "void grand(void) {}", "-shared", "-Wl,-soname,grand.so", runpath)
	link("child.so", "void grand(void); void child(void) { grand(); }", "-shared", "-Wl,-soname,child.so", runpath, "-l:grand.so")
	link("demo", "void child(void); void _start(void) { child(); }", "-pie", "-Wl,--dynamic-linker,/lib64/ld-linux-x86-64.so.2", "-Wl,-rpath,$ORIGIN/../lib", "-l:child.so")
	link("static", "void _start(void) {}", "-static")
	bundle, readers := inspectionBundle(inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/opt/katl/demo/bin/demo", content: link("demo", "")},
		{name: "/opt/katl/demo/bin/static", content: link("static", "")},
		{name: "/opt/katl/demo/bin/script", content: "#!/bin/sh\n"},
		{name: lib + "child.so", content: link("child.so", "")},
		{name: lib + "grand.so", content: link("grand.so", "")},
	}), nil, "core")

	record, err := Inspect(bundle, readers, targetfacts.Facts{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := []extensionfacts.ELFObject{
		{Image: "demo.raw", Path: "opt/katl/demo/bin/demo", Needed: []string{"child.so"}},
		{Image: "demo.raw", Path: "opt/katl/demo/bin/static"},
		{Image: "demo.raw", Path: "opt/katl/demo/lib/child.so", Shared: true, Needed: []string{"grand.so"}},
		{Image: "demo.raw", Path: "opt/katl/demo/lib/grand.so", Shared: true},
	}
	if !reflect.DeepEqual(record.ELFObjects, want) {
		t.Fatalf("ELF objects = %+v, want %+v", record.ELFObjects, want)
	}
}
