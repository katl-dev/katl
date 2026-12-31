// Package bundletest builds generations that hold system extensions.
package bundletest

import (
	"crypto/sha256"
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
)

// Select adds one explicitly selected system extension to a generation that is
// about to be published and to its node configuration, and returns the entry and
// admission that the generation records for it. Its image is not one the reader
// accepts, so only a recordVersion 2 attachment can hold the entry.
func Select(t testing.TB, root string, spec *generation.GenerationSpec, node *manifest.NodeConfig) generation.ExtensionRecords {
	t.Helper()
	data := []byte("selected extension image")
	payload := manifest.SystemExtensionPayloadRef{
		Name:      "driver.raw",
		Role:      systemextensionbundle.SysextRole,
		MediaType: systemextensionbundle.SysextMediaType,
		Digest:    fmt.Sprintf("sha256:%x", sha256.Sum256(data)),
		SizeBytes: int64(len(data)),
	}
	pin := "sha256:" + strings.Repeat("a", 64)
	selection := manifest.SystemExtension{
		Bundle:                     "registry.example/driver@" + pin,
		State:                      manifest.SystemExtensionPresent,
		OCIManifestDigest:          pin,
		BundleManifestDigest:       "sha256:" + strings.Repeat("c", 64),
		ArtifactVersion:            "1",
		PayloadVersion:             "1",
		Architecture:               spec.Root.Architecture,
		SupportedRuntimeInterfaces: []string{spec.Root.RuntimeInterface},
		Payloads:                   []manifest.SystemExtensionPayloadRef{payload},
	}
	node.SystemExtensions = append(node.SystemExtensions, selection)

	path := "/var/lib/katl/generations/" + spec.GenerationID + "/sysext/" + payload.Name
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, path), data, 0o644); err != nil {
		t.Fatal(err)
	}
	spec.Sysexts = append(spec.Sysexts, generation.ExtensionRef{
		Name:            selection.PayloadID(payload.Name),
		Path:            path,
		ActivationPath:  "/run/extensions/" + payload.Name,
		SHA256:          strings.TrimPrefix(payload.Digest, "sha256:"),
		ArtifactVersion: selection.ArtifactVersion,
		PayloadVersion:  selection.PayloadVersion,
		Architecture:    selection.Architecture,
		Compatibility:   generation.ExtensionCompatibility{RuntimeInterfaces: selection.SupportedRuntimeInterfaces},
	})

	entry, err := systemextensionbundle.LegacyRecord(selection, map[string][]byte{payload.Name: data})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	return generation.ExtensionRecords{
		Extensions: []generation.ExtensionEntry{entry},
		Admissions: []extensionprovenance.Record{{
			Repository:         selection.Repository(),
			OCIManifestDigest:  selection.OCIManifestDigest,
			PolicyDigest:       policy,
			Verdict:            extensionprovenance.Unsigned,
			AttestationsListed: true,
			Writer:             extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "2026.11.1"},
			Identities:         []extensionprovenance.Identity{},
			Evidence:           []extensionprovenance.Evidence{},
		}},
	}
}
