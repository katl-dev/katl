package systemextensionbundle

import (
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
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
