package generation

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation/generationtest"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const (
	testSharedPayloadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testOCIDigestA       = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testOCIDigestB       = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	testBundleDigestA    = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	testBundleDigestB    = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
)

func useWriterVersion(t *testing.T, version string) {
	t.Helper()
	previous := WriterVersion()
	SetWriterVersion(version)
	t.Cleanup(func() { SetWriterVersion(previous) })
}

func testExtensionEntry(repository, oci, bundle, requiredClass string) ExtensionEntry {
	return ExtensionEntry{
		Repository:           repository,
		OCIManifestDigest:    oci,
		BundleManifestDigest: bundle,
		Payloads:             []ExtensionPayload{{FileName: "demo.raw", Role: "systemd-sysext", SHA256: testSharedPayloadSHA}},
		Record: extensionfacts.Record{
			ArtifactKind: "katl.system-extension.v3",
			Requires:     []extensionfacts.Requirement{{Kind: "path-class", Comparison: "provided", Operand: json.RawMessage(`"` + requiredClass + `"`)}},
			Images:       []extensionfacts.Image{testLayer(testSharedPayloadSHA, "demo.raw", kubeletPaths()).Image},
		},
	}
}

// writeTestGeneration publishes a generation and returns its spec and directory.
// Nil extensions give one whose writer predates attachments.
func writeTestGeneration(t *testing.T, root, id string, extensions *ExtensionRecords) (GenerationSpec, string) {
	t.Helper()
	spec := SpecFromRecord(abRecord(t, id, "root-a", "11111111-2222-3333-4444-555555555555", "0.1.0", "v1.36.1", time.Date(2026, 6, 10, 8, 0, 0, 0, time.UTC)))
	status, err := NewGenerationStatus(spec, CommitStateCommitted, BootStateGood, HealthStateHealthy, time.Date(2026, 6, 10, 8, 5, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NewGenerationStatus() error = %v", err)
	}
	var records ExtensionRecords
	if extensions != nil {
		records = *extensions
	}
	if err := WriteGeneration(root, spec, status, records); err != nil {
		t.Fatalf("WriteGeneration(%s) error = %v", id, err)
	}
	dir, err := GenerationDir(root, id)
	if err != nil {
		t.Fatalf("GenerationDir() error = %v", err)
	}
	if extensions == nil {
		generationtest.PredateAttachments(t, dir)
	}
	return spec, dir
}

// specWriter reads writtenBy.katlVersion from spec.json without the package's
// own decoder.
func specWriter(t *testing.T, dir string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "spec.json"))
	if err != nil {
		t.Fatalf("read spec.json: %v", err)
	}
	var envelope struct {
		WrittenBy *struct {
			KatlVersion string `json:"katlVersion"`
		} `json:"writtenBy"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatalf("decode spec.json: %v", err)
	}
	if envelope.WrittenBy == nil {
		return "", false
	}
	return envelope.WrittenBy.KatlVersion, true
}

func TestWriteGenerationStatesWriterAndAttachment(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()

	_, dir := writeTestGeneration(t, root, "empty-records", &ExtensionRecords{})

	if version, ok := specWriter(t, dir); !ok || version != "2026.11.9" {
		t.Fatalf("spec: writtenBy = %q, %v; want 2026.11.9", version, ok)
	}
	if _, err := os.Stat(filepath.Join(dir, "extensions.json")); err != nil {
		t.Fatalf("attachment of a generation written with empty records: %v", err)
	}
}

func TestWriteGenerationRefusesRecordsWithoutWriterVersion(t *testing.T) {
	useWriterVersion(t, "")
	root := t.TempDir()
	spec := SpecFromRecord(abRecord(t, "gen-unversioned", "root-a", "11111111-2222-3333-4444-555555555555", "0.1.0", "v1.36.1", time.Date(2026, 6, 10, 8, 0, 0, 0, time.UTC)))
	status, err := NewGenerationStatus(spec, CommitStateCommitted, BootStateGood, HealthStateHealthy, time.Date(2026, 6, 10, 8, 5, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NewGenerationStatus() error = %v", err)
	}

	err = WriteGeneration(root, spec, status, ExtensionRecords{})

	if !errors.Is(err, ErrWriterVersionUnset) {
		t.Fatalf("WriteGeneration() error = %v, want ErrWriterVersionUnset", err)
	}
	dir, _ := GenerationDir(root, spec.GenerationID)
	for _, name := range []string{"spec.json", "status.json", "extensions.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s written despite the refusal: %v", name, err)
		}
	}
}

func TestExtensionRecordsStripAttachment(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	records := &ExtensionRecords{Extensions: []ExtensionEntry{testExtensionEntry("registry.example/ext/demo", testOCIDigestA, testBundleDigestA, "systemd.units")}}
	_, newDir := writeTestGeneration(t, root, "new", records)
	_, legacyDir := writeTestGeneration(t, root, "legacy", nil)

	for _, dir := range []string{newDir, legacyDir} {
		if err := os.Remove(filepath.Join(dir, "extensions.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}

	if _, err := ReadExtensionRecords(root, "new"); !errors.Is(err, ErrExtensionRecordsDamaged) {
		t.Fatalf("ReadExtensionRecords(stripped new generation) error = %v, want damaged", err)
	}
	got, err := ReadExtensionRecords(root, "legacy")
	if err != nil || got != nil {
		t.Fatalf("ReadExtensionRecords(generation without writtenBy) = %v, %v; want legacy nil, nil", got, err)
	}
}

func TestExtensionRecordsKeepManifestsSharingPayloadsSeparate(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	first := testExtensionEntry("registry.example/ext/first", testOCIDigestA, testBundleDigestA, "systemd.units")
	second := testExtensionEntry("registry.example/ext/second", testOCIDigestB, testBundleDigestB, "containerd.runtime")
	writeTestGeneration(t, root, "shared", &ExtensionRecords{Extensions: []ExtensionEntry{second, first}})

	got, err := ReadExtensionRecords(root, "shared")
	if err != nil {
		t.Fatalf("ReadExtensionRecords() error = %v", err)
	}

	for _, want := range []ExtensionEntry{first, second} {
		entry, ok := got.Lookup(want.binding())
		if !ok || entry.Repository != want.Repository || string(entry.Record.Requires[0].Operand) != string(want.Record.Requires[0].Operand) {
			t.Fatalf("Lookup(%s) = %+v, %v; want its own record", want.Repository, entry, ok)
		}
	}
	// Equal payload bytes alone, or a single matching manifest digest, never identify a record.
	for name, binding := range map[string]ExtensionBinding{
		"payloads only":                {Payloads: first.Payloads},
		"OCI manifest of another":      {OCIManifestDigest: first.OCIManifestDigest, BundleManifestDigest: second.BundleManifestDigest, Payloads: first.Payloads},
		"bundle manifest of another":   {OCIManifestDigest: second.OCIManifestDigest, BundleManifestDigest: first.BundleManifestDigest, Payloads: first.Payloads},
		"another payload under digest": {OCIManifestDigest: first.OCIManifestDigest, BundleManifestDigest: first.BundleManifestDigest, Payloads: []ExtensionPayload{{FileName: "demo.raw", Role: "systemd-sysext", SHA256: strings.Repeat("b", 64)}}},
	} {
		if entry, ok := got.Lookup(binding); ok {
			t.Fatalf("Lookup(%s) = %+v, want no record", name, entry)
		}
	}
}

func TestReadExtensionRecordsClassifiesAttachment(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	records := &ExtensionRecords{Extensions: []ExtensionEntry{testExtensionEntry("registry.example/ext/demo", testOCIDigestA, testBundleDigestA, "systemd.units")}}

	tests := []struct {
		name string
		// damage rewrites the attachment of generation "gen" or the spec beside it.
		damage      func(t *testing.T, root, dir string)
		unsupported bool
	}{
		{name: "genuine", damage: func(*testing.T, string, string) {}},
		{name: "lower format", damage: func(t *testing.T, _, dir string) {
			rewriteAttachment(t, dir, func(attachment map[string]any) { attachment["format"] = 0 })
		}},
		{name: "another generation's attachment", damage: func(t *testing.T, root, dir string) {
			_, otherDir := writeTestGeneration(t, root, "other", records)
			data, err := os.ReadFile(filepath.Join(otherDir, "extensions.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "extensions.json"), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "stale spec digest", damage: func(t *testing.T, _, dir string) {
			rewriteAttachment(t, dir, func(attachment map[string]any) { attachment["specDigest"] = testOCIDigestA })
		}},
		{name: "invalid entry", damage: func(t *testing.T, _, dir string) {
			rewriteAttachment(t, dir, func(attachment map[string]any) {
				attachment["extensions"].([]any)[0].(map[string]any)["ociManifestDigest"] = "sha256:short"
			})
		}},
		{name: "wrong image class for the payload role", damage: func(t *testing.T, _, dir string) {
			rewriteAttachment(t, dir, func(attachment map[string]any) {
				entry := attachment["extensions"].([]any)[0].(map[string]any)
				record := entry["record"].(map[string]any)
				record["images"].([]any)[0].(map[string]any)["class"] = "confext"
			})
		}},
		{name: "unknown field at a supported recordVersion", damage: func(t *testing.T, _, dir string) {
			rewriteAttachment(t, dir, func(attachment map[string]any) { attachment["addedByNewerWriter"] = true })
		}},
		{name: "not an envelope", damage: func(t *testing.T, _, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "extensions.json"), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "attachment beside a spec that predates them", damage: func(t *testing.T, root, dir string) {
			writeLegacySpecWithAttachment(t, root, dir)
		}},
		{name: "unknown recordVersion", unsupported: true, damage: func(t *testing.T, _, dir string) {
			path := filepath.Join(dir, "extensions.json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, bytes.Replace(data, []byte(`"recordVersion": 1`), []byte(`"recordVersion": 3`), 1), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			_, dir := writeTestGeneration(t, root, "gen", records)
			test.damage(t, root, dir)

			got, err := ReadExtensionRecords(root, "gen")

			switch {
			case test.name == "genuine":
				if err != nil || got == nil || len(got.Extensions) != 1 {
					t.Fatalf("ReadExtensionRecords() = %+v, %v; want the genuine record", got, err)
				}
			case test.unsupported:
				if !errors.Is(err, persistedrecord.ErrUnsupportedRecord) || errors.Is(err, ErrExtensionRecordsDamaged) {
					t.Fatalf("ReadExtensionRecords() error = %v, want ErrUnsupportedRecord and not damage", err)
				}
			default:
				if !errors.Is(err, ErrExtensionRecordsDamaged) || errors.Is(err, persistedrecord.ErrUnsupportedRecord) {
					t.Fatalf("ReadExtensionRecords() = %+v, %v; want damage and not ErrUnsupportedRecord", got, err)
				}
			}
			// The generation itself stays readable, so rollback never depends on its attachment.
			if _, _, err := ReadGeneration(root, "gen"); err != nil {
				t.Fatalf("ReadGeneration() error = %v", err)
			}
		})
	}
}

// A release that predates an image without an inventory, or the content of a
// hooked file, reads only recordVersion 1, so only an attachment that holds one
// may state a higher version, and no other record changes its version.
func TestExtensionRecordsVersionFollowsTheSchema(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	inventoried := testExtensionEntry("registry.example/ext/demo", testOCIDigestA, testBundleDigestA, "systemd.units")
	uninventoried := testExtensionEntry("registry.example/ext/demo", testOCIDigestA, testBundleDigestA, "systemd.units")
	uninventoried.Record.Images[0].Paths, uninventoried.Record.Images[0].ReleaseRecord = nil, nil
	uninventoried.Record.Images[0].Uninventoried = "no GPT partition table"

	recordVersion := func(dir, file string) int {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		var envelope struct {
			RecordVersion int `json:"recordVersion"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.RecordVersion
	}
	_, plain := writeTestGeneration(t, root, "plain", &ExtensionRecords{Extensions: []ExtensionEntry{inventoried}})
	_, dir := writeTestGeneration(t, root, "gen", &ExtensionRecords{Extensions: []ExtensionEntry{uninventoried}})

	if got := recordVersion(plain, "extensions.json"); got != 1 {
		t.Fatalf("inventoried attachment recordVersion = %d, want 1", got)
	}
	if got := recordVersion(dir, "extensions.json"); got != 2 {
		t.Fatalf("uninventoried attachment recordVersion = %d, want 2", got)
	}
	if got := recordVersion(dir, "spec.json"); got != 1 {
		t.Fatalf("spec recordVersion = %d, want 1", got)
	}
	records, err := ReadExtensionRecords(root, "gen")
	if err != nil || records == nil || !reflect.DeepEqual(records.Extensions, []ExtensionEntry{uninventoried}) {
		t.Fatalf("ReadExtensionRecords() = %+v, %v; want the uninventoried record", records, err)
	}

	path := filepath.Join(dir, "extensions.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(data, []byte(`"recordVersion": 2`), []byte(`"recordVersion": 1`), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadExtensionRecords(root, "gen"); !errors.Is(err, ErrExtensionRecordsDamaged) {
		t.Fatalf("ReadExtensionRecords() of a version 1 attachment with version 2 fields = %v, want damage", err)
	}
}

func rewriteAttachment(t *testing.T, dir string, edit func(attachment map[string]any)) {
	t.Helper()
	path := filepath.Join(dir, "extensions.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	edit(envelope["payload"].(map[string]any))
	data, err = json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeLegacySpecWithAttachment replaces the spec of dir with one that states no
// writer, keeping the attachment.
func writeLegacySpecWithAttachment(t *testing.T, root, dir string) {
	t.Helper()
	spec, _, err := ReadGeneration(root, filepath.Base(dir))
	if err != nil {
		t.Fatal(err)
	}
	data, err := marshalRecordEnvelope(GenerationSpecRecordType, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "spec.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWriteGenerationExtensionRecordsAreImmutable(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	first := testExtensionEntry("registry.example/ext/first", testOCIDigestA, testBundleDigestA, "systemd.units")
	second := testExtensionEntry("registry.example/ext/second", testOCIDigestB, testBundleDigestB, "containerd.runtime")
	records := &ExtensionRecords{Extensions: []ExtensionEntry{first, second}}
	root := t.TempDir()
	spec, dir := writeTestGeneration(t, root, "gen", records)
	status, err := NewGenerationStatus(spec, CommitStateCommitted, BootStateGood, HealthStateHealthy, time.Date(2026, 6, 10, 8, 5, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "extensions.json"))
	if err != nil {
		t.Fatal(err)
	}

	if err := WriteGeneration(root, spec, status, ExtensionRecords{Extensions: []ExtensionEntry{second, first}}); err != nil {
		t.Fatalf("repeating the write with the same records in another order: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(dir, "extensions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("repeating the write changed the attachment:\n%s\nbecame\n%s", before, after)
	}

	changed := testExtensionEntry("registry.example/ext/first", testOCIDigestA, testBundleDigestA, "cni.plugin")
	for name, other := range map[string]ExtensionRecords{
		"other records":   {Extensions: []ExtensionEntry{changed, second}},
		"no records":      {},
		"fewer extension": {Extensions: []ExtensionEntry{first}},
	} {
		err := WriteGeneration(root, spec, status, other)
		if err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("WriteGeneration(%s) error = %v, want immutable", name, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dir, "extensions.json")); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("refused writes changed the attachment: %v", err)
	}

	// A generation published without records cannot gain them later.
	legacy, _ := writeTestGeneration(t, root, "legacy", nil)
	legacyStatus, err := NewGenerationStatus(legacy, CommitStateCommitted, BootStateGood, HealthStateHealthy, time.Date(2026, 6, 10, 8, 5, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteGeneration(root, legacy, legacyStatus, *records); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("WriteGeneration(records onto a generation without them) error = %v, want immutable", err)
	}
}

func TestWriteGenerationCompletesInterruptedPublicationWithAttachment(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	records := &ExtensionRecords{Extensions: []ExtensionEntry{testExtensionEntry("registry.example/ext/demo", testOCIDigestA, testBundleDigestA, "systemd.units")}}
	root := t.TempDir()
	spec, dir := writeTestGeneration(t, root, "gen", records)
	status, err := NewGenerationStatus(spec, CommitStateCommitted, BootStateGood, HealthStateHealthy, time.Date(2026, 6, 10, 8, 5, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	// The attachment is durable before the spec, so an interrupted publication
	// leaves it behind without a spec or status.
	for _, name := range []string{"spec.json", "status.json"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	if err := WriteGeneration(root, spec, status, *records); err != nil {
		t.Fatalf("WriteGeneration() retry error = %v", err)
	}

	got, err := ReadExtensionRecords(root, "gen")
	if err != nil || got == nil || len(got.Extensions) != 1 {
		t.Fatalf("ReadExtensionRecords() = %+v, %v after the retry", got, err)
	}
}

// A released agent reads a generation through spec.json and status.json alone,
// decoding each envelope strictly, and removes a generation by renaming its
// directory. The attachment must not disturb either. Released binaries are not
// available to a hermetic unit test, so this exercises those two paths; the
// released-agent journey belongs to the release that first writes records.
func TestGenerationWithAttachmentStaysReadableToReleasedAgents(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	records := &ExtensionRecords{Extensions: []ExtensionEntry{testExtensionEntry("registry.example/ext/demo", testOCIDigestA, testBundleDigestA, "systemd.units")}}
	spec, dir := writeTestGeneration(t, root, "gen", records)

	// The envelope as every released agent declares it, decoded strictly.
	type releasedEnvelope struct {
		RecordType    string `json:"recordType"`
		RecordVersion int    `json:"recordVersion"`
		WrittenBy     *struct {
			KatlVersion      string `json:"katlVersion,omitempty"`
			RuntimeInterface string `json:"runtimeInterface,omitempty"`
		} `json:"writtenBy,omitempty"`
		WrittenAt *time.Time      `json:"writtenAt,omitempty"`
		Payload   json.RawMessage `json:"payload"`
	}
	for _, name := range []string{"spec.json", "status.json"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		var envelope releasedEnvelope
		if err := decoder.Decode(&envelope); err != nil {
			t.Fatalf("released strict decode of %s: %v", name, err)
		}
	}

	items, err := readManagedGenerations(root)
	if err != nil || len(items) != 1 || items[0].Spec.GenerationID != spec.GenerationID {
		t.Fatalf("enumerating generations = %+v, %v", items, err)
	}
	if err := remove(root, spec); err != nil {
		t.Fatalf("remove() error = %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed generation directory: %v", err)
	}
}

func TestSetWriterVersionHasOneCallerPerBinary(t *testing.T) {
	allowlist := []bootTargetAllowance{
		{"cmd/katlc/main.go", "main: uses SetWriterVersion", "the agent states its release"},
		{"cmd/katlos-install/main.go", "main: uses SetWriterVersion", "the installer states its release"},
		{"cmd/katl-generation-activate/main.go", "main: uses SetWriterVersion", "the activator writes generations through the agent package and states its release"},
		{"internal/vmtest/extension_fixture.go", "recordAsDevelopment: uses SetWriterVersion", "the VM fixture writes a test guest's records as a development build"},
		{"internal/vmtest/testcmd/configapply-smoke/main.go", "main: uses SetWriterVersion", "the test-only apply command writes generations"},
	}
	for _, problem := range ownershipProblems(t, nil, referenceViolations([]string{"SetWriterVersion"}, nil), allowlist) {
		t.Error(problem)
	}
}

func TestGenerationSpecHasOneEncoder(t *testing.T) {
	allowlist := []bootTargetAllowance{
		{"internal/generation/split.go", "WriteSplitRecords: uses GenerationSpecRecordType", "the one encoder of a spec"},
		{"internal/generation/split.go", "readWrittenGenerationSpecFile: uses GenerationSpecRecordType", "decodes a spec"},
		{"internal/generation/extension_records.go", "marshalExtensionRecords: uses ExtensionRecordsRecordType", "encodes the attachment for WriteSplitRecords"},
		{"internal/generation/extension_records.go", "ReadExtensionRecords: uses ExtensionRecordsRecordType", "decodes the attachment"},
	}
	names := []string{"GenerationSpecRecordType", "ExtensionRecordsRecordType"}
	for _, problem := range ownershipProblems(t, nil, referenceViolations(names, nil), allowlist) {
		t.Error(problem)
	}
}

func TestWriteGenerationAdmissions(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	spec := SpecFromRecord(abRecord(t, "admissions", "root-a", "11111111-2222-3333-4444-555555555555", "0.1.0", "v1.36.1", time.Date(2026, 9, 19, 12, 0, 0, 0, time.UTC)))
	status, err := NewGenerationStatus(spec, CommitStateCandidate, BootStatePending, HealthStateUnknown, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	policyDigest, err := (extensionprovenance.Policy{}).Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	first := extensionprovenance.Record{
		Repository: "first.example/extension", OCIManifestDigest: testOCIDigestA, PolicyDigest: policyDigest,
		Verdict: extensionprovenance.Unsigned, AttestationsListed: true,
		Writer:     extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "2026.11.1"},
		Identities: []extensionprovenance.Identity{}, Evidence: []extensionprovenance.Evidence{},
	}
	second := first
	second.Repository = "second.example/extension"
	dir, err := GenerationDir(root, spec.GenerationID)
	if err != nil {
		t.Fatal(err)
	}

	if err := WriteGeneration(root, spec, status, ExtensionRecords{Admissions: []extensionprovenance.Record{first, first}}); err == nil {
		t.Fatal("published duplicate admissions")
	}
	if _, err := os.Stat(filepath.Join(dir, "spec.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spec published before its admissions were accepted: %v", err)
	}

	// The same manifest admitted at two repositories is two admissions.
	if err := WriteGeneration(root, spec, status, ExtensionRecords{Admissions: []extensionprovenance.Record{second, first}}); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadExtensionRecords(root, spec.GenerationID)
	if err != nil || loaded == nil || len(loaded.Admissions) != 2 || loaded.Admissions[0].Repository != first.Repository || loaded.Admissions[1].Repository != second.Repository {
		t.Fatalf("admissions at two repositories: %#v, %v", loaded, err)
	}
	if err := WriteGeneration(root, spec, status, ExtensionRecords{Admissions: []extensionprovenance.Record{first, second}}); err != nil {
		t.Fatalf("repeat publication in another order: %v", err)
	}
	if err := WriteGeneration(root, spec, status, ExtensionRecords{Admissions: []extensionprovenance.Record{first}}); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("published generation allowed an admission to be removed: %v", err)
	}
}

func TestExtensionRecordsKeepHookedFileContent(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	content := []byte("version=3\n")
	sum := sha256.Sum256(content)
	digestOnly := testExtensionEntry("registry.example/ext/demo", testOCIDigestA, testBundleDigestA, "systemd.units")
	digestOnly.Record.HookedFiles = []extensionfacts.HookedFile{{Path: "usr/lib/systemd/system/demo.service", SHA256: hex.EncodeToString(sum[:])}}
	withContent := testExtensionEntry("registry.example/ext/demo", testOCIDigestA, testBundleDigestA, "containerd.runtime")
	withContent.Record.HookedFiles = []extensionfacts.HookedFile{{Path: "etc/containerd/conf.d/50-demo.toml", SHA256: hex.EncodeToString(sum[:]), Content: content}}

	_, plain := writeTestGeneration(t, root, "plain", &ExtensionRecords{Extensions: []ExtensionEntry{digestOnly}})
	_, dir := writeTestGeneration(t, root, "gen", &ExtensionRecords{Extensions: []ExtensionEntry{withContent}})

	read := func(dir string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, "extensions.json"))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if !bytes.Contains(read(plain), []byte(`"recordVersion": 1`)) {
		t.Fatalf("attachment without content = %s, want recordVersion 1", read(plain))
	}
	data := read(dir)
	if !bytes.Contains(data, []byte(`"recordVersion": 2`)) {
		t.Fatalf("attachment with content = %s, want recordVersion 2", data)
	}
	records, err := ReadExtensionRecords(root, "gen")
	if err != nil || records == nil || !reflect.DeepEqual(records.Extensions, []ExtensionEntry{withContent}) {
		t.Fatalf("ReadExtensionRecords() = %+v, %v; want the content back", records, err)
	}

	encode := base64.StdEncoding.EncodeToString
	altered := bytes.Replace(data, []byte(encode(content)), []byte(encode([]byte("version=4\n"))), 1)
	if bytes.Equal(altered, data) {
		t.Fatalf("attachment %s does not hold the content", data)
	}
	if err := os.WriteFile(filepath.Join(dir, "extensions.json"), altered, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadExtensionRecords(root, "gen"); !errors.Is(err, ErrExtensionRecordsDamaged) {
		t.Fatalf("ReadExtensionRecords() of altered content = %v, want damage", err)
	}
}

// A release that reads only recordVersion 1 must not be handed the replacing
// unit, which it cannot decode.
func TestExtensionRecordsKeepReplacers(t *testing.T) {
	useWriterVersion(t, "2026.11.9")
	root := t.TempDir()
	entry := testExtensionEntry("registry.example/ext/chrony", testOCIDigestA, testBundleDigestA, "systemd.units")
	entry.Record.Claims = []extensionfacts.Claim{{Kind: extensionfacts.ReplacesUnitClaim, Name: "systemd-timesyncd.service"}}
	entry.Record.Replacers = map[string]string{"systemd-timesyncd.service": "chronyd.service"}

	_, dir := writeTestGeneration(t, root, "gen", &ExtensionRecords{Extensions: []ExtensionEntry{entry}})

	data, err := os.ReadFile(filepath.Join(dir, "extensions.json"))
	if err != nil || !bytes.Contains(data, []byte(`"recordVersion": 2`)) {
		t.Fatalf("attachment = %s, %v; want recordVersion 2", data, err)
	}
	records, err := ReadExtensionRecords(root, "gen")
	if err != nil || records == nil || !reflect.DeepEqual(records.Extensions, []ExtensionEntry{entry}) {
		t.Fatalf("ReadExtensionRecords() = %+v, %v; want the replacer back", records, err)
	}
}
