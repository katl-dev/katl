package generation

import (
	"os"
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

// A damaged history must not block removal or forget the removed generation's
// bindings, and stays damaged so that erasing keeps requiring authority.
func TestRemovalWithUnreadableBindingHistory(t *testing.T) {
	root, now := managementFixture(t)
	binding := VolumeBinding{Name: "data", PartitionUUID: "data-part", FilesystemUUID: "data-fs"}
	managedFixture(t, root, "by-remove", "root-a", "1", now.Add(-time.Hour), binding)
	managedFixture(t, root, "newest", "root-a", "1", now.Add(-time.Minute))
	path := rootedPathUnchecked(root, RetiredVolumeBindingsPath)
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, _ := moverOn(t, root, "current")

	if err := m.Remove("by-remove"); err != nil {
		t.Fatal(err)
	}

	got, err := RecordedVolumeBindings(root)
	if err == nil || !slices.Equal(got, []VolumeBinding{binding}) {
		t.Fatalf("recorded bindings = %+v, %v; want %+v and an error for the damaged record", got, err, binding)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{" {
		t.Fatalf("damaged record = %q, %v; want it left as it was", data, err)
	}
}
