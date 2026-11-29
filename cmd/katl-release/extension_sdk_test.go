package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"
)

const sdkCommit = "0123456789abcdef0123456789abcdef01234567"

// sdkLayout exports an OCI layout and returns it with its manifest digest.
func sdkLayout(t *testing.T) (string, string) {
	t.Helper()
	directory := t.TempDir()
	packed, err := payloadbundle.Export(t.Context(), directory, payloadbundle.PackRequest{
		ArtifactType:    "application/vnd.katl.test.v1",
		ConfigMediaType: "application/vnd.katl.test.config.v1+json",
		Config:          []byte(`{}`),
		Blobs:           []payloadbundle.Blob{payloadbundle.DescribeBytes([]byte("sdk"), "payload", "application/vnd.katl.test.blob", "payload.bin")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return directory, packed.ManifestDigest
}

type sdkRun struct {
	events []string
	err    error
	stderr string
}

func runSDKPublish(t *testing.T, version, directory string, refuse func(subject string) bool, publishDigest string) sdkRun {
	t.Helper()
	var result sdkRun
	call := func(name string, args ...string) ([]byte, error) {
		switch {
		case name == "gh" && len(args) >= 2 && args[1] == "trusted-root":
			return []byte("{}"), nil
		case name == "gh" && len(args) >= 3 && args[1] == "verify":
			subject := args[2]
			result.events = append(result.events, "verify "+subjectKind(subject))
			if refuse(subject) {
				return nil, &exec.ExitError{Stderr: []byte("verification failed")}
			}
			return []byte("[]"), nil
		}
		t.Errorf("unexpected command %s %v", name, args)
		return nil, errors.New("unexpected")
	}
	r := &reader{repository: "katl-dev/katl", provenance: &provenance{call: call, repository: "katl-dev/katl"}, delay: time.Millisecond}
	defer r.provenance.close()
	var stderr bytes.Buffer
	result.err = pushExtensionSDK(t.Context(), []string{version, sdkCommit, directory}, &stderr, r,
		func(_ context.Context, directory, reference string) (payloadbundle.Published, error) {
			result.events = append(result.events, "push "+reference)
			digest, err := payloadbundle.ImageLayoutDigest(directory)
			if publishDigest != "" {
				digest = publishDigest
			}
			return payloadbundle.Published{ManifestDigest: digest}, err
		})
	result.stderr = stderr.String()
	return result
}

func subjectKind(subject string) string {
	if strings.HasPrefix(subject, "oci://") {
		return "image"
	}
	return "manifest"
}

// An implementation that pushes before verifying, or verifies only the
// registry reference, would publish bytes no attestation covers.
func TestPushExtensionSDKVerifiesTheManifestBeforePushingAndTheImageAfter(t *testing.T) {
	directory, digest := sdkLayout(t)
	result := runSDKPublish(t, "2026.11.9-rc.1", directory, func(string) bool { return false }, "")
	if result.err != nil {
		t.Fatal(result.err)
	}
	want := []string{
		"verify manifest",
		"push ghcr.io/katl-dev/katl/extension-sdk:2026.11.9-rc.1",
		"verify image",
	}
	if strings.Join(result.events, "|") != strings.Join(want, "|") {
		t.Errorf("events = %q, want %q", result.events, want)
	}
	if !strings.Contains(result.stderr, "oci://ghcr.io/katl-dev/katl/extension-sdk@"+digest) {
		t.Errorf("stderr = %q, want the verified registry reference", result.stderr)
	}
}

func TestPushExtensionSDKRefusesAnUnattestedManifestBeforePushing(t *testing.T) {
	directory, _ := sdkLayout(t)
	result := runSDKPublish(t, "2026.11.9", directory, func(subject string) bool { return subjectKind(subject) == "manifest" }, "")
	if result.err == nil || !errors.Is(result.err, errUnattested) {
		t.Fatalf("error = %v, want an unattested refusal", result.err)
	}
	for _, event := range result.events {
		if strings.HasPrefix(event, "push") {
			t.Errorf("pushed after a refused attestation: %q", result.events)
		}
	}
}

func TestPushExtensionSDKFailsWhenThePushedDigestIsNotTheAttestedOne(t *testing.T) {
	directory, _ := sdkLayout(t)
	result := runSDKPublish(t, "2026.11.9", directory, func(string) bool { return false }, "sha256:"+strings.Repeat("0", 64))
	if result.err == nil || !strings.Contains(result.err.Error(), "not the attested") {
		t.Errorf("error = %v, want a digest mismatch", result.err)
	}
}

func TestPushExtensionSDKRefusesALayoutWhoseManifestChanged(t *testing.T) {
	directory, digest := sdkLayout(t)
	blob := filepath.Join(directory, "blobs", "sha256", strings.TrimPrefix(digest, "sha256:"))
	if err := os.Chmod(blob, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, []byte(`{"schemaVersion":2}`), 0o644); err != nil {
		t.Fatal(err)
	}
	result := runSDKPublish(t, "2026.11.9", directory, func(string) bool { return false }, "")
	if result.err == nil || len(result.events) != 0 {
		t.Errorf("tampered layout: error %v, events %q; want a refusal before any verification or push", result.err, result.events)
	}
}

func TestPushExtensionSDKAcceptsOnlyReleaseVersions(t *testing.T) {
	directory, _ := sdkLayout(t)
	for _, version := range []string{"2026.11.9-beta.1", "v2026.11.9", "main"} {
		if result := runSDKPublish(t, version, directory, func(string) bool { return false }, ""); result.err == nil || len(result.events) != 0 {
			t.Errorf("version %q: error %v, events %q; want a refusal", version, result.err, result.events)
		}
	}
}
