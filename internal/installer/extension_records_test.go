package installer

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestMain(m *testing.M) {
	generation.SetWriterVersion("2026.12.1")
	os.Exit(m.Run())
}

const demoRepository = "registry.example/katl/extensions/demo"

func TestInstallRecordsSelectedExtensions(t *testing.T) {
	image := legacyExtensionImage(t)
	install, selection := demoExtensionInstall(t, image)
	admission := demoAdmission(t, selection)
	install.SystemExtensionAdmissions = []extensionprovenance.Record{admission}
	advertiser := selectManagedEndpoint(t, install)

	if err := NewRunner(PreseededManifestPlan(), install).Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	records, err := generation.ReadExtensionRecords(install.TargetRoot, "0")
	if err != nil {
		t.Fatalf("ReadExtensionRecords() = %v", err)
	}
	want := []generation.ExtensionEntry{{
		Repository:           demoRepository,
		OCIManifestDigest:    selection.OCIManifestDigest,
		BundleManifestDigest: selection.BundleManifestDigest,
		Payloads: []generation.ExtensionPayload{{
			FileName: "demo.raw", Role: "systemd-sysext",
			SHA256: strings.TrimPrefix(selection.Payloads[0].Digest, "sha256:"),
		}},
		Record: extensionfacts.Record{ArtifactKind: "katl.system-extension.v1", Images: []extensionfacts.Image{{
			FileName: "demo.raw", Class: "sysext",
			ReleaseRecord: extensionrecord.Record{"ID": "katlos"},
			Paths: pathinventory.Inventory{
				"usr":                         {Type: "directory"},
				"usr/lib":                     {Type: "directory"},
				"usr/lib/extension-release.d": {Type: "directory"},
				"usr/lib/extension-release.d/extension-release.demo": {Type: "file"},
			},
		}}},
	}}
	if !reflect.DeepEqual(records.Extensions, want) {
		t.Fatalf("records = %+v, want %+v", records.Extensions, want)
	}
	if len(records.Admissions) != 1 || records.Admissions[0].OCIManifestDigest != admission.OCIManifestDigest {
		t.Fatalf("admissions = %+v, want %+v", records.Admissions, admission)
	}
	assertLayer(t, install.TargetRoot, "0", advertiser)
}

// selectManagedEndpoint makes install select the endpoint advertiser and
// returns the digest of the image its payload carries.
func selectManagedEndpoint(t *testing.T, install *Context) string {
	t.Helper()
	data, err := os.ReadFile(install.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	const role = `"systemRole": "control-plane"`
	managed := strings.Replace(string(data), role, role+`, "controlPlaneEndpoint": {"host": "192.0.2.10", "advertisement": {"vip": "192.0.2.10"}}`, 1)
	if err := os.WriteFile(install.ManifestPath, []byte(managed), 0o600); err != nil {
		t.Fatal(err)
	}

	image := extensionimagetest.KatlSysext(t, "katl-endpoint-advertiser")
	payload := &install.KatlosResolver.(*recordingKatlosResolver).payload
	component := payload.EndpointAdvertiser
	writePayloadComponent(t, payload.Root, component.Path, image)
	payload.EndpointAdvertiser = payloadComponent(component.Name, component.Role, component.Path, image)
	return payload.EndpointAdvertiser.SHA256
}

// The attachment a generation gets depends on whether the runtime that boots it
// reads an image recorded without an inventory.
func TestInstallRecordsForTheSelectedRuntime(t *testing.T) {
	declaring := map[string]string{targetfacts.RecordPath: fmt.Sprintf(`{"schemaVersion":2,"capabilities":{"node":[%q]}}`, targetfacts.ExtensionRecordsV2Capability)}
	for _, test := range []struct {
		name  string
		holds map[string]string
		// unreadable and bare select an image that the record reader rejects.
		unreadable bool
		bare       bool
		version    int
		entries    int
	}{
		{name: "older runtime, image without an inventory", unreadable: true, version: 1},
		{name: "declaring runtime, image without an inventory", holds: declaring, unreadable: true, version: 2, entries: 1},
		{name: "declaring runtime, bare file system", holds: declaring, bare: true, version: 2, entries: 1},
		{name: "older runtime, inventoried image", version: 1, entries: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			image := legacyExtensionImage(t)
			if test.unreadable {
				image = []byte("not an image")
			}
			if test.bare {
				image = extensionFileSystem(t)
			}
			install, selection := demoExtensionInstall(t, image)
			declareRuntime(t, install, test.holds)
			install.SystemExtensionAdmissions = []extensionprovenance.Record{demoAdmission(t, selection)}

			if err := NewRunner(PreseededManifestPlan(), install).Run(context.Background()); err != nil {
				t.Fatalf("Run() error = %v", err)
			}

			directory, err := generation.GenerationDir(install.TargetRoot, "0")
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(directory, "extensions.json"))
			if err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				RecordVersion int `json:"recordVersion"`
			}
			if err := json.Unmarshal(data, &envelope); err != nil {
				t.Fatal(err)
			}
			records, err := generation.ReadExtensionRecords(install.TargetRoot, "0")
			if err != nil {
				t.Fatalf("ReadExtensionRecords() = %v", err)
			}
			if envelope.RecordVersion != test.version || len(records.Extensions) != test.entries || !reflect.DeepEqual(records.Admissions, install.SystemExtensionAdmissions) {
				t.Fatalf("recordVersion %d, records %+v; want recordVersion %d with %d entries and the admissions", envelope.RecordVersion, records, test.version, test.entries)
			}
			if (test.unreadable || test.bare) && test.entries == 1 && records.Extensions[0].Record.Images[0].Uninventoried == "" {
				t.Fatalf("entry = %+v, want the reason it has no inventory", records.Extensions[0])
			}
		})
	}
}

func TestInstallRefusesPayloadNameWithoutRawBeforeDiskChange(t *testing.T) {
	install, _ := demoExtensionInstall(t, legacyExtensionImage(t))
	// The manifest and the supplied payload name it alike.
	manifestData, err := os.ReadFile(install.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(install.ManifestPath, bytes.ReplaceAll(manifestData, []byte(`"demo.raw"`), []byte(`"demo"`)), 0o644); err != nil {
		t.Fatal(err)
	}
	install.SystemExtensionPayloads[0].Ref.Name = "demo"

	err = NewRunner(PreseededManifestPlan(), install).Run(context.Background())

	if err == nil || !strings.Contains(err.Error(), demoRepository) || !strings.Contains(err.Error(), "Remove it from systemExtensions") {
		t.Fatalf("Run() error = %v, want the extension and the next step", err)
	}
	statuses := install.Store.(*MemoryStateStore).Statuses
	if statuses[len(statuses)-1].DestructiveMutation {
		t.Fatalf("status = %#v, want no destructive mutation", statuses[len(statuses)-1])
	}
}

// assertLayer checks that generation id records the path inventory of the Katl
// image with digest.
func assertLayer(t *testing.T, root, id, digest string) {
	t.Helper()
	records, err := generation.ReadExtensionRecords(root, id)
	if err != nil {
		t.Fatalf("ReadExtensionRecords(%s) error = %v", id, err)
	}
	if records != nil {
		for _, layer := range records.Layers {
			if layer.SHA256 != digest {
				continue
			}
			if _, ok := layer.Image.Paths["usr/bin/kubelet"]; !ok {
				t.Fatalf("generation %s layer %s paths = %v, want usr/bin/kubelet", id, digest, layer.Image.Paths)
			}
			return
		}
	}
	t.Fatalf("generation %s records = %+v, want a layer for %s", id, records, digest)
}

// demoExtensionInstall is an install of an explicitly selected runtime image
// with one extension whose payload is data.
func demoExtensionInstall(t *testing.T, data []byte) (*Context, manifest.SystemExtension) {
	t.Helper()
	sum := sha256.Sum256(data)
	ref := manifest.SystemExtensionPayloadRef{
		Name: "demo.raw", Role: "systemd-sysext", MediaType: "application/vnd.katl.sysext.raw", Digest: "sha256:" + hex.EncodeToString(sum[:]), SizeBytes: int64(len(data)),
	}
	selection := manifest.SystemExtension{
		Bundle:                     demoRepository + ":v1@sha256:" + strings.Repeat("1", 64),
		OCIManifestDigest:          "sha256:" + strings.Repeat("1", 64),
		BundleManifestDigest:       "sha256:" + strings.Repeat("2", 64),
		ArtifactVersion:            "v1",
		PayloadVersion:             "v1",
		Architecture:               "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		Payloads:                   []manifest.SystemExtensionPayloadRef{ref},
	}
	extensions, err := json.Marshal([]manifest.SystemExtension{selection})
	if err != nil {
		t.Fatal(err)
	}
	payload, contents := writeInstallPayload(t)
	targetRoot := t.TempDir()
	return &Context{
		ManifestPath:   writeManifestWithNode(t, `, "systemExtensions": `+string(extensions)+`, "kubernetes": {"kubeadm": {"configRef": "control-plane"}}, "bootstrap": {"kubernetesBundle": "ghcr.io/katl-dev/kubernetes:v1.34.8-katl.1@sha256:`+strings.Repeat("1", 64)+`"}`),
		TargetRoot:     targetRoot,
		Commands:       &recordingOutputRunner{},
		Store:          &MemoryStateStore{},
		KatlosResolver: &recordingKatlosResolver{payload: payload},
		Discovery: &sequenceDiscoverySource{facts: []discovery.HardwareFacts{
			planningFacts(), planningFacts(), planningFacts(), planningFacts(),
			partitionedFacts(), appliedLayoutFacts(targetRoot),
		}},
		RootSlotTarget:          newRunnerRootSlot(len(contents.runtime) + 4096),
		KubeadmConfigs:          kubeadmPlans(),
		IdentityRandom:          bytes.NewReader([]byte("0123456789abcdef")),
		Chown:                   func(string, int, int) error { return nil },
		SystemExtensionPayloads: []configapply.SystemExtensionPayload{{Ref: ref, Data: data}},
	}, selection
}

func demoAdmission(t *testing.T, selection manifest.SystemExtension) extensionprovenance.Record {
	t.Helper()
	policy, err := extensionprovenance.Policy{}.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	return extensionprovenance.Record{
		Repository: demoRepository, OCIManifestDigest: selection.OCIManifestDigest, PolicyDigest: policy,
		Verdict: extensionprovenance.Unsigned, AttestationsListed: true,
		Writer:     extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "2026.12.1"},
		Identities: []extensionprovenance.Identity{}, Evidence: []extensionprovenance.Evidence{},
	}
}

// declareRuntime makes the selected runtime root a file system that holds holds.
func declareRuntime(t *testing.T, install *Context, holds map[string]string) {
	t.Helper()
	if holds == nil {
		return
	}
	data, err := os.ReadFile(workstationtest.SquashFS(t, holds))
	if err != nil {
		t.Fatal(err)
	}
	resolver := install.KatlosResolver.(*recordingKatlosResolver)
	writePayloadComponent(t, resolver.payload.Root, resolver.payload.Runtime.Path, data)
	resolver.payload.Runtime = payloadComponent("runtime-root", katlosimage.ComponentRuntimeRoot, resolver.payload.Runtime.Path, data)
	install.RootSlotTarget = newRunnerRootSlot(len(data) + 4096)
}

// legacyExtensionImage is extensionFileSystem as the root partition of a disk.
func legacyExtensionImage(t *testing.T) []byte {
	t.Helper()
	root := extensionFileSystem(t)
	const sector, first = 4096, 16
	last := first + int64(len(root)+sector-1)/sector - 1
	// The backup partition array and header follow the root partition.
	disk := workstationtest.GPTImage(t, sector, last+6, []workstationtest.GPTPartition{
		{Type: workstationtest.GPTRootX86_64, First: first, Last: uint64(last)},
	}, nil)
	copy(disk[first*sector:], root)
	return disk
}

// extensionFileSystem is a sysext file system that holds only its release
// record.
func extensionFileSystem(t *testing.T) []byte {
	t.Helper()
	var entries bytes.Buffer
	writer := tar.NewWriter(&entries)
	const record = "usr/lib/extension-release.d/extension-release.demo"
	for _, dir := range []string{"usr", "usr/lib", path.Dir(record)} {
		if err := writer.WriteHeader(&tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.WriteHeader(&tar.Header{Name: record, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len("ID=katlos\n"))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("ID=katlos\n")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "root.erofs")
	if err := extensionimage.MakeImage(t.Context(), workstationtest.Tool(t, "mkfs.erofs"), file, &entries); err != nil {
		t.Fatal(err)
	}
	root, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestInstallRefusesUnverifiedExtensionBeforeWritingDisks(t *testing.T) {
	install, _ := demoExtensionInstall(t, legacyExtensionImage(t))
	data, err := os.ReadFile(install.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	required := strings.Replace(string(data), `"systemExtensions":`, `"systemExtensionPolicy": {"provenance": "required"}, "systemExtensions":`, 1)
	if err := os.WriteFile(install.ManifestPath, []byte(required), 0o600); err != nil {
		t.Fatal(err)
	}

	err = NewRunner(PreseededManifestPlan(), install).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "requires verified provenance") {
		t.Fatalf("Run() error = %v, want a refusal", err)
	}
	if slices.Contains(install.Completed, PrepareDisk) {
		t.Fatalf("refused after preparing the disk: %v", install.Completed)
	}
}

func TestInstallWarnsAboutLegacyBundle(t *testing.T) {
	install, selection := demoExtensionInstall(t, legacyExtensionImage(t))
	install.SystemExtensionAdmissions = []extensionprovenance.Record{demoAdmission(t, selection)}
	payload := install.KatlosResolver.(*recordingKatlosResolver).payload
	flavourName, err := flavour.Normalize(payload.Index.Flavour)
	if err != nil {
		t.Fatal(err)
	}
	facts := targetfacts.Facts{
		SchemaVersion: 3,
		Architecture:  payload.Index.Architecture,
		Kernel:        targetfacts.Kernel{Flavour: flavourName, Release: "6.12.0"},
		Policy:        targetfacts.Policy{LegacyAcceptanceRule: "accept-and-warn", LegacyRefusalSeries: "2030.2"},
	}
	if release := payload.Index.ExtensionRelease; release != nil {
		facts.Kernel.Release = release.Target.Kernel.Release
	}
	metadata, err := json.Marshal(map[string]any{"sha256": payload.Runtime.SHA256, "targetFacts": facts})
	if err != nil {
		t.Fatal(err)
	}
	writePayloadComponent(t, payload.Root, katlosimage.RuntimeMetadataPath, metadata)

	if err := NewRunner(PreseededManifestPlan(), install).Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	warnings := install.Store.(*MemoryStateStore).Warnings
	if len(warnings) != 1 || !strings.Contains(warnings[0], "2030.2") {
		t.Fatalf("final install warnings = %q, want the legacy bundle warning", warnings)
	}
}
