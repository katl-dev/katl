package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/handoff"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/recoverykey"
)

const testImageURL = "http://images.example/katlos-install-2026.9.2-x86_64.squashfs"

// writeImageMetadata writes the metadata JSON a release publishes beside its
// install image and returns the flags that name the image.
func writeImageMetadata(t *testing.T, release *extensionrelease.Manifest) []string {
	t.Helper()
	data, err := json.Marshal(katlosImageArtifactMetadata{
		APIVersion:       "katl.dev/v1alpha1",
		Kind:             "KatlOSImageArtifact",
		ImageRole:        "install",
		Format:           "squashfs",
		SHA256:           strings.Repeat("a", 64),
		SizeBytes:        1,
		Version:          "2026.9.2",
		Architecture:     "x86_64",
		RuntimeInterface: "katl-runtime-1",
		ExtensionRelease: release,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "image.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"--katlos-image-url", testImageURL, "--katlos-image-metadata", path}
}

// An installer started from the system disk carries no image. Encrypted state
// must be installable there, with the key in the one file the ClusterConfig
// leads every command to.
func TestInstallApplyEncryptsThroughAnImagelessInstaller(t *testing.T) {
	config := writeEncryptedClusterConfig(t)
	installer := handoff.NewHandoffServer(nil)
	server := httptest.NewServer(installer.Handler())
	defer server.Close()

	output, err := installEncrypted(server.URL, config, "--no-wait")

	if err == nil || !strings.Contains(err.Error(), "rerun with --katlos-image-url and --katlos-image-metadata") {
		t.Fatalf("install apply without an image = %v: %s", err, output)
	}
	if state := installer.Status().State; state != handoff.HandoffWaiting {
		t.Fatalf("installer state after the refusal = %s", state)
	}

	output, err = installEncrypted(server.URL, config, append(writeImageMetadata(t, nil), "--no-wait")...)

	if err != nil {
		t.Fatalf("install apply = %v: %s", err, output)
	}
	accepted := installer.Bundle()
	selected, err := configbundle.ReadSelectedNode(bytes.NewReader(accepted.Data), configbundle.ReadOptions{NodeName: "cp-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := selected.InstallManifest.KatlosImage.URL; got != testImageURL {
		t.Fatalf("installer was given image %q, want %q", got, testImageURL)
	}
	entries := savedKeys(t, config)
	if len(entries) != 1 || entries[0].State != recoverykey.Pending {
		t.Fatalf("saved keys = %+v, want the one key of both attempts", entries)
	}
	key := string(entries[0].Key.Secret())
	received := installer.RecoveryKeys()[recoverykey.StateVolume]
	if string(received.Secret()) != key {
		t.Fatal("the installer did not receive the saved key")
	}
	if strings.Contains(output, key) || bytes.Contains(accepted.Data, []byte(key)) {
		t.Fatalf("the recovery key is in the output or the config bundle:\n%s", output)
	}
}

// A named image is the release extensions are chosen for, whether or not the
// installer advertises one of its own.
func TestInstallApplyChoosesExtensionsForTheNamedImage(t *testing.T) {
	installer := handoff.NewHandoffServer(nil)
	server := httptest.NewServer(installer.Handler())
	defer server.Close()
	config := writeClusterConfig(t)
	source := strings.Replace(configBundleSource(), "  defaults:\n", "  defaults:\n    systemExtensions:\n      - release: registry.example/unavailable\n", 1)
	if err := os.WriteFile(config, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	flags := writeImageMetadata(t, &extensionrelease.Manifest{
		Target: extensionrelease.Target{
			Version:          "2026.9.2",
			Architecture:     "x86_64",
			Flavour:          "standard",
			RuntimeInterface: "katl-runtime-1",
			Kernel:           kernelmodule.Target{Release: "6.12.0", RuntimeSHA256: strings.Repeat("b", 64)},
		},
		Extensions: map[string]string{},
	})

	err := run(context.Background(), append([]string{"install", "apply", "--config", config, "--endpoint", server.URL, "--no-wait"}, flags...), io.Discard, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "unavailable for KatlOS 2026.9.2") {
		t.Fatalf("install apply = %v, want the named image's release mapping", err)
	}
}

func TestInstallApplyRefusesAnImageForABundle(t *testing.T) {
	config := writeClusterConfig(t)
	archive, _, err := configbundle.BuildArchive(configbundle.BuildRequest{
		SourcePath: config,
		Planning:   configbundle.PlanningInputs{ManagementIdentities: testManagementPlanning(t, config)},
	})
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(filepath.Dir(config), "cluster.katlcfg")
	if err := os.WriteFile(bundle, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	installer := handoff.NewHandoffServer(nil)
	server := httptest.NewServer(installer.Handler())
	defer server.Close()

	output, err := installEncrypted(server.URL, bundle, writeImageMetadata(t, nil)...)

	if err == nil || !strings.Contains(err.Error(), "need a ClusterConfig") || installer.Status().State != handoff.HandoffWaiting {
		t.Fatalf("install apply = %v with installer state %s: %s", err, installer.Status().State, output)
	}
}

func testManagementPlanning(t *testing.T, config string) map[string]manifest.ManagementIdentity {
	t.Helper()
	identities, err := managementPlanningForSource(config, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return identities
}
