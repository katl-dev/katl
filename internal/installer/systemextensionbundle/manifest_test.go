package systemextensionbundle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/kernelmodule"
)

const fixtureRepository = "ghcr.io/katl-dev/extensions/gvisor"

var fixtureTarget = extensionrelease.Target{
	Version: "2026.11.9", Flavour: "standard", Architecture: "x86_64",
	RuntimeInterface: "katl-runtime-1",
	Kernel:           kernelmodule.Target{Release: "7.3", RuntimeSHA256: strings.Repeat("a", 64)},
}

func exampleManifest(t *testing.T) (string, []payloadbundle.Blob) {
	t.Helper()
	data, err := os.ReadFile("../../../docs/internal/adrs/adr-020-external-extension-abi.md")
	if err != nil {
		t.Fatal(err)
	}
	_, vocabulary, found := strings.Cut(string(data), "### Manifest vocabulary")
	_, example, fenced := strings.Cut(vocabulary, "```json\n")
	raw, _, closed := strings.Cut(example, "\n```")
	if !found || !fenced || !closed {
		t.Fatal("ADR manifest example is missing")
	}

	var exampleBundle Bundle
	if err := json.Unmarshal([]byte(raw), &exampleBundle); err != nil {
		t.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	raw = compact.String()
	var blobs []payloadbundle.Blob
	for _, described := range exampleBundle.Payloads {
		blob := payloadbundle.DescribeBytes([]byte(described.FileName+" fixture"), described.Role, described.MediaType, described.FileName)
		blobs = append(blobs, blob)
		// Bind the illustrative digests and sizes to real fixture blobs.
		raw = strings.Replace(raw, `"digest":`+strconv.Quote(described.Digest), `"digest":`+strconv.Quote(blob.Descriptor.Digest), 1)
		raw = strings.Replace(raw, `"sizeBytes":`+strconv.FormatInt(described.SizeBytes, 10), `"sizeBytes":`+strconv.FormatInt(blob.Descriptor.SizeBytes, 10), 1)
	}
	return raw + "\n", blobs
}

func exportManifest(t *testing.T, raw string, blobs []payloadbundle.Blob) ResolveRequest {
	t.Helper()
	dir := t.TempDir()
	packed, err := payloadbundle.Export(t.Context(), dir, payloadbundle.PackRequest{
		ArtifactType: ArtifactType, ConfigMediaType: ConfigMediaType, Config: []byte(raw), Blobs: blobs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ResolveRequest{LayoutDir: dir, Reference: fixtureRepository + "@" + packed.ManifestDigest}
}

func TestV3Manifest(t *testing.T) {
	raw, blobs := exampleManifest(t)
	resolved, err := Resolve(t.Context(), exportManifest(t, raw, blobs))
	if err != nil {
		t.Fatal(err)
	}
	bundle := resolved.Bundle
	if bundle.Name != "gvisor" || bundle.ArtifactKind != ABIArtifactKind || len(bundle.Requires) != 6 ||
		len(bundle.Claims) != 2 || len(resolved.Payloads) != 2 ||
		bundle.Annotations["org.opencontainers.image.source"] != "https://github.com/katl-dev/extensions" {
		t.Fatalf("unexpected v3 bundle: %+v", bundle)
	}

	createdAt, err := time.Parse(time.RFC3339, bundle.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	build := BuildRequest{
		Name: bundle.Name, ArtifactVersion: bundle.ArtifactVersion, PayloadVersion: bundle.PayloadVersion,
		Architecture: bundle.Architecture, SupportedRuntimeInterfaces: bundle.SupportedRuntimeInterfaces,
		CreatedAt: createdAt, Requires: bundle.Requires, Claims: bundle.Claims, Annotations: bundle.Annotations,
	}
	for _, blob := range blobs {
		file := filepath.Join(t.TempDir(), blob.Descriptor.FileName)
		if err := os.WriteFile(file, blob.Data, 0o600); err != nil {
			t.Fatal(err)
		}
		build.Payloads = append(build.Payloads, Input{Path: file, Role: blob.Descriptor.Role})
	}
	built, err := Build(build)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := Resolve(t.Context(), exportManifest(t, string(built.Manifest), built.Blobs))
	if err != nil {
		t.Fatal(err)
	}
	// The producer adds nonsemantic payload annotations that the example omits.
	for i := range roundTrip.Bundle.Payloads {
		roundTrip.Bundle.Payloads[i].Annotations = nil
	}
	// Compare the marshaled forms so operand whitespace does not affect equality.
	want, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(roundTrip.Bundle)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("produced manifest = %s, want %s (error %v)", got, want, err)
	}

	build.Kernel = &kernelmodule.Contract{}
	if _, err := Build(build); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("Build with requires and kernel: %v", err)
	}
	build.Kernel, build.Requires = nil, nil
	if _, err := Build(build); err == nil || !strings.Contains(err.Error(), "claims require") {
		t.Fatalf("Build with claims alone: %v", err)
	}
}

func TestManifestRejections(t *testing.T) {
	raw, blobs := exampleManifest(t)
	const abi = `{"kind":"abi","comparison":"equals","operand":"katl-extension-1"}`
	const pathClass = `{"kind":"path-class","comparison":"provided","operand":"core"}`
	const floor = `{"kind":"interface","name":"systemd","comparison":"floor","operand":"262"}`
	const exact = `{"kind":"interface","name":"containerd.config","comparison":"exact","operand":["4"]}`
	const anyOf = `{"kind":"interface","name":"containerd.shim","comparison":"any-of","operand":["3"]}`
	const claim = `{"kind":"containerd.runtime","name":"runsc"}`
	const directoryClaim = `{"kind":"state-directory","name":"gvisor"}`
	for _, tt := range []struct {
		name string
		old  string
		new  string
		want string
	}{
		{"unknown envelope key", "{", "{\n\"extra\":null,", "unknown field"},
		{"case-variant key", `"kind":"SystemExtensionBundle"`, `"Kind":"SystemExtensionBundle"`, `Kind must use key "kind"`},
		{"case-variant requirement key", `"operand":"katl-extension-1"`, `"Operand":"katl-extension-1"`, `requires[0].Operand must use key "operand"`},
		{"duplicate key", `"requires":[`, `"requires":null,"requires":[`, `duplicate key "requires"`},
		{"nested duplicate key", `"comparison":"floor"`, `"comparison":"floor","comparison":"floor"`, `duplicate key "comparison"`},
		{"trailing data", "\n", "\n{}", "decode custom manifest"},
		{"empty claims", claim + "," + directoryClaim, "", "omit claims when empty"},
		{"null claims", "[" + claim + "," + directoryClaim + "]", "null", "omit claims when empty"},
		{"empty annotations", `{"org.opencontainers.image.source":"https://github.com/katl-dev/extensions"}`, "{}", "omit annotations when empty"},
		{"null annotation value", `"https://github.com/katl-dev/extensions"`, "null", "annotations.org.opencontainers.image.source must be a non-null string"},
		{"kernel contract", "{", `{"kernel":null,`, `unknown field "kernel"`},
		{"metadata", "{", `{"metadata":[],`, `unknown field "metadata"`},
		{"signatures", "{", `{"signatures":[],`, `unknown field "signatures"`},
		{"unknown requirement key", abi, abi[:len(abi)-1] + `,"optional":true}`, "unknown field"},
		{"unknown claim key", claim, claim[:len(claim)-1] + `,"optional":true}`, "unknown field"},
		{"unknown descriptor key", `"fileName":"gvisor.raw"`, `"fileName":"gvisor.raw","optional":true`, "unknown field"},
		{"unknown kind", `"kind":"abi"`, `"kind":"future"`, "unknown requirement kind"},
		{"unknown claim", claim, `{"kind":"future","name":"runsc"}`, "unknown claim kind"},
		{"unknown comparison", `"comparison":"equals"`, `"comparison":"maybe"`, `comparison must be "equals"`},
		{"missing comparison", `"comparison":"equals",`, "", "requires[0].comparison is required"},
		{"missing operand", abi, `{"kind":"abi","comparison":"equals"}`, "requires[0].operand is required"},
		{"null operand", `"katl-extension-1"`, "null", "operand must be a non-empty string"},
		{"bad token", `"katl-extension-1"`, `"Katl_extension_1"`, "invalid operand"},
		{"named abi", abi, abi[:len(abi)-1] + `,"name":"core"}`, "name is only allowed"},
		{"unnamed interface", `"name":"systemd",`, "", "unknown interface"},
		{"unknown interface", `"name":"systemd"`, `"name":"runc"`, "unknown interface"},
		{"systemd exact", `"comparison":"floor"`, `"comparison":"exact"`, `comparison must be "floor"`},
		{"config floor", exact, strings.Replace(exact, `"exact"`, `"floor"`, 1), `comparison must be "exact"`},
		{"config any-of", exact, strings.Replace(exact, `"exact"`, `"any-of"`, 1), `comparison must be "exact"`},
		{"shim exact", anyOf, strings.Replace(anyOf, `"any-of"`, `"exact"`, 1), `comparison must be "any-of"`},
		{"floor array", `"262"`, `["262"]`, "positive decimal version string"},
		{"floor number", `"262"`, "262", "positive decimal version string"},
		{"floor leading zero", `"262"`, `"0262"`, "positive decimal version string"},
		{"exact string", `["4"]`, `"4"`, "array of 1 to 16"},
		{"duplicate versions", `["4"]`, `["4","4"]`, "unique positive decimal strings"},
		{"oversized versions", `["4"]`, "[" + strings.Repeat(`"4",`, 16) + `"4"]`, "array of 1 to 16"},
		{"missing abi", abi + ",", "", "exactly one abi"},
		{"two abis", abi, abi + "," + abi, "exactly one abi"},
		{"too many requirements", abi, strings.Repeat(abi+",", 64) + abi, "1 to 64 entries"},
		{"duplicate path class", pathClass, pathClass + "," + pathClass, "duplicate path-class"},
		{"duplicate interface", floor, floor + "," + floor, "duplicate interface"},
		{"duplicate claim", claim, claim + "," + claim, "duplicate containerd.runtime claim"},
		{"too many claims", claim, strings.Repeat(claim+",", 255) + claim, "at most 256 entries"},
		{"invalid handler name", `"runsc"`, `"Run_sc"`, "invalid containerd.runtime claim"},
		{"invalid directory name", directoryClaim, `{"kind":"state-directory","name":"some/path"}`, "invalid state-directory claim"},
		{"kernel-module", pathClass, `{"kind":"kernel-module","comparison":"present","operand":"wireguard"}`, `no evaluator for "kernel-module"`},
		{"malformed kernel-module", pathClass, `{"kind":"kernel-module","comparison":"present","operand":"bad/module"}`, "invalid module name"},
		{"kernel-config", pathClass, `{"kind":"kernel-config","comparison":"equals","operand":{"option":"CONFIG_BPF","value":"y"}}`, `no evaluator for "kernel-config"`},
		{"malformed kernel-config", pathClass, `{"kind":"kernel-config","comparison":"equals","operand":{"Option":"CONFIG_BPF","value":"y"}}`, "operand must be an object"},
		{"extension", pathClass, `{"kind":"extension","comparison":"selected","operand":"ghcr.io/katl-dev/drbd9"}`, `no evaluator for "extension"`},
		{"tagged extension", pathClass, `{"kind":"extension","comparison":"selected","operand":"ghcr.io/katl-dev/drbd9:1"}`, "full OCI repository without a tag or digest"},
		{"reserved id prefix", `"name":"gvisor"`, `"name":"katl-gvisor"`, "invalid extension id"},
		{"reserved late id prefix", `"name":"gvisor"`, `"name":"zzzz-gvisor"`, "invalid extension id"},
		{"reserved id suffix", `"name":"gvisor"`, `"name":"gvisor-conf"`, "invalid extension id"},
		{"non-letter id prefix", `"name":"gvisor"`, `"name":"9gvisor"`, "invalid extension id"},
		{"zero runtime interfaces", `["katl-runtime-1"]`, "[]", "exactly one supported runtime interface"},
		{"two runtime interfaces", `["katl-runtime-1"]`, `["katl-runtime-1","katl-runtime-2"]`, "exactly one supported runtime interface"},
		{"empty runtime interface", `["katl-runtime-1"]`, `[""]`, "supportedRuntimeInterfaces[0] must be a valid SYSEXT_LEVEL"},
		{"whitespace runtime interface", `["katl-runtime-1"]`, `[" \t"]`, "supportedRuntimeInterfaces[0] must be a valid SYSEXT_LEVEL"},
		{"architecture spelling", `"x86_64"`, `"x86-64"`, "unsupported extension architecture"},
		{"wrong sysext name", `"gvisor.raw"`, `"other.raw"`, "systemd-sysext fileName must be"},
		{"wrong confext name", `"gvisor-conf.raw"`, `"gvisor.raw"`, "systemd-confext fileName must be"},
		{"downgrade duplicate identity", `"artifactKind":"katl.system-extension.v3"`, `"artifactKind":"katl.system-extension.v3","ArtifactKind":"katl.system-extension.v1"`, "requirements and claims require the v3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(raw, tt.old) {
				t.Fatalf("fixture is missing %q", tt.old)
			}
			assertManifestRejected(t, strings.Replace(raw, tt.old, tt.new, 1), blobs, tt.want)
		})
	}
}

func TestV3PayloadCardinality(t *testing.T) {
	raw, blobs := exampleManifest(t)
	for _, blob := range blobs {
		t.Run("duplicate "+blob.Descriptor.Role, func(t *testing.T) {
			var config map[string]json.RawMessage
			if err := json.Unmarshal([]byte(raw), &config); err != nil {
				t.Fatal(err)
			}
			descriptors := []Descriptor{blobs[0].Descriptor, blobs[1].Descriptor, blob.Descriptor}
			config["payloads"], _ = json.Marshal(descriptors)
			encoded, _ := json.Marshal(config)
			assertManifestRejected(t, string(encoded), blobs, "one systemd-sysext and at most one systemd-confext")
		})
	}
	t.Run("extra OCI layer", func(t *testing.T) {
		extra := payloadbundle.DescribeBytes([]byte("extra layer"), ConfextRole, ConfextMediaType, "extra.raw")
		assertManifestRejected(t, raw, append(blobs, extra), "has 3 layers")
	})
}

func assertManifestRejected(t *testing.T, raw string, blobs []payloadbundle.Blob, want string) {
	t.Helper()
	request := exportManifest(t, raw, blobs)
	_, err := Resolve(t.Context(), request)
	if !errors.Is(err, ErrInvalidBundle) || !strings.Contains(err.Error(), want) {
		t.Fatalf("Resolve = %v, want invalid bundle containing %q", err, want)
	}
	localErr := VerifyLocal(t.Context(), request.LayoutDir, request.Reference, fixtureRepository, fixtureTarget)
	if localErr == nil || localErr.Error() != err.Error() {
		t.Fatalf("VerifyLocal = %v, want %v", localErr, err)
	}
}

func TestLegacyManifestPermissiveness(t *testing.T) {
	_, blobs := exampleManifest(t)
	extra := payloadbundle.DescribeBytes([]byte("extra confext"), ConfextRole, ConfextMediaType, "another.raw")
	blobs = append(blobs, extra)
	payloads, err := json.Marshal([]Descriptor{blobs[0].Descriptor, blobs[1].Descriptor, extra.Descriptor})
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{
	  "apiVersion":"payload.katl.dev/v1alpha1", "Kind":"SystemExtensionBundle", "name":"old", "name":"bird",
	  "artifactKind":"katl.system-extension.v1", "artifactVersion":"1", "payloadVersion":"2", "architecture":"x86_64",
	  "supportedRuntimeInterfaces":["katl-runtime-1","katl-runtime-2",""," "], "createdAt":"2026-11-28T00:00:00Z",
	  "unknown":true, "annotations":17, "signatures":[{"type":"test","extra":null}], "payloads":%s
	}`, bytes.Replace(payloads, []byte("{"), []byte(`{"unknown":[],`), 1))
	resolved, err := Resolve(t.Context(), exportManifest(t, raw, blobs))
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Bundle.Name != "bird" || len(resolved.Bundle.Signatures) != 1 ||
		len(resolved.Bundle.Payloads) != 3 || resolved.Bundle.Annotations != nil {
		t.Fatalf("legacy bundle = %+v", resolved.Bundle)
	}
	for _, claims := range []string{"null", "[]"} {
		t.Run("legacy claims "+claims, func(t *testing.T) {
			assertManifestRejected(t, strings.Replace(raw, "{", `{"claims":`+claims+",", 1), blobs, "claims require the v3")
		})
	}
}

func TestTargetRefusesV3UntilABIIsAdvertised(t *testing.T) {
	raw, blobs := exampleManifest(t)
	request := exportManifest(t, raw, blobs)
	if _, err := Resolve(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	source := manifest.SystemExtension{Bundle: request.Reference}
	_, _, err := ResolveSelection(t.Context(), fixtureTarget, nil, source, func(ctx context.Context, targetRequest ResolveRequest) (Resolved, error) {
		targetRequest.LayoutDir = request.LayoutDir
		return Resolve(ctx, targetRequest)
	})
	localErr := VerifyLocal(t.Context(), request.LayoutDir, request.Reference, fixtureRepository, fixtureTarget)
	for _, err := range []error{err, localErr} {
		if err == nil || !strings.Contains(err.Error(), `extension "gvisor": requirement abi equals "katl-extension-1" is unsatisfied (target advertises []). Select a bundle supported by this release or use a target that advertises the required ABI`) {
			t.Fatalf("target decision = %v", err)
		}
	}
}
