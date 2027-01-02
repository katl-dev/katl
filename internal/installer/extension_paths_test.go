package installer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// The Katl images of the installed generation are owners too, measured from the
// installation media because they are not yet on the disk.
func TestInstallRefusesExtensionOverKatlImage(t *testing.T) {
	const provided = "usr/lib/extension-release.d/extension-release.katl-endpoint-advertiser"
	source := filepath.Join(t.TempDir(), "advertiser.raw")
	image := extensionimagetest.KatlSysext(t, "katl-endpoint-advertiser")
	if err := os.WriteFile(source, image, 0o600); err != nil {
		t.Fatal(err)
	}
	selection := manifest.SystemExtension{
		Bundle:            demoRepository + ":v1",
		OCIManifestDigest: "sha256:" + strings.Repeat("1", 64), BundleManifestDigest: "sha256:" + strings.Repeat("2", 64),
		ArtifactVersion: "v1", PayloadVersion: "v1", Architecture: "x86_64", SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		Payloads: []manifest.SystemExtensionPayloadRef{{
			Name: "demo.raw", Role: systemextensionbundle.SysextRole, MediaType: systemextensionbundle.SysextMediaType,
			Digest: "sha256:" + strings.Repeat("3", 64), SizeBytes: 1,
		}},
	}
	binding := systemextensionbundle.SelectionBinding(selection)
	install := &Context{
		Manifest: manifest.Manifest{Node: manifest.NodeConfig{SystemExtensions: []manifest.SystemExtension{selection}}},
		extensionEntries: []generation.ExtensionEntry{{
			Repository:        selection.Repository(),
			OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest, Payloads: binding.Payloads,
			Record: extensionfacts.Record{ArtifactKind: systemextensionbundle.ArtifactKind, Images: []extensionfacts.Image{{
				FileName: "demo.raw", Class: extensionrecord.Sysext,
				Paths: pathinventory.Inventory{provided: {Type: pathinventory.File}},
			}}},
		}},
	}
	policy := targetfacts.ExtensionPolicy()
	policy.LegacyAcceptanceRule = "accept-and-warn"
	runtime := systemextensionbundle.Runtime{TargetFacts: func() (targetfacts.Facts, error) {
		return targetfacts.Facts{Policy: policy, BasePaths: pathinventory.Inventory{}}, nil
	}}
	sum := sha256.Sum256(image)
	ref := generation.ExtensionRef{Name: "endpoint-advertiser", Path: "/var/lib/katl/generations/0/sysext/endpoint-advertiser.raw", ActivationPath: "/run/extensions/katl-endpoint-advertiser.raw", SHA256: hex.EncodeToString(sum[:])}

	_, err := checkInstallExtensionPaths(context.Background(), install, runtime, []generation.ExtensionRef{ref}, map[string]string{ref.Path: source})

	var conflict systemextensionbundle.PathConflict
	if !errors.As(err, &conflict) || conflict.Path != provided || !strings.HasPrefix(conflict.Other, "Katl layer") {
		t.Fatalf("checkInstallExtensionPaths() = %v, want a conflict with the Katl layer over %s", err, provided)
	}

	// A target without a legacy rule admits the selection and says what conflicts.
	policy.LegacyAcceptanceRule = "none"
	report, err := checkInstallExtensionPaths(context.Background(), install, runtime, []generation.ExtensionRef{ref}, map[string]string{ref.Path: source})
	if err != nil || !strings.Contains(strings.Join(report.Warnings, "\n"), provided) {
		t.Fatalf("checkInstallExtensionPaths() = %q, %v, want a warning over %s", report.Warnings, err, provided)
	}
}
