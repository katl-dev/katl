package configapply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/generation/generationtest"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/targetfacts"
)

func TestApplyWritesExtensionRecords(t *testing.T) {
	for name, source := range map[string]func(admission extensionprovenance.Record) *generation.ExtensionRecords{
		// The source writer predates attachments.
		"no attachment": func(extensionprovenance.Record) *generation.ExtensionRecords { return nil },
		// Writers that hold only admissions leave the records to be completed,
		// which is not damage.
		"admissions only": func(admission extensionprovenance.Record) *generation.ExtensionRecords {
			return &generation.ExtensionRecords{Admissions: []extensionprovenance.Record{admission}}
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
	dir := writeSourceGeneration(t, base, &generation.ExtensionRecords{Admissions: []extensionprovenance.Record{extensionAdmission(t, base.CurrentManifest.Node.SystemExtensions[0])}})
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
	dir := writeSourceGeneration(t, base, &generation.ExtensionRecords{Admissions: []extensionprovenance.Record{extensionAdmission(t, base.CurrentManifest.Node.SystemExtensions[0])}})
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
	if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate exists after refusal: %v", err)
	}
}

// An apply that fails after it started staging leaves nothing of its candidate.
func TestApplyDiscardsACandidateItCouldNotPublish(t *testing.T) {
	base, _ := explicitExtensionBase(t)
	writeSourceGeneration(t, base, nil)
	request := changedSysctl(base)
	candidate, err := generation.GenerationDir(request.Root, request.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	// A file where the candidate's images belong fails their copy.
	if err := os.MkdirAll(candidate, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidate, "sysext"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := ApplyTrustedBundle(context.Background(), request); err == nil || !strings.Contains(err.Error(), "sysext") {
		t.Fatalf("ApplyTrustedBundle() error = %v, want the image copy to fail", err)
	}

	assertNoCandidate(t, request)
}

// systemd does not merge an image whose name lacks .raw, so a selection of one is
// refused whether the node already holds it or not, and can still be removed.
func TestExtensionPayloadNameWithoutRaw(t *testing.T) {
	base, _ := explicitExtensionBase(t)
	installed := base.CurrentManifest.Node.SystemExtensions[0]
	installed.Payloads = slices.Clone(installed.Payloads)
	installed.Payloads[0].Name = "driver"
	base.CurrentManifest.Node.SystemExtensions = []manifest.SystemExtension{installed}
	base.CurrentRecord.Sysexts = slices.Clone(base.CurrentRecord.Sysexts)
	for i, ref := range base.CurrentRecord.Sysexts {
		if ref.Name == installed.PayloadID("driver.raw") {
			base.CurrentRecord.Sysexts[i].Name = installed.PayloadID("driver")
		}
	}

	_, planErr := PlanTrustedBundle(changedSysctl(base))
	_, applyErr := ApplyTrustedBundle(context.Background(), changedSysctl(base))
	_, keptErr := PrepareNodeConfigurationChange(context.Background(), selectionDocument("bundle: "+installed.Bundle), base, nil)
	_, newErr := PrepareNodeConfigurationChange(context.Background(), selectionDocument("bundle: registry.example/driver:next"), base, resolvedImage("driver", systemextensionbundle.Bundle{}))

	for operation, err := range map[string]error{"plan": planErr, "apply": applyErr, "kept selection": keptErr, "new selection": newErr} {
		if err == nil || !strings.Contains(err.Error(), `payload name "driver"`) || !strings.Contains(err.Error(), "Remove it from systemExtensions") || !strings.Contains(err.Error(), "NAME.raw") {
			t.Errorf("%s error = %v, want the payload name refused with what to do", operation, err)
		}
	}

	base.Executor = &Executor{Runner: &fakeCommandRunner{}, Activator: &fakeActivator{}, Now: fixedNow}
	// The refused apply above holds desiredVersion 2.
	removal := strings.Replace(selectionDocument("bundle: "+installed.Bundle+"\n      state: absent"), `desiredVersion: "2"`, `desiredVersion: "3"`, 1)
	prepared, err := PrepareNodeConfigurationChange(context.Background(), removal, base, nil)
	if err != nil {
		t.Fatalf("prepare removal: %v", err)
	}
	if _, err := ApplyNodeConfigurationChange(context.Background(), bytes.NewReader(prepared.Document), base); err != nil {
		t.Fatalf("apply removal: %v", err)
	}
}

// A published release refuses a v3 bundle by its declaration, whatever form its
// image takes, also when the generation holds no records to say its kind.
func TestSelectionOfV3BundleWithoutRecordsIsRefused(t *testing.T) {
	base, _ := explicitExtensionBase(t)
	writeSourceGeneration(t, base, nil)
	declared := systemextensionbundle.Bundle{
		ArtifactKind: systemextensionbundle.ABIArtifactKind,
		Requires:     []extensionfacts.Requirement{{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"katl-extension-1"`)}},
	}

	_, err := PrepareNodeConfigurationChange(context.Background(), selectionDocument("bundle: registry.example/driver:v3"), base, resolvedImage("driver.raw", declared))

	if err == nil || !strings.Contains(err.Error(), `abi equals "katl-extension-1" is unsatisfied`) {
		t.Fatalf("PrepareNodeConfigurationChange() error = %v, want the v3 requirement refused", err)
	}
}

// resolvedImage stands in for a registry that serves bundle with one sysext.
func resolvedImage(fileName string, bundle systemextensionbundle.Bundle) func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
	data := []byte("replacement driver image")
	bundle.ArtifactVersion, bundle.PayloadVersion = "2", "2"
	bundle.Architecture, bundle.SupportedRuntimeInterfaces = "x86_64", []string{"katl-runtime-1"}
	return func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		return systemextensionbundle.Resolved{
			OCIManifestDigest:    "sha256:" + strings.Repeat("b", 64),
			BundleManifestDigest: "sha256:" + strings.Repeat("d", 64),
			Bundle:               bundle,
			Payloads: []systemextensionbundle.Payload{{
				Descriptor: systemextensionbundle.Descriptor{
					FileName:  fileName,
					Role:      systemextensionbundle.SysextRole,
					MediaType: systemextensionbundle.SysextMediaType,
					Digest:    fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
					SizeBytes: int64(len(data)),
				},
				Data: data,
			}},
		}, nil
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
	var written generation.ExtensionRecords
	if records != nil {
		written = *records
	}
	if err := generation.WriteGeneration(request.Root, spec, status, written); err != nil {
		t.Fatal(err)
	}
	dir, err := generation.GenerationDir(request.Root, spec.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if records == nil {
		generationtest.PredateAttachments(t, dir)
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

// A derived write from a generation without records, such as one that
// v2027.1.1 wrote, completes them from the retained payloads.
func TestCarriedRecordsCompleteASourceWithoutRecords(t *testing.T) {
	for name, sourceRecords := range map[string]*generation.ExtensionRecords{
		"no attachment": nil,
		"layers only": {Layers: []generation.LayerEntry{{
			SHA256: strings.Repeat("c", 64),
			Image: extensionfacts.Image{FileName: "kubernetes.raw", Class: extensionrecord.Sysext, Paths: pathinventory.Inventory{"usr": {Type: "directory"}},
				ReleaseRecord: extensionrecord.Record{extensionrecord.ID: "katlos"}},
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			base, _ := explicitExtensionBase(t)
			selection := base.CurrentManifest.Node.SystemExtensions[0]
			writeSourceGeneration(t, base, sourceRecords)
			source, _, err := generation.ReadGeneration(base.Root, base.CurrentRecord.GenerationID)
			if err != nil {
				t.Fatal(err)
			}

			records, err := CarriedExtensionRecords(CarriedExtensions{
				Root: base.Root, Source: source, Target: source,
				SourceManifest: base.CurrentManifest, Node: base.CurrentManifest.Node,
			})
			if err != nil {
				t.Fatalf("CarriedExtensionRecords() error = %v", err)
			}

			entry, ok := records.Lookup(systemextensionbundle.SelectionBinding(selection))
			if !ok || len(records.Extensions) != 1 || entry.Record.ArtifactKind != "katl.system-extension.v1" {
				t.Fatalf("carried records = %+v, want the record of the retained selection", records.Extensions)
			}
		})
	}
}

// The records of a derived generation are judged against the runtime that it
// boots, not the one that writes them.
func TestCarriedRecordsAreAdmittedByTheDerivedRuntime(t *testing.T) {
	base := keptABIExtensionBase(t)
	source, _, err := generation.ReadGeneration(base.Root, base.CurrentRecord.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	carried := CarriedExtensions{
		Root: base.Root, Source: source, Target: source,
		SourceManifest: base.CurrentManifest, Node: base.CurrentManifest.Node,
		TargetFacts: base.TargetFacts,
	}

	if _, err := CarriedExtensionRecords(carried); err != nil {
		t.Fatalf("CarriedExtensionRecords() error = %v", err)
	}

	policy := targetfacts.ExtensionPolicy()
	policy.ReservedHandlerNames = append(policy.ReservedHandlerNames, "kata")
	carried.TargetFacts = func() (targetfacts.Facts, error) { return targetfacts.Facts{Policy: policy}, nil }
	if _, err := CarriedExtensionRecords(carried); err == nil || !strings.Contains(err.Error(), `claim containerd.runtime "kata" is reserved by the target`) {
		t.Fatalf("CarriedExtensionRecords() error = %v, want the reserved claim", err)
	}
}

// A plan that changes nothing still includes the selection, and an apply over a
// runtime that states no rule says nothing.
func TestPlanWarnsAboutLegacyBundles(t *testing.T) {
	warn := func() (targetfacts.Facts, error) {
		return targetfacts.Facts{Policy: targetfacts.Policy{LegacyAcceptanceRule: "accept-and-warn", LegacyRefusalSeries: "2030.2"}}, nil
	}
	silent := func() (targetfacts.Facts, error) {
		return targetfacts.Facts{Policy: targetfacts.ExtensionPolicy()}, nil
	}
	for name, test := range map[string]struct {
		facts   func() (targetfacts.Facts, error)
		changed bool
		damaged bool
		warns   bool
	}{
		"changed":        {facts: warn, changed: true, warns: true},
		"unchanged":      {facts: warn, warns: true},
		"without a rule": {facts: silent, changed: true},
		// Records that cannot be read do not refuse a plan with nothing to do.
		"unchanged over damaged records": {facts: warn, damaged: true},
	} {
		t.Run(name, func(t *testing.T) {
			base, _ := explicitExtensionBase(t)
			var records *generation.ExtensionRecords
			if test.damaged {
				records = &generation.ExtensionRecords{}
			}
			dir := writeSourceGeneration(t, base, records)
			if test.damaged {
				if err := os.WriteFile(filepath.Join(dir, "extensions.json"), []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			base.TargetFacts = test.facts
			request := changedSysctl(base)
			if !test.changed {
				request.ClusterDefaults = NodeOverlay{}
			}

			result, err := PlanTrustedBundle(request)
			if test.changed && err != nil {
				t.Fatalf("PlanTrustedBundle() error = %v", err)
			}
			if !test.changed && !errors.Is(err, ErrNoChanges) {
				t.Fatalf("PlanTrustedBundle() error = %v, want no changes", err)
			}

			var got []string
			for _, warning := range result.Plan.Decision.Warnings {
				if strings.Contains(warning, "2030.2") {
					got = append(got, warning)
				}
			}
			want := 0
			if test.warns {
				want = 1
			}
			if len(got) != want {
				t.Fatalf("legacy warnings = %q, want %d", got, want)
			}
		})
	}
}

// An apply over a generation that a release without records wrote records what
// the node inherits, when the runtime's legacy rule accepts the selection.
func TestApplyRecordsInheritedSelections(t *testing.T) {
	for name, test := range map[string]struct {
		rule string
		want int
	}{
		"accept and warn": {rule: "accept-and-warn", want: 1},
		"no rule":         {rule: "none"},
	} {
		t.Run(name, func(t *testing.T) {
			base, _ := explicitExtensionBase(t)
			base.TargetFacts = func() (targetfacts.Facts, error) {
				policy := targetfacts.ExtensionPolicy()
				policy.LegacyAcceptanceRule = test.rule
				return targetfacts.Facts{Policy: policy}, nil
			}
			writeSourceGeneration(t, base, nil)

			result, err := ApplyTrustedBundle(context.Background(), changedSysctl(base))
			if err != nil {
				t.Fatalf("ApplyTrustedBundle() error = %v", err)
			}

			records, err := generation.ReadExtensionRecords(base.Root, result.Plan.GenerationRecord.GenerationID)
			if err != nil || records == nil || len(records.Admissions) != test.want {
				t.Fatalf("applied records = %+v, %v; want %d admissions", records, err, test.want)
			}
			if test.want == 1 && records.Admissions[0].Verdict != extensionprovenance.Inherited {
				t.Fatalf("applied admission = %+v, want it inherited", records.Admissions[0])
			}
		})
	}
}

// An apply that tightens the policy is judged on what the candidate holds, so a
// selection the node admitted as unsigned does not survive it.
func TestApplyRequiresProvenance(t *testing.T) {
	for name, source := range map[string]func(extensionprovenance.Record) *generation.ExtensionRecords{
		"no record": func(extensionprovenance.Record) *generation.ExtensionRecords { return nil },
		"unsigned record of the looser policy": func(admission extensionprovenance.Record) *generation.ExtensionRecords {
			return &generation.ExtensionRecords{Admissions: []extensionprovenance.Record{admission}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			base, _ := explicitExtensionBase(t)
			writeSourceGeneration(t, base, source(extensionAdmission(t, base.CurrentManifest.Node.SystemExtensions[0])))
			request := changedSysctl(base)
			request.SystemExtensionPolicy = &extensionprovenance.Policy{Provenance: extensionprovenance.Required}

			_, err := ApplyTrustedBundle(context.Background(), request)
			if err == nil || !strings.Contains(err.Error(), "systemExtensionPolicy requires verified provenance; no node was changed") {
				t.Fatalf("ApplyTrustedBundle() error = %v, want a refusal", err)
			}
		})
	}
}
