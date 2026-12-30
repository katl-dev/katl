package generation

import (
	"slices"
	"testing"
	"time"
)

// Removal must not forget what a generation bound: the storage still holds
// that data, and the running generation may predate it.
func TestRemovedGenerationsKeepVolumeBindings(t *testing.T) {
	root, now := managementFixture(t)
	removed := VolumeBinding{Name: "removed", PartitionUUID: "removed-part", FilesystemUUID: "removed-fs"}
	pruned := VolumeBinding{Name: "pruned", PartitionUUID: "pruned-part", FilesystemUUID: "pruned-fs"}
	for _, fixture := range []struct {
		id      string
		binding VolumeBinding
		age     time.Duration
	}{
		{"by-remove", removed, time.Hour},
		{"by-prune", pruned, 90 * 24 * time.Hour},
		{"newest", removed, time.Minute},
	} {
		managedFixture(t, root, fixture.id, "root-a", "1", now.Add(-fixture.age), fixture.binding)
	}
	m, _ := moverOn(t, root, "current")

	if err := m.Remove("by-remove"); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove("newest"); err != nil {
		t.Fatal(err)
	}
	count := 1
	gone, err := m.Prune(Retention{KeepLast: &count, MaxAge: "30d"}, now)
	if err != nil || !slices.Equal(gone, []string{"by-prune"}) {
		t.Fatalf("prune = %v, %v", gone, err)
	}

	got, err := RecordedVolumeBindings(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []VolumeBinding{pruned, removed}; !slices.Equal(got, want) {
		t.Fatalf("recorded bindings = %+v, want %+v", got, want)
	}
}
