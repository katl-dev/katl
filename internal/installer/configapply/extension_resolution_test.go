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
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelmodule"
)

func TestExtensionAdmissionSurvivesPreparedApply(t *testing.T) {
	base, _ := explicitExtensionBase(t)
	base.Executor = &Executor{Runner: &fakeCommandRunner{}, Activator: &fakeActivator{}, Now: fixedNow}
	selection := base.CurrentManifest.Node.SystemExtensions[0]
	record := extensionAdmission(t, selection)
	data := []byte{0, 255, 10, 7}
	record.Verdict = extensionprovenance.Unavailable
	record.Evidence = []extensionprovenance.Evidence{{
		Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), MediaType: "application/json",
		Class: extensionprovenance.Indeterminate, Data: data,
	}}
	selections := []systemextensionbundle.Selection{{Bundle: selection.Bundle}}
	desired := base.CurrentManifest
	desired.Node.SystemExtensions = nil
	document, err := RenderNodeConfigurationChange(RenderNodeRequest{
		Manifest: desired, SystemExtensionSelections: &selections,
		SystemExtensionAdmissions: []extensionprovenance.Record{record}, ExtensionAdmission: true,
		NodeName: base.NodeName, SourceID: base.SourceID, DesiredVersion: base.DesiredVersion, ApplyMode: generation.ApplyModeLive,
	})
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		t.Fatal("unchanged pin caused registry acquisition")
		return systemextensionbundle.Resolved{}, nil
	}
	prepared, err := PrepareNodeConfigurationChange(context.Background(), string(document), base, fetch)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := ApplyNodeConfigurationChange(context.Background(), bytes.NewReader(prepared.Document), base)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Status.Phase != generation.ConfigApplyPhaseActive {
		t.Fatalf("apply phase = %s", applied.Status.Phase)
	}

	records, err := generation.ReadExtensionRecords(base.Root, base.GenerationID)
	if err != nil || records == nil {
		t.Fatalf("read generation extension records: %v, %v", records, err)
	}
	got, err := json.Marshal(records.Admissions)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal([]extensionprovenance.Record{record})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("persisted admissions = %s, want %s", got, want)
	}
}

func TestPrepareRejectsExtensionAdmissions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*extensionprovenance.Record)
		want    string
		release bool
	}{
		{"repository", func(r *extensionprovenance.Record) { r.Repository = "mirror.example/driver" }, "matches no selected extension", false},
		{"manifest digest", func(r *extensionprovenance.Record) { r.OCIManifestDigest = r.PolicyDigest }, "matches no selected extension", false},
		{"policy digest", func(r *extensionprovenance.Record) { r.PolicyDigest = r.OCIManifestDigest }, "matches no selected extension", false},
		{"inherited", func(r *extensionprovenance.Record) {
			r.Verdict, r.Writer.Role = extensionprovenance.Inherited, extensionprovenance.Node
		}, "workstation-written", false},
		{"release-owned", func(*extensionprovenance.Record) {}, "release-owned selection", true},
		{"invalid", func(r *extensionprovenance.Record) {
			data := []byte("attestation")
			r.Verdict, r.Reason = extensionprovenance.Invalid, "signature does not verify"
			r.Evidence = []extensionprovenance.Evidence{{
				Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), MediaType: "application/json",
				Class: extensionprovenance.Failed, Data: data,
			}}
		}, "failed provenance verification: signature does not verify", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, installed := explicitExtensionBase(t)
			if tc.release {
				base, installed = retainedExtensionBase(t, systemextensionbundle.SysextRole)
			}
			record := extensionAdmission(t, base.CurrentManifest.Node.SystemExtensions[0])
			tc.change(&record)
			document, err := RenderNodeConfigurationChange(RenderNodeRequest{
				Manifest: base.CurrentManifest, SystemExtensionAdmissions: []extensionprovenance.Record{record}, ExtensionAdmission: true,
				NodeName: base.NodeName, SourceID: base.SourceID, DesiredVersion: base.DesiredVersion,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := PrepareNodeConfigurationChange(context.Background(), string(document), base, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("preparation error = %v, want %q", err, tc.want)
			}
			dir, err := generation.GenerationDir(base.Root, base.GenerationID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("candidate exists after refusal: %v", err)
			}
			if contents, err := os.ReadFile(installed); err != nil || string(contents) != "retained driver image" {
				t.Fatalf("installed payload changed: %q, %v", contents, err)
			}
		})
	}
}

// explicitExtensionBase installs the retained extension as an explicit pinned
// bundle, the kind of selection that takes an admission record.
func explicitExtensionBase(t *testing.T) (TrustedBundleRequest, string) {
	t.Helper()
	base, path := retainedExtensionBase(t, systemextensionbundle.SysextRole)
	selection := &base.CurrentManifest.Node.SystemExtensions[0]
	selection.Bundle = selection.ResolvedBundle
	selection.Release, selection.ReleaseTarget = "", nil
	return base, path
}

func extensionAdmission(t *testing.T, selection manifest.SystemExtension) extensionprovenance.Record {
	t.Helper()
	digest, err := (extensionprovenance.Policy{Provenance: extensionprovenance.Report}).Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	return extensionprovenance.Record{
		Repository: selection.Repository(), OCIManifestDigest: selection.OCIManifestDigest, PolicyDigest: digest,
		Verdict: extensionprovenance.Unsigned, AttestationsListed: true,
		Writer:     extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "2026.11.1"},
		Identities: []extensionprovenance.Identity{}, Evidence: []extensionprovenance.Evidence{},
	}
}

func TestRetainedExtensionSelection(t *testing.T) {
	for _, role := range []string{systemextensionbundle.SysextRole, systemextensionbundle.ConfextRole} {
		t.Run(role, func(t *testing.T) {
			base, path := retainedExtensionBase(t, role)
			input := selectionDocument("release: registry.example/driver")
			fetch := func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
				t.Fatal("unchanged pinned selection contacted the registry")
				return systemextensionbundle.Resolved{}, nil
			}
			prepared, err := PrepareNodeConfigurationChange(context.Background(), input, base, fetch)
			if err != nil {
				t.Fatal(err)
			}
			if len(prepared.Request.SystemExtensionPayloads) != len(base.CurrentManifest.Node.SystemExtensions[0].Payloads) || string(prepared.Request.SystemExtensionPayloads[0].Data) != "retained driver image" {
				t.Fatal("operation did not retain the installed payload")
			}
			desired, err := DesiredManifest(prepared.Request)
			if err != nil || len(desired.Node.SystemExtensions) != 1 || desired.Node.SystemExtensions[0].ResolvedBundle != "registry.example/driver@sha256:"+strings.Repeat("a", 64) {
				t.Fatalf("resolved selection = %+v, %v", desired.Node.SystemExtensions, err)
			}

			// Execution reads the frozen operation, not the source artifact or the
			// previously installed file. A damaged file must still reject a new plan.
			if err := os.WriteFile(path, []byte("damaged driver image"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := PrepareNodeConfigurationChange(context.Background(), input, base, fetch); err == nil || !strings.Contains(err.Error(), "digest or size") {
				t.Fatalf("corrupt retained payload accepted: %v", err)
			}
			replayed, err := PrepareNodeConfigurationChange(context.Background(), string(prepared.Document), base, fetch)
			if err != nil || string(replayed.Request.SystemExtensionPayloads[0].Data) != "retained driver image" {
				t.Fatalf("frozen operation could not replay: %v", err)
			}
		})
	}
}

func TestSelectionUsesTargetRelease(t *testing.T) {
	base, _ := retainedExtensionBase(t, systemextensionbundle.SysextRole)
	base.CurrentRecord.ExtensionRelease.Extensions["registry.example/driver"] = "registry.example/driver@sha256:" + strings.Repeat("b", 64)
	var requested string
	_, err := PrepareNodeConfigurationChange(context.Background(), selectionDocument("release: registry.example/driver"), base, func(_ context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		requested = request.Reference
		return systemextensionbundle.Resolved{}, fmt.Errorf("target artifact unavailable")
	})
	if err == nil || requested != "registry.example/driver@sha256:"+strings.Repeat("b", 64) {
		t.Fatalf("target selection reused the installed digest: requested %q, %v", requested, err)
	}
}

func TestRemovedSelectionNeedsNoArtifact(t *testing.T) {
	base, path := retainedExtensionBase(t, systemextensionbundle.SysextRole)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	prepared, err := PrepareNodeConfigurationChange(context.Background(), selectionDocument("release: registry.example/driver\n      state: absent"), base, func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		t.Fatal("removal attempted artifact acquisition")
		return systemextensionbundle.Resolved{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	desired, err := DesiredManifest(prepared.Request)
	if err != nil || len(desired.Node.SystemExtensions) != 0 || len(prepared.Request.SystemExtensionPayloads) != 0 {
		t.Fatalf("removal retained extension state: %+v, %v", desired.Node.SystemExtensions, err)
	}
}

func TestPreparedSelectionFreezesMutableTag(t *testing.T) {
	base, _ := retainedExtensionBase(t, systemextensionbundle.SysextRole)
	data := []byte("replacement driver image")
	pin := "sha256:" + strings.Repeat("b", 64)
	prepared, err := PrepareNodeConfigurationChange(context.Background(), selectionDocument("bundle: registry.example/driver:stable"), base, func(_ context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		if request.Reference != "registry.example/driver:stable" {
			t.Fatalf("preparation resolved %q", request.Reference)
		}
		return systemextensionbundle.Resolved{
			OCIManifestDigest:    pin,
			BundleManifestDigest: "sha256:" + strings.Repeat("c", 64),
			Bundle: systemextensionbundle.Bundle{
				ArtifactVersion:            "2",
				PayloadVersion:             "2",
				Architecture:               "x86_64",
				SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
			},
			Payloads: []systemextensionbundle.Payload{{
				Descriptor: systemextensionbundle.Descriptor{
					FileName:  "driver.raw",
					Role:      systemextensionbundle.SysextRole,
					MediaType: systemextensionbundle.SysextMediaType,
					Digest:    fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
					SizeBytes: int64(len(data)),
				},
				Data: data,
			}},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The registry can move the tag after acceptance. Execution consumes the
	// prepared document and must not ask the registry what the tag means now.
	replayed, err := PrepareNodeConfigurationChange(context.Background(), string(prepared.Document), base, func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		t.Fatal("execution re-resolved the mutable tag")
		return systemextensionbundle.Resolved{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	desired, err := DesiredManifest(replayed.Request)
	if err != nil {
		t.Fatal(err)
	}
	if len(desired.Node.SystemExtensions) != 1 || desired.Node.SystemExtensions[0].Bundle != "registry.example/driver:stable" || desired.Node.SystemExtensions[0].ResolvedBundle != "registry.example/driver@"+pin {
		t.Fatalf("execution changed the accepted selection: %+v", desired.Node.SystemExtensions)
	}
	if len(replayed.Request.SystemExtensionPayloads) != 1 || string(replayed.Request.SystemExtensionPayloads[0].Data) != "replacement driver image" {
		t.Fatal("execution did not retain the acquired payload")
	}
}

func selectionDocument(selection string) string {
	return `apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: next-boot
spec:
  systemExtensionSelections:
    - ` + selection + "\n"
}

func retainedExtensionBase(t *testing.T, role string) (TrustedBundleRequest, string) {
	t.Helper()
	base := trustedBundleRequest(t, t.TempDir(), TrustedBundleRequest{})
	target := extensionrelease.Target{
		Version:          base.CurrentRecord.Root.RuntimeVersion,
		Architecture:     base.CurrentRecord.Root.Architecture,
		Flavour:          "standard",
		RuntimeInterface: base.CurrentRecord.Root.RuntimeInterface,
		Kernel: kernelmodule.Target{
			Release:       "6.12.1",
			RuntimeSHA256: base.CurrentRecord.Root.RuntimeArtifactSHA256,
		},
	}
	pin := "sha256:" + strings.Repeat("a", 64)
	base.CurrentRecord.ExtensionRelease = &extensionrelease.Manifest{
		Target: target,
		Extensions: map[string]string{
			"registry.example/driver": "registry.example/driver@" + pin,
		},
	}
	data := []byte("retained driver image")
	payload := manifest.SystemExtensionPayloadRef{
		Name:      "driver.raw",
		Role:      role,
		MediaType: systemextensionbundle.SysextMediaType,
		Digest:    fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
		SizeBytes: int64(len(data)),
	}
	if role == systemextensionbundle.ConfextRole {
		payload.Role = systemextensionbundle.SysextRole
	}
	base.CurrentManifest.Node.SystemExtensions = []manifest.SystemExtension{{
		Release:                    "registry.example/driver",
		ResolvedBundle:             "registry.example/driver@" + pin,
		ReleaseTarget:              &target,
		State:                      manifest.SystemExtensionPresent,
		OCIManifestDigest:          pin,
		BundleManifestDigest:       "sha256:" + strings.Repeat("c", 64),
		ArtifactVersion:            "1",
		PayloadVersion:             "1",
		Architecture:               target.Architecture,
		SupportedRuntimeInterfaces: []string{target.RuntimeInterface},
		Payloads:                   []manifest.SystemExtensionPayloadRef{payload},
	}}
	materials := []SystemExtensionPayload{{Ref: payload, Data: data}}
	if role == systemextensionbundle.ConfextRole {
		data := []byte("retained driver configuration")
		payload := manifest.SystemExtensionPayloadRef{
			Name:      "driver-config.raw",
			Role:      systemextensionbundle.ConfextRole,
			MediaType: systemextensionbundle.ConfextMediaType,
			Digest:    fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
			SizeBytes: int64(len(data)),
		}
		base.CurrentManifest.Node.SystemExtensions[0].Payloads = append(base.CurrentManifest.Node.SystemExtensions[0].Payloads, payload)
		materials = append(materials, SystemExtensionPayload{Ref: payload, Data: data})
	}
	sysexts, confexts, err := MaterializeSystemExtensions(base.Root, base.CurrentRecord.GenerationID, base.CurrentRecord.Root, base.CurrentRecord.ExtensionRelease, base.CurrentManifest.Node.SystemExtensions, materials)
	if err != nil {
		t.Fatal(err)
	}
	base.CurrentRecord.Sysexts = append(base.CurrentRecord.Sysexts, sysexts...)
	base.CurrentRecord.BundledConfexts = confexts
	path := filepath.Join(base.Root, sysexts[0].Path)
	if role == systemextensionbundle.ConfextRole {
		path = filepath.Join(base.Root, confexts[0].Path)
	}
	return base, path
}

// A node records the tag an operator wrote, and katlctl sends that tag again
// with the record of the digest it admitted. The node must resolve the tag on
// every apply, so that a moved tag cannot use the earlier digest's admission.
func TestPrepareRefusesAdmissionOfMovedTag(t *testing.T) {
	base, installed := explicitExtensionBase(t)
	current := &base.CurrentManifest.Node.SystemExtensions[0]
	current.Bundle = current.Repository() + ":stable"
	record := extensionAdmission(t, *current)
	selections := []systemextensionbundle.Selection{{Bundle: current.Bundle}}
	desired := base.CurrentManifest
	desired.Node.SystemExtensions = nil
	document, err := RenderNodeConfigurationChange(RenderNodeRequest{
		Manifest: desired, SystemExtensionSelections: &selections,
		SystemExtensionAdmissions: []extensionprovenance.Record{record}, ExtensionAdmission: true,
		NodeName: base.NodeName, SourceID: base.SourceID, DesiredVersion: base.DesiredVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(installed)
	if err != nil {
		t.Fatal(err)
	}
	moved := func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		payload := current.Payloads[0]
		return systemextensionbundle.Resolved{
			OCIManifestDigest:    "sha256:" + strings.Repeat("d", 64),
			BundleManifestDigest: current.BundleManifestDigest,
			Bundle: systemextensionbundle.Bundle{
				ArtifactVersion: current.ArtifactVersion, PayloadVersion: current.PayloadVersion,
				Architecture: current.Architecture, SupportedRuntimeInterfaces: current.SupportedRuntimeInterfaces,
			},
			Payloads: []systemextensionbundle.Payload{{
				Descriptor: systemextensionbundle.Descriptor{
					Role: payload.Role, MediaType: payload.MediaType, Digest: payload.Digest,
					SizeBytes: payload.SizeBytes, FileName: payload.Name,
				},
				Data: data,
			}},
		}, nil
	}

	_, err = PrepareNodeConfigurationChange(context.Background(), string(document), base, moved)

	if err == nil {
		t.Fatal("preparation succeeded, want the moved tag's record refused")
	}
	for _, want := range []string{current.Bundle, "different manifest from the admitted one", "rerun `katlctl cluster apply`"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("preparation error = %v, want it to contain %q", err, want)
		}
	}
}
