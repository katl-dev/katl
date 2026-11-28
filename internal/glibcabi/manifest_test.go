package glibcabi

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/flavour"
)

func TestBaselineFlavours(t *testing.T) {
	m, err := Baseline()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := m.Lookup("libc.so.6", "memcpy", "GLIBC_2.14"); !ok || got != (Definition{Type: Function}) {
		t.Errorf("lookup of memcpy@GLIBC_2.14 = %+v, %t, want a function", got, ok)
	}

	sources := make(map[string]bool)
	for line := range strings.SplitSeq(baselineData, "\n") {
		if !strings.HasPrefix(line, "# v") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 || sources[fields[2]] {
			t.Fatalf("invalid baseline source %q", line)
		}
		sources[fields[2]] = true
	}
	want := flavour.Supported()
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(sources)); !slices.Equal(got, want) {
		t.Errorf("measured flavours = %v, want %v", got, want)
	}
}

func TestLookupDefinition(t *testing.T) {
	m, err := parseManifest(interpreterHeader + "\n" + fixtureRows)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name        string
		requirement Definition
		want        bool
	}{
		{name: "matching definition", requirement: Definition{Type: Object, Size: 8}, want: true},
		{name: "different type", requirement: Definition{Type: TLS, Size: 8}},
		{name: "different size", requirement: Definition{Type: Object, Size: 4}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := m.Lookup("libc.so.6", "count", "GLIBC_2.2.5")
			if matches := ok && got == tt.requirement; matches != tt.want {
				t.Errorf("lookup of count@GLIBC_2.2.5 = %+v, %t, match for %+v = %t, want %t", got, ok, tt.requirement, matches, tt.want)
			}
		})
	}
}
