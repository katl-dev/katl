package extensionmount

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/pathinventory"
)

const generationID = "2026.12.31-001"

func TestActivateMountsOnlyABIExtensions(t *testing.T) {
	root := t.TempDir()
	// The same names are used by both, so nothing but the recorded artifact
	// kind tells them apart.
	refs := writeGeneration(t, root, map[string]string{"chrony": extensionfacts.ABIArtifactKind, "legacy": "katl.system-extension.v1"})
	record := generation.Record{}
	spec, status, err := generation.ReadGeneration(root, generationID)
	if err != nil {
		t.Fatal(err)
	}
	record = generation.RecordFromSplit(spec, status)
	commands := &fakeMounts{t: t, root: root, image: map[string]string{
		"usr/bin/chronyc":                                      "-> ../../opt/katl/chrony/bin/chronyc",
		"usr/lib/systemd/system/chronyd.service":               "[Service]\n",
		"usr/lib/systemd/system/chronyd.service.d/a.conf":      "[Unit]\n",
		"usr/lib/extension-release.d/extension-release.chrony": "ID=katlos\n",
		"opt/katl/chrony/bin/chronyc":                          "program\n",
	}}

	if _, err := generation.ApplyActivation(root, record); err != nil {
		t.Fatalf("ApplyActivation() error = %v", err)
	}
	for range 2 {
		if err := Activate(t.Context(), root, generationID, commands); err != nil {
			t.Fatalf("Activate() error = %v", err)
		}
	}

	merged, err := os.ReadDir(filepath.Join(root, "run/extensions"))
	if err != nil || len(merged) != 1 || merged[0].Name() != "legacy.raw" {
		t.Fatalf("merged sysexts = %v, %v, want only the legacy one", merged, err)
	}
	mount := "/run/katl/extensions/chrony/" + refs["chrony"].SHA256
	if !slices.Equal(commands.mounted, []string{mount}) {
		t.Fatalf("mounted = %v, want only %s", commands.mounted, mount)
	}
	for link, want := range map[string]string{
		"run/katl/prefixes/chrony": mount + "/opt/katl/chrony",
		"run/katl/bin/chronyc":     "/opt/katl/chrony/bin/chronyc",
	} {
		if got, err := os.Readlink(filepath.Join(root, link)); err != nil || got != want {
			t.Errorf("link %s = %q, %v, want %q", link, got, err, want)
		}
	}
	for _, unit := range []string{"chronyd.service", "chronyd.service.d/a.conf"} {
		if _, err := os.Stat(filepath.Join(root, "run/systemd/system", unit)); err != nil {
			t.Errorf("unit %s was not provided: %v", unit, err)
		}
	}
	extension := generation.MountedExtension{ID: "chrony", Ref: refs["chrony"]}
	if active, err := Active(root, extension); err != nil || !active {
		t.Fatalf("Active() = %t, %v, want true", active, err)
	}
	if err := os.Remove(filepath.Join(root, "run/katl/prefixes/chrony")); err != nil {
		t.Fatal(err)
	}
	if active, err := Active(root, extension); err != nil || active {
		t.Fatalf("Active() without the prefix link = %t, %v, want false", active, err)
	}
}

func TestActivateRefusesBeforeProviding(t *testing.T) {
	for name, test := range map[string]struct {
		image   map[string]string
		tamper  bool
		flags   string
		wantErr string
	}{
		"image differs from its digest": {tamper: true, wantErr: "SHA-256 mismatch"},
		"mount stays writable":          {flags: "rw,relatime", wantErr: "is not ro"},
		"entry nothing provides": {
			image:   map[string]string{"usr/lib/udev/rules.d/a.rules": "", "usr/bin/x": "-> ../../opt/katl/chrony/x"},
			wantErr: "does not yet provide",
		},
		"command leaves the prefix": {image: map[string]string{"usr/bin/x": "-> ../../usr/bin/bash"}, wantErr: "not a relative link into"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			refs := writeGeneration(t, root, map[string]string{"chrony": extensionfacts.ABIArtifactKind})
			if test.tamper {
				write(t, filepath.Join(root, refs["chrony"].Path), "other\n")
			}
			commands := &fakeMounts{t: t, root: root, image: test.image, flags: test.flags}

			err := Activate(t.Context(), root, generationID, commands)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Activate() error = %v, want %q", err, test.wantErr)
			}
			if test.tamper && len(commands.mounted) != 0 {
				t.Fatalf("an unverified image was mounted at %v", commands.mounted)
			}
			if _, err := os.Lstat(filepath.Join(root, "run/katl/bin/x")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a refused extension provided a command: %v", err)
			}
		})
	}
}

// Rollback does not depend on the records attachment, so an extension whose
// class cannot be read is merged.
func TestActivateMergesWithUnreadableRecords(t *testing.T) {
	for name, attachment := range map[string]string{
		"damaged":       "not json\n",
		"newer release": `{"recordType":"` + generation.ExtensionRecordsRecordType + `","recordVersion":1000000,"data":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeGeneration(t, root, map[string]string{"chrony": extensionfacts.ABIArtifactKind})
			records := filepath.Join(root, "var/lib/katl/generations", generationID, "extensions.json")
			if _, err := os.Stat(records); err != nil {
				t.Fatal(err)
			}
			write(t, records, attachment)
			spec, status, err := generation.ReadGeneration(root, generationID)
			if err != nil {
				t.Fatal(err)
			}
			commands := &fakeMounts{t: t, root: root}

			if _, err := generation.ApplyActivation(root, generation.RecordFromSplit(spec, status)); err != nil {
				t.Fatalf("ApplyActivation() error = %v", err)
			}
			if err := Activate(t.Context(), root, generationID, commands); err != nil {
				t.Fatalf("Activate() error = %v", err)
			}

			if _, err := os.Lstat(filepath.Join(root, "run/extensions/chrony.raw")); err != nil {
				t.Fatalf("sysext was not merged: %v", err)
			}
			if len(commands.mounted) != 0 {
				t.Fatalf("mounted = %v, want nothing", commands.mounted)
			}
		})
	}
}

// writeGeneration writes a generation that selects one sysext per name, each
// recorded with the given artifact kind.
func writeGeneration(t *testing.T, root string, kinds map[string]string) map[string]generation.ExtensionRef {
	t.Helper()
	generation.SetWriterVersion("test")
	refs := map[string]generation.ExtensionRef{}
	var sysexts []generation.ExtensionRef
	records := &generation.ExtensionRecords{}
	for name, kind := range kinds {
		content := name + " image\n"
		sum := sha256.Sum256([]byte(content))
		ref := generation.ExtensionRef{
			Name:           name,
			Path:           "/var/lib/katl/generations/" + generationID + "/sysext/" + name + ".raw",
			ActivationPath: "/run/extensions/" + name + ".raw",
			SHA256:         hex.EncodeToString(sum[:]),
			Architecture:   "x86_64",
			Compatibility:  generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}},
		}
		write(t, filepath.Join(root, ref.Path), content)
		refs[name] = ref
		sysexts = append(sysexts, ref)
		records.Extensions = append(records.Extensions, generation.ExtensionEntry{
			Repository:           "registry.example/" + name,
			OCIManifestDigest:    "sha256:" + ref.SHA256,
			BundleManifestDigest: "sha256:" + ref.SHA256,
			Payloads:             []generation.ExtensionPayload{{FileName: name + ".raw", Role: "systemd-sysext", SHA256: ref.SHA256}},
			Record: extensionfacts.Record{ArtifactKind: kind, Images: []extensionfacts.Image{{
				FileName:      name + ".raw",
				Class:         extensionrecord.Sysext,
				ReleaseRecord: extensionrecord.Record{extensionrecord.ID: "katlos"},
				Paths:         pathinventory.Inventory{},
			}}},
		})
	}
	spec := generation.SpecFromRecord(generation.Record{
		APIVersion:     generation.APIVersion,
		Kind:           generation.Kind,
		GenerationID:   generationID,
		RuntimeVersion: "2026.12.31",
		Root:           generation.RootSelection{Slot: "A", PartitionUUID: "11111111-1111-1111-1111-111111111111", RuntimeVersion: "2026.12.31", RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", RuntimeArtifactSHA256: strings.Repeat("a", 64)},
		Boot:           generation.BootSelection{UKIPath: "EFI/Linux/katl.efi", LoaderEntryPath: "loader/entries/katl-" + generationID + ".conf"},
		Sysexts:        sysexts,
		CreatedAt:      time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	})
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, status, records); err != nil {
		t.Fatalf("WriteGeneration() error = %v", err)
	}
	write(t, filepath.Join(root, "proc/self/mountinfo"), "")
	return refs
}

// fakeMounts stands in for systemd-dissect and mount: it unpacks image at the
// mount point and reports the mount in mountinfo.
type fakeMounts struct {
	t       *testing.T
	root    string
	image   map[string]string
	flags   string
	mounted []string
}

func (f *fakeMounts) Run(_ context.Context, name string, args ...string) error {
	target := args[len(args)-1]
	mount := strings.TrimPrefix(target, f.root)
	if name == "systemd-dissect" {
		f.mounted = append(f.mounted, mount)
		for path, content := range f.image {
			full := filepath.Join(target, path)
			if link, ok := strings.CutPrefix(content, "-> "); ok {
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					f.t.Fatal(err)
				}
				if err := os.Symlink(link, full); err != nil {
					f.t.Fatal(err)
				}
				continue
			}
			write(f.t, full, content)
		}
		return os.MkdirAll(target, 0o755)
	}
	flags := f.flags
	if flags == "" {
		flags = "ro,nosuid,nodev,relatime"
	}
	write(f.t, filepath.Join(f.root, "proc/self/mountinfo"), "90 1 7:0 / "+mount+" "+flags+" shared:1 - erofs /dev/loop0 ro\n")
	return nil
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
