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
	if !m.Provides("libc.so.6", "memcpy", "GLIBC_2.14") {
		t.Error("manifest is missing memcpy@GLIBC_2.14")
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
