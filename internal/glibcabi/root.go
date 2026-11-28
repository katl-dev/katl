package glibcabi

import (
	"debug/elf"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

// These are the only DSOs the baseline allows an extension to use from the
// host. The interpreter is also measured, at its ABI path.
var libraries = [...]string{
	"libc.so.6",
	"libm.so.6",
	"libmvec.so.1",
	"libpthread.so.0",
	"libdl.so.2",
	"librt.so.1",
	"libresolv.so.2",
	"libutil.so.1",
	"libanl.so.1",
}

// CheckRoot requires the interpreter and every manifest entry in directory.
func (m *Manifest) CheckRoot(directory string) error {
	exports, err := measure(directory)
	if err != nil {
		return err
	}
	var mismatches []string
	for key, want := range m.exports {
		got, ok := exports[key]
		switch {
		case !ok:
			mismatches = append(mismatches, "missing "+key.row(want))
		case got != want:
			mismatches = append(mismatches, fmt.Sprintf("want %s, found %s size %d", key.row(want), got.kind, got.size))
		}
	}
	if len(mismatches) == 0 {
		return nil
	}
	slices.Sort(mismatches)
	return fmt.Errorf("runtime root violates the glibc baseline:\n%s", strings.Join(mismatches, "\n"))
}

func measure(directory string) (map[symbol]definition, error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	exports := make(map[symbol]definition)
	if err := readExports(root, Interpreter, exports); err != nil {
		return nil, err
	}
	for _, soname := range libraries {
		if err := readExports(root, path.Join(path.Dir(Interpreter), soname), exports); err != nil {
			return nil, err
		}
	}
	return exports, nil
}

func readExports(root *os.Root, name string, exports map[symbol]definition) error {
	resolved, err := resolve(root, name)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	input, err := root.Open(resolved)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer input.Close()

	file, err := elf.NewFile(input)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if file.Machine != elf.EM_X86_64 || file.Class != elf.ELFCLASS64 || file.Data != elf.ELFDATA2LSB || file.Type != elf.ET_DYN {
		return fmt.Errorf("%s: expected an x86-64 ELF shared object", name)
	}
	sonames, err := file.DynString(elf.DT_SONAME)
	if err != nil {
		return fmt.Errorf("%s: read SONAME: %w", name, err)
	}
	soname := path.Base(name)
	if len(sonames) != 1 || sonames[0] != soname {
		return fmt.Errorf("%s: expected SONAME %s, found %q", name, soname, sonames)
	}
	symbols, err := file.DynamicSymbols()
	if err != nil {
		return fmt.Errorf("%s: read dynamic symbols and versions: %w", name, err)
	}
	for _, exported := range symbols {
		binding := elf.ST_BIND(exported.Info)
		visibility := elf.ST_VISIBILITY(exported.Other)
		if (binding != elf.STB_GLOBAL && binding != elf.STB_WEAK) ||
			(visibility != elf.STV_DEFAULT && visibility != elf.STV_PROTECTED) ||
			exported.Section == elf.SHN_UNDEF || exported.Section >= elf.SHN_LORESERVE ||
			int(exported.Section) >= len(file.Sections) ||
			exported.Version == "" || exported.Version == private || exported.Library != "" {
			continue
		}
		key := symbol{soname, exported.Name, exported.Version}
		var d definition
		switch elf.ST_TYPE(exported.Info) {
		case elf.STT_FUNC, elf.STT_GNU_IFUNC:
			d = definition{function, 0}
		case elf.STT_OBJECT:
			d = definition{object, exported.Size}
		case elf.STT_TLS:
			d = definition{tls, exported.Size}
		default:
			d = definition{elf.ST_TYPE(exported.Info).String(), exported.Size}
		}
		if previous, ok := exports[key]; ok && previous != d {
			return fmt.Errorf("%s: conflicting definitions for %s@%s", name, key.name, key.version)
		}
		exports[key] = d
	}
	return nil
}

// Resolve image symlinks component by component so absolute targets start at
// the image root. os.Root prevents the final open from following host paths.
func resolve(root *os.Root, name string) (string, error) {
	var resolved string
	remaining := strings.Split(name, "/")
	links := 0
	for len(remaining) != 0 {
		component := remaining[0]
		remaining = remaining[1:]
		switch component {
		case "", ".":
			continue
		case "..":
			if resolved != "" {
				resolved = path.Dir(resolved)
			}
			continue
		}
		candidate := path.Join(resolved, component)
		info, err := root.Lstat(candidate)
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			if len(remaining) != 0 && !info.IsDir() {
				return "", fmt.Errorf("%q is not a directory", candidate)
			}
			if len(remaining) == 0 && !info.Mode().IsRegular() {
				return "", fmt.Errorf("%q is not a regular file", candidate)
			}
			resolved = candidate
			continue
		}
		links++
		if links > 40 {
			return "", errors.New("too many symbolic links")
		}
		target, err := root.Readlink(candidate)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(target, "/") {
			resolved = ""
		}
		remaining = append(strings.Split(target, "/"), remaining...)
	}
	return resolved, nil
}
