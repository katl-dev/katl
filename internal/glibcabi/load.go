package glibcabi

import (
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"strings"
)

// libraryDirectory is where the loader of a KatlOS root finds a library that an
// object names without a path.
const libraryDirectory = "usr/lib64"

// LoadProblems reports why the dynamic loader could not load the object name,
// taken from payload, on root: a missing interpreter, a needed library that
// neither tree holds, or a version or versioned symbol that the library found
// does not define. A file that is not ELF has no problems.
//
// As in the loader, a version must be defined by the library the object names for
// it, but any library loaded with the object may define the symbol: glibc moved
// the symbols of libpthread into libc and kept only its versions.
func LoadProblems(payload, root *os.Root, name string) ([]string, error) {
	input, err := payload.Open(name)
	if err != nil {
		return nil, err
	}
	defer input.Close()

	var magic [len(elf.ELFMAG)]byte
	if _, err := input.ReadAt(magic[:], 0); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	if string(magic[:]) != elf.ELFMAG {
		return nil, nil
	}
	file, err := elf.NewFile(input)
	if err != nil {
		return []string{fmt.Sprintf("invalid ELF object: %v", err)}, nil
	}
	if file.Machine != elf.EM_X86_64 || file.Class != elf.ELFCLASS64 {
		return []string{"not an x86-64 ELF object"}, nil
	}

	var problems []string
	for _, program := range file.Progs {
		if program.Type != elf.PT_INTERP {
			continue
		}
		data, err := io.ReadAll(program.Open())
		if err != nil {
			return nil, err
		}
		interpreter := strings.TrimRight(string(data), "\x00")
		if _, err := resolve(root, interpreter); err != nil {
			problems = append(problems, fmt.Sprintf("interpreter %s is not in the root", interpreter))
		}
	}

	needed, err := file.DynString(elf.DT_NEEDED)
	if err != nil {
		return append(problems, fmt.Sprintf("read needed libraries: %v", err)), nil
	}
	libraries := make(map[string]*library, len(needed))
	exported := make(map[string]bool)
	complete := true
	for queue := needed; len(queue) > 0; queue = queue[1:] {
		soname := queue[0]
		if _, loaded := libraries[soname]; loaded {
			continue
		}
		found, err := findLibrary(soname, payload, root)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			problems = append(problems, fmt.Sprintf("needs %s, which is not in the payload or the root", soname))
		case err != nil:
			problems = append(problems, fmt.Sprintf("needs %s, which cannot be read: %v", soname, err))
		}
		libraries[soname] = found
		if found == nil {
			complete = false
			continue
		}
		maps.Copy(exported, found.symbols)
		queue = append(queue, found.needed...)
	}

	versions, err := file.DynamicVersionNeeds()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return append(problems, fmt.Sprintf("read needed versions: %v", err)), nil
	}
	for _, need := range versions {
		found := libraries[need.Name]
		if found == nil {
			continue
		}
		for _, version := range need.Needs {
			if version.Flags&elf.VER_FLG_WEAK == 0 && !found.versions[version.Dep] {
				problems = append(problems, fmt.Sprintf("%s does not define version %s", need.Name, version.Dep))
			}
		}
	}

	symbols, err := file.DynamicSymbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return append(problems, fmt.Sprintf("read dynamic symbols: %v", err)), nil
	}
	// A library that was not found may be the one that defines a symbol.
	for _, imported := range symbols {
		if !complete || imported.Section != elf.SHN_UNDEF || imported.Version == "" || elf.ST_BIND(imported.Info) == elf.STB_WEAK {
			continue
		}
		if !exported[imported.Name+"@"+imported.Version] {
			problems = append(problems, fmt.Sprintf("%s does not define %s@%s", imported.Library, imported.Name, imported.Version))
		}
	}
	return problems, nil
}

type library struct {
	needed   []string
	versions map[string]bool
	symbols  map[string]bool
}

// findLibrary reads soname from the first tree that holds it. An error matching
// fs.ErrNotExist means that none does.
func findLibrary(soname string, trees ...*os.Root) (*library, error) {
	if soname != path.Base(soname) {
		return nil, fmt.Errorf("%q is not a library name", soname)
	}
	for _, tree := range trees {
		resolved, err := resolve(tree, path.Join(libraryDirectory, soname))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return readLibrary(tree, resolved)
	}
	return nil, fs.ErrNotExist
}

func readLibrary(tree *os.Root, name string) (*library, error) {
	input, err := tree.Open(name)
	if err != nil {
		return nil, err
	}
	defer input.Close()

	file, err := elf.NewFile(input)
	if err != nil {
		return nil, err
	}
	found := &library{versions: make(map[string]bool), symbols: make(map[string]bool)}
	if found.needed, err = file.DynString(elf.DT_NEEDED); err != nil {
		return nil, fmt.Errorf("read needed libraries: %w", err)
	}
	versions, err := file.DynamicVersions()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return nil, fmt.Errorf("read defined versions: %w", err)
	}
	for _, version := range versions {
		found.versions[version.Name] = true
	}
	symbols, err := file.DynamicSymbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return nil, fmt.Errorf("read dynamic symbols: %w", err)
	}
	for _, exported := range symbols {
		if isExport(file, exported) {
			found.symbols[exported.Name+"@"+exported.Version] = true
		}
	}
	return found, nil
}
