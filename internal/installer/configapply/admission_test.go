package configapply

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// keptABIExtensionBase is a node on a development build whose generation holds
// the record of a v3 selection that claims a containerd handler.
func keptABIExtensionBase(t *testing.T, reservedHandlers ...string) TrustedBundleRequest {
	t.Helper()
	base, _ := explicitExtensionBase(t)
	base.CurrentRecord.Root.RuntimeVersion = "2026.12.0-dev.3"
	base.CurrentRecord.RuntimeVersion = base.CurrentRecord.Root.RuntimeVersion
	base.CurrentRecord.ExtensionRelease.Target.Version = base.CurrentRecord.Root.RuntimeVersion
	selection := base.CurrentManifest.Node.SystemExtensions[0]
	binding := systemextensionbundle.SelectionBinding(selection)
	writeSourceGeneration(t, base, &generation.ExtensionRecords{Extensions: []generation.ExtensionEntry{{
		Repository:        selection.Repository(),
		OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest,
		Payloads: binding.Payloads,
		Record: extensionfacts.Record{
			ArtifactKind: systemextensionbundle.ABIArtifactKind,
			Requires:     []extensionfacts.Requirement{{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"katl-extension-1"`)}},
			Claims:       []extensionfacts.Claim{{Kind: "containerd.runtime", Name: "kata"}},
			Images: []extensionfacts.Image{{
				FileName: "driver.raw", Class: extensionrecord.Sysext, Paths: pathinventory.Inventory{}, ReleaseRecord: extensionrecord.Record{"ID": "katlos"},
			}},
		},
	}}})

	policy := targetfacts.ExtensionPolicy()
	policy.ReservedHandlerNames = append(policy.ReservedHandlerNames, reservedHandlers...)
	base.TargetFacts = func() (targetfacts.Facts, error) {
		return targetfacts.Facts{Policy: policy}, nil
	}
	return base
}

// An apply that fetches nothing is judged against the facts of the running
// runtime, before anything is staged.
func TestApplyRefusesAKeptExtensionTheRuntimeNoLongerAdmits(t *testing.T) {
	base := keptABIExtensionBase(t, "kata")
	request := changedSysctl(base)
	selection := "bundle: " + base.CurrentManifest.Node.SystemExtensions[0].Bundle

	_, planErr := PlanTrustedBundle(request)
	_, applyErr := ApplyTrustedBundle(context.Background(), request)
	_, prepareErr := PrepareNodeConfigurationChange(context.Background(), selectionDocument(selection), base, nil)

	for operation, err := range map[string]error{"plan": planErr, "apply": applyErr, "prepare": prepareErr} {
		if err == nil || !strings.Contains(err.Error(), `claim containerd.runtime "kata" is reserved by the target`) {
			t.Errorf("%s error = %v, want the reserved claim", operation, err)
		}
	}
	candidate, err := generation.GenerationDir(base.Root, request.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate %s exists after refusal: %v", filepath.Base(candidate), err)
	}
}

// An operator drop-in that sets fields of an extension's handler is not a
// second claimant of it.
func TestApplyAdmitsAnOperatorOverrideOfAClaimedHandler(t *testing.T) {
	request := changedSysctl(keptABIExtensionBase(t))
	content := "version = 3\n[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kata]\nprivileged_without_host_devices = true\n"
	config := testHostConfiguration("containerd", "/etc/containerd/conf.d/80-kata.toml", content)
	request.ClusterDefaults = NodeOverlay{HostConfiguration: hostConfigurationPointer(config)}

	if _, err := ApplyTrustedBundle(context.Background(), request); err != nil {
		t.Fatalf("ApplyTrustedBundle() error = %v", err)
	}
}
