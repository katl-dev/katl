package generation

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// testdata holds the reports of a KatlOS guest with no sysext merged and one
// directory confext. An unmerged hierarchy reports an empty extension list and
// a null time.
func TestMergeReportsOfKatlOS(t *testing.T) {
	run := func(_ context.Context, argv []string) ([]byte, error) {
		return os.ReadFile(filepath.Join("testdata", argv[0]+"-"+argv[1]+".json"))
	}

	sysexts, err := mergedNames(context.Background(), run, "systemd-sysext")
	if err != nil || len(sysexts) != 0 {
		t.Fatalf("merged sysexts = %v, %v; want none", sysexts, err)
	}
	confexts, err := mergedNames(context.Background(), run, "systemd-confext")
	if err != nil || !slices.Equal(slices.Collect(maps.Keys(confexts)), []string{"zzzz-katl-node"}) {
		t.Fatalf("merged confexts = %v, %v", confexts, err)
	}
	sources, err := listedSources(context.Background(), run, "systemd-confext")
	want := []string{"/var/lib/katl/generations/2026.06.06-vmtest-optional-unit/confext"}
	if err != nil || !slices.Equal(sources["zzzz-katl-node"], want) {
		t.Fatalf("confext sources = %v, %v; want %v", sources, err, want)
	}
}
