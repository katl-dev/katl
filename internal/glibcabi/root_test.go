package glibcabi

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const fixtureRows = `ld-linux-x86-64.so.2	loader	GLIBC_2.2.5	func	0
libc.so.6	clock	GLIBC_2.2.5	func	0
libc.so.6	clock	GLIBC_2.34	func	0
libc.so.6	count	GLIBC_2.2.5	object	8
libc.so.6	errno	GLIBC_2.2.5	tls	4
libc.so.6	other	GLIBC_2.2.5	func	0
`

func fixtureExports() []fixtureSymbol {
	return []fixtureSymbol{
		{name: "clock", version: oldVersion | hiddenVersion, kind: funcType, size: 16},
		{name: "clock", version: newVersion, kind: ifuncType, size: 32, weakProtected: true},
		{name: "count", version: oldVersion, kind: objectType, size: 8},
		{name: "errno", version: oldVersion, kind: tlsType, size: 4},
		{name: "other", version: oldVersion, kind: funcType},
		{name: "private", version: privateVersion, kind: funcType},
		{name: "imported", version: importVersion, kind: funcType, undefined: true},
		{name: "unversioned", version: unversioned, kind: funcType},
		{name: "version_label", version: oldVersion, kind: objectType, absolute: true},
		{name: "hidden", version: oldVersion, kind: funcType, hidden: true},
		{name: "local", version: oldVersion, kind: funcType, local: true},
	}
}

func TestMeasurement(t *testing.T) {
	root := fixtureRoot(t, fixtureExports(), nil)

	var got strings.Builder
	if err := WriteMeasurement(&got, root); err != nil {
		t.Fatal(err)
	}
	if got.String() != fixtureRows {
		t.Errorf("symbol rows:\n%s\nwant:\n%s", got.String(), fixtureRows)
	}
}

func TestCheckRoot(t *testing.T) {
	baseline, err := parseManifest(interpreterHeader + "\n" + fixtureRows)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name   string
		change func([]fixtureSymbol) ([]fixtureSymbol, []fixtureSymbol)
		want   string
	}{
		{name: "baseline"},
		{
			name: "moved to another SONAME",
			change: func(exports []fixtureSymbol) ([]fixtureSymbol, []fixtureSymbol) {
				return exports[1:], exports[:1]
			},
			want: "missing libc.so.6\tclock\tGLIBC_2.2.5",
		},
		{
			name: "version label survives without the symbol",
			change: func(exports []fixtureSymbol) ([]fixtureSymbol, []fixtureSymbol) {
				return exports[1:], nil
			},
			want: "missing libc.so.6\tclock\tGLIBC_2.2.5",
		},
		{
			name: "symbol type changes at equal size",
			change: func(exports []fixtureSymbol) ([]fixtureSymbol, []fixtureSymbol) {
				exports[0].kind = objectType
				exports[0].size = 0
				return exports, nil
			},
			want: "clock\tGLIBC_2.2.5\tfunc\t0, found object size 0",
		},
		{
			name: "data size changes",
			change: func(exports []fixtureSymbol) ([]fixtureSymbol, []fixtureSymbol) {
				exports[2].size = 4
				return exports, nil
			},
			want: "count\tGLIBC_2.2.5\tobject\t8, found object size 4",
		},
		{
			name: "TLS size changes",
			change: func(exports []fixtureSymbol) ([]fixtureSymbol, []fixtureSymbol) {
				exports[3].size = 8
				return exports, nil
			},
			want: "errno\tGLIBC_2.2.5\ttls\t4, found tls size 8",
		},
		{
			name: "function size changes",
			change: func(exports []fixtureSymbol) ([]fixtureSymbol, []fixtureSymbol) {
				exports[0].size = 64
				return exports, nil
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exports := fixtureExports()
			var libm []fixtureSymbol
			if tt.change != nil {
				exports, libm = tt.change(exports)
			}
			root := fixtureRoot(t, exports, libm)

			err := baseline.CheckRoot(root)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("CheckRoot() = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestAddedExport(t *testing.T) {
	baseline, err := parseManifest(interpreterHeader + "\n" + fixtureRows)
	if err != nil {
		t.Fatal(err)
	}
	root := fixtureRoot(t, append(fixtureExports(),
		fixtureSymbol{name: "added", version: newVersion, kind: funcType},
		fixtureSymbol{name: "untyped", version: newVersion},
	), nil)

	if err := baseline.CheckRoot(root); err != nil {
		t.Fatal(err)
	}
	if _, ok := baseline.Lookup("libc.so.6", "clock", "GLIBC_2.34"); !ok {
		t.Error("extension's baseline requirement was rejected")
	}
	if _, ok := baseline.Lookup("libc.so.6", "added", "GLIBC_2.34"); ok {
		t.Error("extension's post-baseline requirement was accepted")
	}
}

func TestInterpreterLink(t *testing.T) {
	baseline, err := parseManifest(interpreterHeader + "\n" + fixtureRows)
	if err != nil {
		t.Fatal(err)
	}
	root := fixtureRoot(t, fixtureExports(), nil)
	dir := filepath.Join(root, "usr/lib64")
	soname := "ld-linux-x86-64.so.2"
	link := filepath.Join(dir, soname)
	target := filepath.Join(root, "usr/loader")
	if err := os.Rename(link, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/loader", link); err != nil {
		t.Fatal(err)
	}
	if err := baseline.CheckRoot(root); err != nil {
		t.Fatalf("absolute root-local target: %v", err)
	}

	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := baseline.CheckRoot(root); err == nil || !strings.Contains(err.Error(), Interpreter) || !strings.Contains(err.Error(), "no execute bits") {
		t.Errorf("non-executable interpreter target: got %v", err)
	}

	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := baseline.CheckRoot(root); err == nil || !strings.Contains(err.Error(), Interpreter) {
		t.Errorf("broken interpreter link: got %v", err)
	}
}

func fixtureRoot(t *testing.T, libc, libm []fixtureSymbol) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "usr/lib64")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/lib64", filepath.Join(root, "lib64")); err != nil {
		t.Fatal(err)
	}
	for _, name := range slices.Concat(libraries[:], []string{"ld-linux-x86-64.so.2", "libunrelated.so.1"}) {
		var symbols []fixtureSymbol
		mode := os.FileMode(0o644)
		switch name {
		case "ld-linux-x86-64.so.2":
			symbols = []fixtureSymbol{{name: "loader", version: oldVersion, kind: funcType}}
			mode = 0o755
		case "libc.so.6":
			symbols = libc
		case "libm.so.6":
			symbols = libm
		case "libunrelated.so.1":
			symbols = []fixtureSymbol{{name: "unrelated", version: oldVersion, kind: funcType}}
		}
		writeFixtureELF(t, filepath.Join(dir, name), name, symbols, mode)
	}
	return root
}
