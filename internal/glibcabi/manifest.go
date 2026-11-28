// Package glibcabi owns the glibc symbol contract for KatlOS x86-64 extensions.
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
	exports map[symbol]definition
}

type symbol struct {
	soname, name, version string
}

type definition struct {
	kind string
	size uint64
}

const (
	function = "func"
	object   = "object"
	tls      = "tls"
	private  = "GLIBC_PRIVATE"
)

var loadBaseline = sync.OnceValues(func() (*Manifest, error) {
	return parseManifest(baselineData)
})

// Baseline returns the reviewed x86-64 manifest.
func Baseline() (*Manifest, error) {
	return loadBaseline()
}

// Provides reports whether an extension may bind to this versioned symbol.
func (m *Manifest) Provides(soname, name, version string) bool {
	_, ok := m.exports[symbol{soname, name, version}]
	return ok
}

func parseManifest(data string) (*Manifest, error) {
	m := &Manifest{exports: make(map[symbol]definition)}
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
		d := definition{fields[3], size}
		if err != nil || !d.valid() {
			return nil, fmt.Errorf("glibc manifest line %d: invalid type or size in %q", line, row)
		}
		if m.Provides(key.soname, key.name, key.version) {
			return nil, fmt.Errorf("glibc manifest line %d: duplicate symbol %q", line, row)
		}
		m.exports[key] = d
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !hasInterpreter || len(m.exports) == 0 {
		return nil, fmt.Errorf("glibc manifest must list the interpreter %s and its ABI's symbols", Interpreter)
	}
	return m, nil
}

func (d definition) valid() bool {
	switch d.kind {
	case function:
		return d.size == 0
	case object, tls:
		return true
	default:
		return false
	}
}

func (s symbol) row(d definition) string {
	return fmt.Sprintf("%s\t%s\t%s\t%s\t%d", s.soname, s.name, s.version, d.kind, d.size)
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
			return fmt.Errorf("%s: unsupported type %s for %s@%s", key.soname, d.kind, key.name, key.version)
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
