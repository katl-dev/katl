package configapply

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

func writeLegacyManifest(t *testing.T, path string, value manifest.Manifest) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeConfigurationFile(t, path, string(data)+"\n")
}

func writeGenerationRecords(t *testing.T, root, id, previous string) generation.GenerationSpec {
	t.Helper()
	createdAt := time.Date(2026, 7, 24, 18, 0, 0, 0, time.UTC)
	spec := generation.GenerationSpec{
		APIVersion: generation.APIVersion, Kind: generation.SpecKind,
		GenerationID: id, PreviousGenerationID: previous,
		RuntimeVersion: "2026.7.0", CreatedAt: createdAt,
		Root: generation.RootSelection{
			Slot: "root-b", PartitionUUID: "aaaaaaaa-1111-2222-3333-444444444444",
			RuntimeVersion: "2026.7.0", RuntimeInterface: "katl-runtime-1",
			Architecture: "x86_64", RuntimeArtifactSHA256: strings.Repeat("a", 64),
		},
		Boot: generation.BootSelection{UKIPath: "/efi/EFI/Linux/katl_2026.7.0.efi", LoaderEntryPath: "loader/entries/katl-" + id + ".conf"},
	}
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateTrying, generation.HealthStateUnknown, createdAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	return spec
}

func seedLegacyTree(t *testing.T) (root string, paths []string) {
	t.Helper()
	root = t.TempDir()
	paths = []string{
		filepath.Join(root, "var/lib/katl/install/manifest.json"),
		filepath.Join(root, "var/lib/katl/generations/1/manifest.json"),
		filepath.Join(root, "var/lib/katl/generations/2/manifest.json"),
	}
	writeLegacyManifest(t, paths[0], credentialedManifest(currentKeyBody))
	writeLegacyManifest(t, paths[1], credentialedManifest(currentKeyBody))
	// A generation written before a rotation holds a key the node no longer uses.
	writeLegacyManifest(t, paths[2], credentialedManifest(staleKeyBody))
	writeGenerationRecords(t, root, "1", "")
	writeGenerationRecords(t, root, "2", "1")
	return root, paths
}

// Rejects a repair that rewrites only the current key, only the install
// manifest, or any record besides manifest.json.
func TestRepairPersistedManifestsRemovesEveryKey(t *testing.T) {
	root, paths := seedLegacyTree(t)
	specs := map[string][]byte{}
	for _, id := range []string{"1", "2"} {
		for _, name := range []string{"spec.json", "status.json"} {
			path := filepath.Join(root, "var/lib/katl/generations", id, name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			specs[path] = data
		}
	}

	repaired, err := RepairPersistedManifests(root)
	if err != nil {
		t.Fatal(err)
	}

	if len(repaired) != len(paths) {
		t.Fatalf("repaired %v, want %v", repaired, paths)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{currentKeyBody, staleKeyBody, "management"} {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("%s still contains %q", path, secret)
			}
		}
		if _, err := manifest.Decode(bytes.NewReader(data)); err != nil {
			t.Errorf("%s no longer decodes: %v", path, err)
		}
	}
	for path, before := range specs {
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("repair changed %s", path)
		}
	}
	for _, id := range []string{"1", "2"} {
		spec, status, err := generation.ReadGeneration(root, id)
		if err != nil {
			t.Fatalf("generation %s no longer reads: %v", id, err)
		}
		if digest, err := generation.CanonicalSpecDigest(spec); err != nil || digest != status.SpecDigest {
			t.Errorf("generation %s specDigest = %q, %v; want %q", id, digest, err, status.SpecDigest)
		}
	}
}

// Rejects a repair that rewrites every manifest on each start.
func TestRepairPersistedManifestsIsIdempotent(t *testing.T) {
	root, paths := seedLegacyTree(t)
	if _, err := RepairPersistedManifests(root); err != nil {
		t.Fatal(err)
	}
	before := map[string]os.FileInfo{}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = info
	}

	repaired, err := RepairPersistedManifests(root)
	if err != nil {
		t.Fatal(err)
	}

	if len(repaired) != 0 {
		t.Fatalf("second repair rewrote %v", repaired)
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before[path], info) || !info.ModTime().Equal(before[path].ModTime()) {
			t.Errorf("second repair replaced %s", path)
		}
	}
}

// Rejects a repair that fails on a tree without an install or generations directory.
func TestRepairPersistedManifestsOnEmptyRoot(t *testing.T) {
	repaired, err := RepairPersistedManifests(t.TempDir())
	if err != nil || len(repaired) != 0 {
		t.Fatalf("RepairPersistedManifests(empty) = %v, %v", repaired, err)
	}
}
