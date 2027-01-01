package systemextensionbundle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// abiSelection is a v3 selection of one unit, with the verified content that a
// node records it from.
func abiSelection(t *testing.T, requires ...extensionfacts.Requirement) (manifest.SystemExtension, map[string][]byte) {
	t.Helper()
	image := inspectionImage(t, []tarEntry{
		{name: inspectSysextPath, content: inspectSysextRelease},
		{name: "/usr/lib/systemd/system/demo.service", content: "[Service]\n"},
	})
	path := filepath.Join(t.TempDir(), "demo.raw")
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatal(err)
	}
	built, err := Build(BuildRequest{
		Name: "demo", ArtifactVersion: "1", PayloadVersion: "1",
		Architecture: "x86_64", SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Payloads:  []Input{{Path: path, Role: SysextRole}},
		Requires:  requires,
	})
	if err != nil {
		t.Fatal(err)
	}
	descriptor := built.Bundle.Payloads[0]
	selection := manifest.SystemExtension{
		Architecture:               "x86_64",
		SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		Bundle:                     "registry.example/demo@sha256:" + strings.Repeat("1", 64),
		OCIManifestDigest:          "sha256:" + strings.Repeat("1", 64),
		BundleManifestDigest:       built.ManifestHash,
		Payloads:                   []manifest.SystemExtensionPayloadRef{payloadReference(descriptor)},
	}
	return selection, map[string][]byte{descriptor.Digest: image, selection.BundleManifestDigest: built.Manifest}
}

func abiRequirements(classes ...string) []extensionfacts.Requirement {
	bundle, _ := inspectionBundle(nil, nil, classes...)
	return bundle.Requires
}

func runtimeOf(version string) Runtime {
	return Runtime{Root: generation.RootSelection{RuntimeVersion: version, Architecture: "x86_64", RuntimeInterface: "katl-runtime-1"}, TargetFacts: func() (targetfacts.Facts, error) {
		return targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), Interfaces: targetfacts.Interfaces{Systemd: 259}}, nil
	}}
}

// admit records a new selection and decides it, as plan and apply do.
func admit(selection manifest.SystemExtension, content map[string][]byte, runtime Runtime) ([]generation.ExtensionEntry, error) {
	selections := []manifest.SystemExtension{selection}
	records, err := CandidateRecords(selections, SourceGeneration{}, content, runtime)
	if err != nil {
		return nil, err
	}
	return records, Decide(runtime, manifest.NodeConfig{SystemExtensions: selections}, records)
}

func TestDecideAdmitsABIOnlyOnDevelopmentBuilds(t *testing.T) {
	selection, content := abiSelection(t, abiRequirements("core", "systemd.units")...)
	for _, test := range []struct {
		version string
		admit   bool
	}{
		{"2026.12.0-dev.3", true},
		{"2026.12.0-alpha.1", false},
		{"2026.12.0-beta.1", false},
		{"2026.12.0-rc.1", false},
		{"2026.12.0", false},
		{"2026.12.0-local.1a2b3c4", false},
		{"0.0.0-dev", false},
		{"", false},
	} {
		t.Run(test.version, func(t *testing.T) {
			got, err := admit(selection, content, runtimeOf(test.version))
			if !test.admit {
				if err == nil || !strings.Contains(err.Error(), `requirement abi equals "katl-extension-1" is unsatisfied`) {
					t.Fatalf("admission = %+v, %v; want the v3 bundle refused", got, err)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0].Record.ArtifactKind != ABIArtifactKind || got[0].BundleManifestDigest != selection.BundleManifestDigest ||
				!slices.ContainsFunc(got[0].Record.Requires, func(r extensionfacts.Requirement) bool { return r.Kind == "abi" }) {
				t.Fatalf("admission = %+v, %v; want an inspected record", got, err)
			}
		})
	}
}

// A record-less generation, as an upgrade leaves one, does not turn a declared
// v3 selection into a legacy one.
func TestCandidateRecordsInspectsKeptABISelectionWithoutRecords(t *testing.T) {
	selection, content := abiSelection(t, abiRequirements("core", "systemd.units")...)
	source := SourceGeneration{ID: "7", Selections: []manifest.SystemExtension{selection}, Records: admissionsOnly()}

	got, err := CandidateRecords([]manifest.SystemExtension{selection}, source, content, runtimeOf("2026.12.0-dev.3"))

	if err != nil || len(got) != 1 || got[0].Record.ArtifactKind != ABIArtifactKind {
		t.Fatalf("admission = %+v, %v; want an inspected record", got, err)
	}
}

// A development build still refuses what inspection rejects and what its
// measured interfaces do not satisfy.
func TestCandidateRecordsRefusesUnadmittedABIContent(t *testing.T) {
	floor := extensionfacts.Requirement{Kind: "interface", Name: "systemd", Comparison: "floor", Operand: json.RawMessage(`"260"`)}
	for _, test := range []struct {
		name     string
		requires []extensionfacts.Requirement
		want     string
	}{
		{"understated", abiRequirements(), "manifest understates requirements"},
		{"interface above the measured one", append(abiRequirements("core", "systemd.units"), floor), `requirement interface "systemd" floor "260" is unsatisfied`},
	} {
		t.Run(test.name, func(t *testing.T) {
			selection, content := abiSelection(t, test.requires...)
			got, err := admit(selection, content, runtimeOf("2026.12.0-dev.3"))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("admission = %+v, %v; want %q", got, err, test.want)
			}
		})
	}
}
