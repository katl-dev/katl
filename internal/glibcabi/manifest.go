// Package glibcabi owns the glibc symbol contract for KatlOS x86-64 extensions,
// and reading what the shared objects of a root export to the programs run on it.
package glibcabi

import (
	"bufio"
	_ "embed"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Interpreter is the executable interpreter path in the extension ABI.
const Interpreter = "/lib64/ld-linux-x86-64.so.2"

const interpreterHeader = "# Interpreter: " + Interpreter

//go:embed x86-64.tsv
var baselineData string

// Manifest is an immutable set of versioned glibc exports.
type Manifest struct {
	exports   map[symbol]Definition
	libraries map[string]bool
	// names lists each export without its version, for symbols that an
	// object imports without one.
	names map[[2]string]bool
}

type symbol struct {
	soname, name, version string
}

// Definition records an export's type and size in bytes. Function sizes are
// normalized to zero, and indirect functions have type Function.
type Definition struct {
	Type SymbolType
	Size uint64
}

// SymbolType is the ABI type of an exported symbol.
type SymbolType string

// These are the symbol types in the baseline manifest.
const (
	Function SymbolType = "func"
	Object   SymbolType = "object"
	TLS      SymbolType = "tls"
)

const private = "GLIBC_PRIVATE"

var loadBaseline = sync.OnceValues(func() (*Manifest, error) {
	return parseManifest(baselineData)
})

// Baseline returns the reviewed x86-64 manifest.
func Baseline() (*Manifest, error) {
	return loadBaseline()
}

// Lookup returns the frozen definition of a versioned symbol, if present.
func (m *Manifest) Lookup(soname, name, version string) (Definition, bool) {
	d, ok := m.exports[symbol{soname, name, version}]
	return d, ok
}

// HasExport reports whether the baseline library exports a symbol under any
// version.
func (m *Manifest) HasExport(soname, name string) bool {
	return m.names[[2]string{soname, name}]
}

// ExportingSONAMEs returns, sorted, the baseline libraries that export a symbol
// under any version.
func (m *Manifest) ExportingSONAMEs(name string) []string {
	var sonames []string
	for soname := range m.libraries {
		if m.HasExport(soname, name) {
			sonames = append(sonames, soname)
		}
	}
	slices.Sort(sonames)
	return sonames
}

// HasSONAME reports whether the baseline provides a host library.
func (m *Manifest) HasSONAME(soname string) bool {
	return m.libraries[soname]
}

func parseManifest(data string) (*Manifest, error) {
	m := &Manifest{exports: make(map[symbol]Definition), libraries: make(map[string]bool), names: make(map[[2]string]bool)}
	scanner := bufio.NewScanner(strings.NewReader(data))
	hasInterpreter := false
	for line := 1; scanner.Scan(); line++ {
		row := scanner.Text()
		if row == interpreterHeader {
			hasInterpreter = true
		}
		if strings.HasPrefix(row, "#") {
			continue
		}

		fields := strings.Split(row, "\t")
		if len(fields) != 5 || fields[0] == "" || fields[1] == "" || fields[2] == "" || fields[2] == private {
			return nil, fmt.Errorf("glibc manifest line %d: invalid symbol row %q", line, row)
		}
		key := symbol{fields[0], fields[1], fields[2]}
		size, err := strconv.ParseUint(fields[4], 10, 64)
		d := Definition{SymbolType(fields[3]), size}
		if err != nil || !d.valid() {
			return nil, fmt.Errorf("glibc manifest line %d: invalid type or size in %q", line, row)
		}
		if _, exists := m.exports[key]; exists {
			return nil, fmt.Errorf("glibc manifest line %d: duplicate symbol %q", line, row)
		}
		m.exports[key] = d
		m.libraries[key.soname] = true
		m.names[[2]string{key.soname, key.name}] = true
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !hasInterpreter || len(m.exports) == 0 {
		return nil, fmt.Errorf("glibc manifest must list the interpreter %s and its ABI's symbols", Interpreter)
	}
	return m, nil
}

func (d Definition) valid() bool {
	switch d.Type {
	case Function:
		return d.Size == 0
	case Object, TLS:
		return true
	default:
		return false
	}
}

func (s symbol) row(d Definition) string {
	return fmt.Sprintf("%s\t%s\t%s\t%s\t%d", s.soname, s.name, s.version, d.Type, d.Size)
}

// WriteMeasurement writes sorted symbol rows from a runtime root for review.
func WriteMeasurement(w io.Writer, directory string) error {
	exports, err := measure(directory)
	if err != nil {
		return err
	}
	rows := make([]string, 0, len(exports))
	for key, d := range exports {
		if !d.valid() {
			return fmt.Errorf("%s: unsupported type %s for %s@%s", key.soname, d.Type, key.name, key.version)
		}
		rows = append(rows, key.row(d))
	}
	slices.Sort(rows)
	for _, row := range rows {
		if _, err := fmt.Fprintln(w, row); err != nil {
			return err
		}
	}
	return nil
}
