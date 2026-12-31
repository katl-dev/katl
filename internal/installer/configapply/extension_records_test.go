package configapply

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

func TestApplyWritesExtensionRecords(t *testing.T) {
	for name, source := range map[string]func(admission extensionprovenance.Record) *generation.ExtensionRecords{
		// The source writer predates attachments.
		"no attachment": func(extensionprovenance.Record) *generation.ExtensionRecords { return nil },
		// Writers that hold only admissions leave the records to be completed,
		// which is not damage.
		"admissions only": func(admission extensionprovenance.Record) *generation.ExtensionRecords {
			return generation.AdmissionRecords([]extensionprovenance.Record{admission})
		},
	} {
		t.Run(name, func(t *testing.T) {
			base, _ := explicitExtensionBase(t)
			selection := base.CurrentManifest.Node.SystemExtensions[0]
			sourceRecords := source(extensionAdmission(t, selection))
			writeSourceGeneration(t, base, sourceRecords)

			result, err := ApplyTrustedBundle(context.Background(), changedSysctl(base))
			if err != nil {
				t.Fatalf("ApplyTrustedBundle() error = %v", err)
			}

			records, err := generation.ReadExtensionRecords(base.Root, result.Plan.GenerationRecord.GenerationID)
			if err != nil || records == nil {
				t.Fatalf("read applied generation records: %+v, %v", records, err)
			}
			entry, ok := records.Lookup(systemextensionbundle.SelectionBinding(selection))
			if !ok || len(records.Extensions) != 1 || entry.Record.ArtifactKind != "katl.system-extension.v1" || len(entry.Record.Images) != 1 {
				t.Fatalf("applied extension records = %+v, want the record of the retained selection", records.Extensions)
			}
			// The reader rejects the retained bytes, so the completed entry
			// states that rather than holding an empty inventory.
			if image := entry.Record.Images[0]; image.Uninventoried == "" || image.Paths != nil {
				t.Fatalf("applied image record = %+v, want it not inventoried with its cause", image)
			}
			var want []extensionprovenance.Record
			if sourceRecords != nil {
				want = sourceRecords.Admissions
			}
			if !reflect.DeepEqual(records.Admissions, want) {
				t.Fatalf("applied admissions = %+v, want %+v", records.Admissions, want)
			}

			// The next apply keeps the records the applied generation holds.
			next := changedSysctl(base)
			next.CurrentRecord = result.Plan.GenerationRecord
			next.GenerationID, next.DesiredVersion = "2026.06.05-003", "3"
			next.ClusterDefaults.HostConfiguration = hostConfigurationPointer(hostSysctlConfiguration("0"))
			next.CurrentManifest = result.Manifest
			again, err := ApplyTrustedBundle(context.Background(), next)
			if err != nil {
				t.Fatalf("second ApplyTrustedBundle() error = %v", err)
			}
			kept, err := generation.ReadExtensionRecords(base.Root, again.Plan.GenerationRecord.GenerationID)
			if err != nil || kept == nil || !reflect.DeepEqual(kept.Extensions, records.Extensions) || !reflect.DeepEqual(kept.Admissions, records.Admissions) {
				t.Fatalf("second apply records = %+v, %v; want %+v", kept, err, records)
			}
		})
	}
}

func TestApplyRefusesDamagedExtensionRecords(t *testing.T) {
	base, _ := explicitExtensionBase(t)
	dir := writeSourceGeneration(t, base, generation.AdmissionRecords([]extensionprovenance.Record{extensionAdmission(t, base.CurrentManifest.Node.SystemExtensions[0])}))
	if err := os.Remove(filepath.Join(dir, "extensions.json")); err != nil {
		t.Fatal(err)
	}
	request := changedSysctl(base)

	_, planErr := PlanTrustedBundle(request)
	_, applyErr := ApplyTrustedBundle(context.Background(), request)

	for operation, err := range map[string]error{"plan": planErr, "apply": applyErr} {
		if !errors.Is(err, generation.ErrExtensionRecordsDamaged) || !strings.Contains(err.Error(), "katlctl node generations list cp-1 --config cluster.yaml") {
			t.Fatalf("%s error = %v, want damaged records with the command to run", operation, err)
		}
	}
	assertNoCandidate(t, request)
}

// A generation that a newer release wrote is intact, so the refusal asks for
// that release instead of a repair.
func TestApplyRefusesNewerExtensionRecords(t *testing.T) {
	base, _ := explicitExtensionBase(t)
	dir := writeSourceGeneration(t, base, generation.AdmissionRecords([]extensionprovenance.Record{extensionAdmission(t, base.CurrentManifest.Node.SystemExtensions[0])}))
	path := filepath.Join(dir, "extensions.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	newer := bytes.Replace(data, []byte(`"recordVersion": 1`), []byte(`"recordVersion": 1000`), 1)
	if bytes.Equal(newer, data) {
		t.Fatalf("attachment states no recordVersion 1:\n%s", data)
	}
	if err := os.WriteFile(path, newer, 0o644); err != nil {
		t.Fatal(err)
	}
	request := changedSysctl(base)

	_, planErr := PlanTrustedBundle(request)
	_, applyErr := ApplyTrustedBundle(context.Background(), request)

	for operation, err := range map[string]error{"plan": planErr, "apply": applyErr} {
		if !errors.Is(err, persistedrecord.ErrUnsupportedRecord) || errors.Is(err, generation.ErrExtensionRecordsDamaged) ||
			!strings.Contains(err.Error(), "written by Katl ") ||
			!strings.Contains(err.Error(), "katlctl node upgrade cp-1 --config ./cluster.yaml --version VERSION with that release or later") {
			t.Fatalf("%s error = %v, want unsupported records with the upgrade to run", operation, err)
		}
	}
	assertNoCandidate(t, request)
}

func assertNoCandidate(t *testing.T, request TrustedBundleRequest) {
	t.Helper()
	candidate, err := generation.GenerationDir(request.Root, request.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(candidate, "spec.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate exists after refusal: %v", err)
	}
}

// writeSourceGeneration publishes the current generation of request and returns
// its directory.
func writeSourceGeneration(t *testing.T, request TrustedBundleRequest, records *generation.ExtensionRecords) string {
	t.Helper()
	spec := generation.SpecFromRecord(request.CurrentRecord)
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, fixedNow())
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(request.Root, spec, status, records); err != nil {
		t.Fatal(err)
	}
	dir, err := generation.GenerationDir(request.Root, spec.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// changedSysctl changes something unrelated to extensions, carrying the
// retained payload as a prepared request does.
func changedSysctl(request TrustedBundleRequest) TrustedBundleRequest {
	request.ApplyMode = generation.ApplyModeNextBoot
	request.ClusterDefaults = NodeOverlay{HostConfiguration: hostConfigurationPointer(hostSysctlConfiguration("1"))}
	request.SystemExtensionPayloads = []SystemExtensionPayload{{Ref: request.CurrentManifest.Node.SystemExtensions[0].Payloads[0], Data: []byte("retained driver image")}}
	return request
}
