package systemextensionbundle

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestSelectionBinding(t *testing.T) {
	const repository = "registry.example/katl/extensions/demo"
	selection := manifest.SystemExtension{
		Release:              repository,
		OCIManifestDigest:    "sha256:" + strings.Repeat("1", 64),
		BundleManifestDigest: "sha256:" + strings.Repeat("2", 64),
		Payloads: []manifest.SystemExtensionPayloadRef{
			{Name: "demo.raw", Role: "systemd-sysext", Digest: "sha256:" + strings.Repeat("3", 64)},
			{Name: "demo.confext.raw", Role: "systemd-confext", Digest: "sha256:" + strings.Repeat("4", 64)},
		},
	}
	records := &generation.ExtensionRecords{Extensions: []generation.ExtensionEntry{{
		Repository:           repository,
		OCIManifestDigest:    "sha256:" + strings.Repeat("1", 64),
		BundleManifestDigest: "sha256:" + strings.Repeat("2", 64),
		Payloads: []generation.ExtensionPayload{
			{FileName: "demo.raw", Role: "systemd-sysext", SHA256: strings.Repeat("3", 64)},
			{FileName: "demo.confext.raw", Role: "systemd-confext", SHA256: strings.Repeat("4", 64)},
		},
	}}}

	entry, ok := records.Lookup(SelectionBinding(selection))
	if !ok || entry.Repository != repository {
		t.Fatalf("Lookup(SelectionBinding) = %+v, %v; want the stored entry for %s", entry, ok, repository)
	}
}

const retainedRepository = "registry.example/katl/extensions/demo"

func retainedSelection() manifest.SystemExtension {
	return manifest.SystemExtension{
		Release:              retainedRepository,
		OCIManifestDigest:    "sha256:" + strings.Repeat("1", 64),
		BundleManifestDigest: "sha256:" + strings.Repeat("2", 64),
		Payloads: []manifest.SystemExtensionPayloadRef{
			{Name: "demo.raw", Role: "systemd-sysext", Digest: "sha256:" + strings.Repeat("3", 64)},
		},
	}
}

// storedEntry is the record a generation holds for retainedSelection.
func storedEntry() generation.ExtensionEntry {
	return generation.ExtensionEntry{
		Repository:           retainedRepository,
		OCIManifestDigest:    "sha256:" + strings.Repeat("1", 64),
		BundleManifestDigest: "sha256:" + strings.Repeat("2", 64),
		Payloads: []generation.ExtensionPayload{
			{FileName: "demo.raw", Role: "systemd-sysext", SHA256: strings.Repeat("3", 64)},
		},
		Record: extensionfacts.Record{
			ArtifactKind: "katl.system-extension.v3",
			Claims:       []extensionfacts.Claim{{Kind: "unit", Name: "only-the-store-knows.service"}},
		},
	}
}

func admissionsOnly() *generation.ExtensionRecords {
	return generation.AdmissionRecords([]extensionprovenance.Record{{}})
}

// otherEntry is the record of a selection that shares no digest with
// retainedSelection.
func otherEntry(digest string) generation.ExtensionEntry {
	return generation.ExtensionEntry{
		Repository:           "registry.example/katl/extensions/other",
		OCIManifestDigest:    digest,
		BundleManifestDigest: digest,
		Payloads: []generation.ExtensionPayload{
			{FileName: "other.raw", Role: "systemd-sysext", SHA256: strings.TrimPrefix(digest, "sha256:")},
		},
	}
}

func legacyImage(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	const sector, first = 4096, 16
	root := inspectionImage(t, entries)
	last := first + int64(len(root)+sector-1)/sector - 1
	// The backup partition array and header follow the root partition.
	disk := workstationtest.GPTImage(t, sector, last+6, []workstationtest.GPTPartition{
		{Type: workstationtest.GPTRootX86_64, First: first, Last: uint64(last)},
	}, nil)
	copy(disk[first*sector:], root)
	return disk
}

func TestRetainedRecordReusesStoredRecord(t *testing.T) {
	stored := &generation.ExtensionRecords{Extensions: []generation.ExtensionEntry{storedEntry()}}

	got, err := RetainedRecord(retainedSelection(), stored, map[string][]byte{"demo.raw": []byte("not an image")})
	if err != nil {
		t.Fatalf("RetainedRecord() = %v", err)
	}

	if !reflect.DeepEqual(got, storedEntry()) {
		t.Fatalf("RetainedRecord() = %+v, want the stored record %+v", got, storedEntry())
	}
}

func TestRetainedRecordRequiresFullBinding(t *testing.T) {
	// The payload is inspectable, so completing the record instead of reporting
	// the damage would succeed.
	payloads := map[string][]byte{"demo.raw": legacyImage(t, []tarEntry{{name: "/usr/bin/demo", content: "demo\n"}})}
	other := "sha256:" + strings.Repeat("9", 64)
	for _, tc := range []struct {
		name   string
		change func(*generation.ExtensionEntry)
	}{
		{"another selection", func(e *generation.ExtensionEntry) { *e = otherEntry(other) }},
		{"OCI manifest digest", func(e *generation.ExtensionEntry) { e.OCIManifestDigest = other }},
		{"bundle manifest digest", func(e *generation.ExtensionEntry) { e.BundleManifestDigest = other }},
		{"payload digest", func(e *generation.ExtensionEntry) { e.Payloads[0].SHA256 = strings.Repeat("9", 64) }},
		{"additional payload", func(e *generation.ExtensionEntry) {
			e.Payloads = append(e.Payloads, generation.ExtensionPayload{FileName: "demo.confext.raw", Role: "systemd-confext", SHA256: strings.Repeat("9", 64)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := storedEntry()
			tc.change(&entry)

			stored := admissionsOnly()
			stored.Extensions = []generation.ExtensionEntry{entry}

			got, err := RetainedRecord(retainedSelection(), stored, payloads)

			if !errors.Is(err, generation.ErrExtensionRecordsDamaged) || !strings.Contains(err.Error(), retainedRepository) {
				t.Fatalf("RetainedRecord() = %+v, %v; want damaged records naming %s", got, err, retainedRepository)
			}
		})
	}
}

func TestRetainedRecordCompletesSelectionWithoutRecord(t *testing.T) {
	selection := retainedSelection()
	selection.Payloads = append(selection.Payloads, manifest.SystemExtensionPayloadRef{Name: "demo.confext.raw", Role: "systemd-confext", Digest: "sha256:" + strings.Repeat("4", 64)})
	selection.Payloads = append(selection.Payloads, manifest.SystemExtensionPayloadRef{Name: "demo-alt.raw", Role: "systemd-sysext", Digest: "sha256:" + strings.Repeat("5", 64)})
	payloads := map[string][]byte{
		"demo.raw": legacyImage(t, []tarEntry{
			{name: "/usr/bin/demo", content: "demo\n"},
			{name: "/usr/lib/extension-release.d/extension-release.demo", content: "ID=katlos\n"},
		}),
		"demo.confext.raw": legacyImage(t, []tarEntry{
			{name: "/etc/demo.conf", content: "demo=1\n"},
			{name: "/etc/extension-release.d/extension-release.demo.confext", content: "ID=katlos\nCONFEXT_LEVEL=1\n"},
		}),
		"demo-alt.raw": legacyImage(t, []tarEntry{
			{name: "/usr/lib/extension-release.d/extension-release.demo-alt", content: "ID=katlos\nSYSEXT_ID=demo-alt\n"},
		}),
	}
	for _, tc := range []struct {
		name   string
		stored *generation.ExtensionRecords
		kernel *kernelmodule.Contract
		kind   string
	}{
		{"system extension", nil, nil, "katl.system-extension.v1"},
		{"kernel extension", nil, &kernelmodule.Contract{}, "katl.system-extension.v2"},
		{"kernel extension with admissions only", admissionsOnly(), &kernelmodule.Contract{}, "katl.system-extension.v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selection := selection
			selection.Kernel = tc.kernel

			got, err := RetainedRecord(selection, tc.stored, payloads)
			if err != nil {
				t.Fatalf("RetainedRecord() = %v", err)
			}

			want := generation.ExtensionEntry{
				Repository:           retainedRepository,
				OCIManifestDigest:    "sha256:" + strings.Repeat("1", 64),
				BundleManifestDigest: "sha256:" + strings.Repeat("2", 64),
				Payloads: []generation.ExtensionPayload{
					{FileName: "demo.raw", Role: "systemd-sysext", SHA256: strings.Repeat("3", 64)},
					{FileName: "demo.confext.raw", Role: "systemd-confext", SHA256: strings.Repeat("4", 64)},
					{FileName: "demo-alt.raw", Role: "systemd-sysext", SHA256: strings.Repeat("5", 64)},
				},
				Record: extensionfacts.Record{ArtifactKind: tc.kind, Images: []extensionfacts.Image{
					{FileName: "demo-alt.raw", Class: "sysext", ReleaseRecord: extensionrecord.Record{"ID": "katlos", "SYSEXT_ID": "demo-alt"}, Paths: pathinventory.Inventory{
						"usr":                         {Type: "directory"},
						"usr/lib":                     {Type: "directory"},
						"usr/lib/extension-release.d": {Type: "directory"},
						"usr/lib/extension-release.d/extension-release.demo-alt": {Type: "file"},
					}},
					{FileName: "demo.confext.raw", Class: "confext", ReleaseRecord: extensionrecord.Record{"ID": "katlos", "CONFEXT_LEVEL": "1"}, Paths: pathinventory.Inventory{
						"etc":                     {Type: "directory"},
						"etc/demo.conf":           {Type: "file"},
						"etc/extension-release.d": {Type: "directory"},
						"etc/extension-release.d/extension-release.demo.confext": {Type: "file"},
					}},
					{FileName: "demo.raw", Class: "sysext", ReleaseRecord: extensionrecord.Record{"ID": "katlos"}, Paths: pathinventory.Inventory{
						"usr":                         {Type: "directory"},
						"usr/bin":                     {Type: "directory"},
						"usr/bin/demo":                {Type: "file"},
						"usr/lib":                     {Type: "directory"},
						"usr/lib/extension-release.d": {Type: "directory"},
						"usr/lib/extension-release.d/extension-release.demo": {Type: "file"},
					}},
				}},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("RetainedRecord() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestRetainedRecordNamesUninspectableSelection(t *testing.T) {
	entries := []tarEntry{{name: "/usr/bin/demo", content: "demo\n"}}
	disk := legacyImage(t, entries)
	for _, tc := range []struct {
		name     string
		stored   *generation.ExtensionRecords
		payloads map[string][]byte
	}{
		{"truncated disk", nil, map[string][]byte{"demo.raw": disk[:len(disk)/2]}},
		{"bare file system", nil, map[string][]byte{"demo.raw": inspectionImage(t, entries)}},
		{"bare file system with admissions only", admissionsOnly(), map[string][]byte{"demo.raw": inspectionImage(t, entries)}},
		{"missing bytes", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RetainedRecord(retainedSelection(), tc.stored, tc.payloads)
			if err == nil || errors.Is(err, generation.ErrExtensionRecordsDamaged) || !reflect.DeepEqual(got, generation.ExtensionEntry{}) {
				t.Fatalf("RetainedRecord() = %+v, %v; want an inspection refusal", got, err)
			}

			for _, want := range []string{
				`retained system extension "` + retainedRepository + `" payload "demo.raw" cannot be inspected: `,
				`. Remove "` + retainedRepository + `" from systemExtensions or select a newer bundle of it, then run katlctl cluster apply again`,
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("RetainedRecord() = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestRetainedRecordRefusesAbsentSelection(t *testing.T) {
	selection := retainedSelection()
	selection.State, selection.Payloads = manifest.SystemExtensionAbsent, nil

	got, err := RetainedRecord(selection, &generation.ExtensionRecords{}, nil)

	if err == nil || errors.Is(err, generation.ErrExtensionRecordsDamaged) || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("RetainedRecord() = %+v, %v; want a refusal that is not damage", got, err)
	}
}

// A v3 image is a bare file system, and a manifest states no bundle version.
// Recording it as a v1 or v2 selection has to fail.
func TestLegacyRecordRefusesBareImage(t *testing.T) {
	payloads := map[string][]byte{"demo.raw": inspectionImage(t, []tarEntry{{name: "/usr/bin/demo", content: "demo\n"}})}
	for _, kernel := range []*kernelmodule.Contract{nil, {}} {
		selection := retainedSelection()
		selection.Kernel = kernel

		got, err := LegacyRecord(selection, payloads)

		if err == nil || !strings.Contains(err.Error(), "no GPT partition table") {
			t.Fatalf("LegacyRecord() with kernel %v = %+v, %v; want the bare image refused", kernel, got, err)
		}
	}
}
