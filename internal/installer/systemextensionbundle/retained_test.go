package systemextensionbundle

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/extensionrelease"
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
	return &generation.ExtensionRecords{Admissions: []extensionprovenance.Record{{}}}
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

// demoImage is a legacy image that LegacyRecord can record as demo.raw.
func demoImage(t *testing.T) []byte {
	t.Helper()
	return legacyImage(t, []tarEntry{
		{name: "/usr/bin/demo", content: "demo\n"},
		{name: "/usr/lib/extension-release.d/extension-release.demo", content: "ID=katlos\n"},
	})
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
	payloads := map[string][]byte{"demo.raw": demoImage(t)}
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

func TestRetainedRecordRefusesMissingPayloadBytes(t *testing.T) {
	got, err := RetainedRecord(retainedSelection(), nil, nil)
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
}

func TestRetainedRecordRefusesAbsentSelection(t *testing.T) {
	selection := retainedSelection()
	selection.State, selection.Payloads = manifest.SystemExtensionAbsent, nil

	got, err := RetainedRecord(selection, &generation.ExtensionRecords{}, nil)

	if err == nil || errors.Is(err, generation.ErrExtensionRecordsDamaged) || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("RetainedRecord() = %+v, %v; want a refusal that is not damage", got, err)
	}
}

// A node may already run an image that Katl cannot describe. Its record states
// why it has no inventory, which an empty inventory would not.
func TestRecordStatesWhyImageIsNotInventoried(t *testing.T) {
	file := tarEntry{name: "/usr/bin/demo", content: "demo\n"}
	withRecord := func(name, content string) []byte {
		return legacyImage(t, []tarEntry{file, {name: "/usr/lib/extension-release.d/extension-release." + name, content: content}})
	}
	disk := legacyImage(t, []tarEntry{file})
	images := map[string]struct {
		data  []byte
		cause string
	}{
		"truncated disk":           {data: disk[:len(disk)/2]},
		"not an image":             {data: []byte("retained driver image")},
		"bare file system":         {data: inspectionImage(t, []tarEntry{file})},
		"no release record":        {data: disk, cause: "missing release record"},
		"record named for another": {data: withRecord("other", "ID=katlos\n"), cause: "missing release record"},
		"no recognized fields":     {data: withRecord("demo", "# empty\n"), cause: "has no recognized fields"},
		"unparsable record":        {data: withRecord("demo", "ID=\"katlos\n"), cause: `release record "usr/lib/extension-release.d/extension-release.demo"`},
	}
	sources := map[string]func(manifest.SystemExtension, map[string][]byte) (generation.ExtensionEntry, error){
		"new": LegacyRecord,
		"retained without records": func(selection manifest.SystemExtension, payloads map[string][]byte) (generation.ExtensionEntry, error) {
			return RetainedRecord(selection, nil, payloads)
		},
		"retained with admissions only": func(selection manifest.SystemExtension, payloads map[string][]byte) (generation.ExtensionEntry, error) {
			return RetainedRecord(selection, admissionsOnly(), payloads)
		},
	}
	for name, image := range images {
		for source, record := range sources {
			t.Run(name+"/"+source, func(t *testing.T) {
				got, err := record(retainedSelection(), map[string][]byte{"demo.raw": image.data})
				if err != nil {
					t.Fatalf("record = %v", err)
				}

				if got.Record.ArtifactKind != ArtifactKind || len(got.Record.Images) != 1 {
					t.Fatalf("record = %+v, want one %s image", got.Record, ArtifactKind)
				}
				recorded := got.Record.Images[0]
				if recorded.FileName != "demo.raw" || recorded.Class != extensionrecord.Sysext || recorded.Paths != nil || recorded.ReleaseRecord != nil {
					t.Fatalf("image = %+v, want an uninventoried sysext", recorded)
				}
				if recorded.Uninventoried == "" || !strings.Contains(recorded.Uninventoried, image.cause) {
					t.Fatalf("cause = %q, want %q", recorded.Uninventoried, image.cause)
				}
			})
		}
	}
}

func TestCandidateRecordsTakesEachSelectionFromItsSource(t *testing.T) {
	image := demoImage(t)
	payloads := map[string][]byte{"sha256:" + strings.Repeat("3", 64): image}
	kept := retainedSelection()
	// The same payload selected from another bundle is a new selection.
	replaced := retainedSelection()
	replaced.BundleManifestDigest = "sha256:" + strings.Repeat("7", 64)
	removed := retainedSelection()
	removed.State, removed.Payloads = manifest.SystemExtensionAbsent, nil
	source := SourceGeneration{ID: "7", Selections: []manifest.SystemExtension{kept}, Records: &generation.ExtensionRecords{Extensions: []generation.ExtensionEntry{storedEntry()}}}

	got, err := CandidateRecords([]manifest.SystemExtension{kept}, source, payloads, Runtime{})
	if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], storedEntry()) {
		t.Fatalf("CandidateRecords(kept) = %+v, %v; want the stored record", got, err)
	}

	got, err = CandidateRecords([]manifest.SystemExtension{replaced}, source, payloads, Runtime{})
	if err != nil || len(got) != 1 || got[0].BundleManifestDigest != replaced.BundleManifestDigest || got[0].Record.ArtifactKind != "katl.system-extension.v1" {
		t.Fatalf("CandidateRecords(replaced) = %+v, %v; want a record of the new selection", got, err)
	}

	got, err = CandidateRecords([]manifest.SystemExtension{removed}, source, nil, Runtime{})
	if err != nil || len(got) != 0 {
		t.Fatalf("CandidateRecords(removed) = %+v, %v; want no records", got, err)
	}
}

// A kept selection that the source's records do not describe is damage, and the
// refusal gives the way out.
func TestCandidateRecordsRefusesKeptSelectionWithoutItsRecord(t *testing.T) {
	image := demoImage(t)
	selection := retainedSelection()
	source := SourceGeneration{Node: "cp-1", ID: "7", Selections: []manifest.SystemExtension{selection}, Records: &generation.ExtensionRecords{Extensions: []generation.ExtensionEntry{otherEntry("sha256:" + strings.Repeat("9", 64))}}}

	got, err := CandidateRecords([]manifest.SystemExtension{selection}, source, map[string][]byte{"sha256:" + strings.Repeat("3", 64): image}, Runtime{})

	if !errors.Is(err, generation.ErrExtensionRecordsDamaged) {
		t.Fatalf("CandidateRecords() = %+v, %v; want damaged records", got, err)
	}
	for _, want := range []string{
		"generation 7",
		"katlctl node generations list cp-1 --config cluster.yaml",
		"katlctl node generations select GENERATION cp-1 --config cluster.yaml",
		"katlctl node reboot cp-1 --config cluster.yaml",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("CandidateRecords() = %v, want %q", err, want)
		}
	}
}

func TestCandidateAdmissionsKeepsRecordsThatStillBind(t *testing.T) {
	policy := extensionprovenance.Policy{Provenance: extensionprovenance.Report}
	digest, err := policy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	selected := retainedSelection()
	selected.Release = ""
	selected.Bundle = retainedRepository + "@" + selected.OCIManifestDigest
	stored := extensionprovenance.Record{
		Repository: selected.Repository(), OCIManifestDigest: selected.OCIManifestDigest, PolicyDigest: digest,
		Verdict: extensionprovenance.Unsigned, AttestationsListed: true,
		Writer: extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "2026.11.1"},
	}
	supplied := stored
	supplied.Writer.KatlVersion = "2026.12.0"
	moved := selected
	moved.OCIManifestDigest = "sha256:" + strings.Repeat("8", 64)
	gone := selected
	gone.State = manifest.SystemExtensionAbsent
	source := SourceGeneration{Records: &generation.ExtensionRecords{Admissions: []extensionprovenance.Record{stored}}}

	for name, tc := range map[string]struct {
		selection manifest.SystemExtension
		policy    extensionprovenance.Policy
		supplied  []extensionprovenance.Record
		want      []extensionprovenance.Record
	}{
		"kept":           {selected, policy, nil, []extensionprovenance.Record{stored}},
		"replaced":       {selected, policy, []extensionprovenance.Record{supplied}, []extensionprovenance.Record{supplied}},
		"other manifest": {moved, policy, nil, nil},
		"removed":        {gone, policy, nil, nil},
		"other policy":   {selected, extensionprovenance.Policy{Provenance: extensionprovenance.Required}, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			node := manifest.NodeConfig{SystemExtensions: []manifest.SystemExtension{tc.selection}, SystemExtensionPolicy: tc.policy}

			got, err := CandidateAdmissions(node, source, tc.supplied)

			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("CandidateAdmissions() = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}
