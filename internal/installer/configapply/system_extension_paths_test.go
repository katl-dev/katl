package configapply

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const legacyArtifactKind = "katl.system-extension.v1"

// keptExtensionPaths is a node whose generation holds the record of one
// selection with the given image, on a runtime with the given base and legacy
// rule.
func keptExtensionPaths(t *testing.T, artifactKind string, image extensionfacts.Image, legacyRule string, base ...string) TrustedBundleRequest {
	t.Helper()
	request, _ := retainedExtensionBase(t, payloadRole(image.Class))
	retained := &request.CurrentManifest.Node.SystemExtensions[0]
	retained.Bundle, retained.Release, retained.ReleaseTarget = retained.ResolvedBundle, "", nil
	request.CurrentRecord.Root.RuntimeVersion = "2026.12.0-dev.3"
	request.CurrentRecord.RuntimeVersion = request.CurrentRecord.Root.RuntimeVersion
	request.CurrentRecord.ExtensionRelease.Target.Version = request.CurrentRecord.Root.RuntimeVersion
	selection := request.CurrentManifest.Node.SystemExtensions[0]
	binding := systemextensionbundle.SelectionBinding(selection)
	record := extensionfacts.Record{ArtifactKind: artifactKind, Images: []extensionfacts.Image{image}}
	// The confext fixture selects a sysext beside its confext.
	if image.Class == extensionrecord.Confext {
		record.Images = append(record.Images, driverImage(extensionrecord.Sysext))
	}
	if artifactKind == systemextensionbundle.ABIArtifactKind {
		record.Requires = []extensionfacts.Requirement{{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"katl-extension-1"`)}}
	}
	writeSourceGeneration(t, request, &generation.ExtensionRecords{Extensions: []generation.ExtensionEntry{{
		Repository:        selection.Repository(),
		OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest,
		Payloads: binding.Payloads, Record: record,
	}}})
	policy := targetfacts.ExtensionPolicy()
	policy.LegacyAcceptanceRule = legacyRule
	request.TargetFacts = func() (targetfacts.Facts, error) {
		return targetfacts.Facts{Policy: policy, BasePaths: fileInventory(base...)}, nil
	}
	request = changedSysctl(request)
	if image.Class == extensionrecord.Confext {
		request.SystemExtensionPayloads = append(request.SystemExtensionPayloads, SystemExtensionPayload{Ref: selection.Payloads[1], Data: []byte("retained driver configuration")})
	}
	return request
}

func payloadRole(class extensionrecord.Class) string {
	if class == extensionrecord.Confext {
		return systemextensionbundle.ConfextRole
	}
	return systemextensionbundle.SysextRole
}

func fileInventory(paths ...string) pathinventory.Inventory {
	inventory := pathinventory.Inventory{}
	for _, name := range paths {
		inventory[name] = pathinventory.Entry{Type: pathinventory.File}
	}
	return inventory
}

func driverImage(class extensionrecord.Class, paths ...string) extensionfacts.Image {
	name := "driver.raw"
	if class == extensionrecord.Confext {
		name = "driver-config.raw"
	}
	return extensionfacts.Image{FileName: name, Class: class, Paths: fileInventory(paths...), ReleaseRecord: extensionrecord.Record{"ID": "katlos"}}
}

func TestPathConflictRefusesBeforeStaging(t *testing.T) {
	// A unit that mounted activation copies to /run would override the base's.
	const unit = "usr/lib/systemd/system/systemd-timesyncd.service"
	for name, tc := range map[string]struct{ kind, rule, path string }{
		"v3 bundle":           {systemextensionbundle.ABIArtifactKind, "none", "usr/bin/tool"},
		"v3 bundle base unit": {systemextensionbundle.ABIArtifactKind, "none", unit},
		"legacy under a rule": {legacyArtifactKind, "accept-and-warn", "usr/bin/tool"},
	} {
		t.Run(name, func(t *testing.T) {
			request := keptExtensionPaths(t, tc.kind, driverImage(extensionrecord.Sysext, tc.path), tc.rule, tc.path)

			_, planErr := PlanTrustedBundle(request)
			_, applyErr := ApplyTrustedBundle(context.Background(), request)

			for operation, err := range map[string]error{"plan": planErr, "apply": applyErr} {
				var conflict systemextensionbundle.PathConflict
				if !errors.As(err, &conflict) || conflict.Path != tc.path || conflict.Other != "the KatlOS base" {
					t.Errorf("%s error = %v, want the conflict with the base", operation, err)
				}
			}
			assertNoCandidate(t, request)
		})
	}
}

func TestPathResultIsShownAndAdmitted(t *testing.T) {
	content := "enabled = true\n"
	for name, tc := range map[string]struct {
		image  extensionfacts.Image
		base   []string
		config *manifest.HostConfiguration
		want   []string
	}{
		"legacy conflict with the base": {
			image: driverImage(extensionrecord.Sysext, "usr/bin/tool"),
			base:  []string{"usr/bin/tool"},
			want:  []string{`"/usr/bin/tool"`, "the KatlOS base", "system extension"},
		},
		"operator file over a bundled confext": {
			image:  driverImage(extensionrecord.Confext, "etc/driver.conf"),
			config: hostConfigurationPointer(testHostConfiguration("driver", "/etc/driver.conf", content)),
			want:   []string{"node configuration replaces", `"/etc/driver.conf"`, `"driver-config.raw"`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			request := keptExtensionPaths(t, legacyArtifactKind, tc.image, "none", tc.base...)
			if tc.config != nil {
				request.ClusterDefaults = NodeOverlay{HostConfiguration: tc.config}
			}

			planned, err := PlanTrustedBundle(request)
			if err != nil {
				t.Fatalf("PlanTrustedBundle() error = %v", err)
			}
			if _, err := ApplyTrustedBundle(context.Background(), request); err != nil {
				t.Fatalf("ApplyTrustedBundle() error = %v", err)
			}

			warnings := planned.Plan.Decision.Warnings
			if !slices.ContainsFunc(warnings, func(warning string) bool {
				return !slices.ContainsFunc(tc.want, func(part string) bool { return !strings.Contains(warning, part) })
			}) {
				t.Fatalf("plan warnings = %q, want one naming %q", warnings, tc.want)
			}
		})
	}
}

// The composed module indexes overlay the base's. Only they may: another
// provider of the same file conflicts, and the base keeps its other files.
func TestPathsAuthorizeKernelSelection(t *testing.T) {
	const indexed = "usr/lib/modules/6.12.1/modules.dep"
	selection := func(repository string, kernel *kernelmodule.Contract) manifest.SystemExtension {
		return manifest.SystemExtension{
			Bundle:            "registry.example/" + repository + ":v1",
			OCIManifestDigest: "sha256:" + strings.Repeat("a", 64), BundleManifestDigest: "sha256:" + strings.Repeat("b", 64),
			ArtifactVersion: "1", PayloadVersion: "1", Architecture: "x86_64",
			SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
			Payloads: []manifest.SystemExtensionPayloadRef{{
				Name: repository + ".raw", Role: systemextensionbundle.SysextRole, MediaType: systemextensionbundle.SysextMediaType,
				Digest: "sha256:" + strings.Repeat("c", 64), SizeBytes: 1,
			}},
			Kernel: kernel,
		}
	}
	entry := func(selection manifest.SystemExtension, kind string, image extensionfacts.Image) generation.ExtensionEntry {
		binding := systemextensionbundle.SelectionBinding(selection)
		return generation.ExtensionEntry{
			Repository:        selection.Repository(),
			OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest,
			Payloads: binding.Payloads,
			Record:   extensionfacts.Record{ArtifactKind: kind, Images: []extensionfacts.Image{image}},
		}
	}
	driver := selection("driver", &kernelmodule.Contract{
		Target:  kernelmodule.Target{Release: "6.12.1", RuntimeSHA256: strings.Repeat("a", 64)},
		Modules: []kernelmodule.Module{{Name: "example", Path: "usr/lib/modules/6.12.1/extra/example.ko", SHA256: strings.Repeat("d", 64)}},
	})
	tool := selection("tool", nil)
	for name, tc := range map[string]struct {
		toolPaths []string
		owners    []string
	}{
		"bundle beside the indexes": {toolPaths: []string{"usr/bin/tool"}},
		"bundle providing an index": {toolPaths: []string{indexed}, owners: []string{"the KatlOS base", `Katl layer "` + kernelmodule.IndexExtensionName + `"`}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := CheckSystemExtensionPaths(SystemExtensionPaths{
				TargetFacts: func() (targetfacts.Facts, error) {
					return targetfacts.Facts{Policy: targetfacts.ExtensionPolicy(), BasePaths: fileInventory(indexed)}, nil
				},
				Node: manifest.NodeConfig{SystemExtensions: []manifest.SystemExtension{driver, tool}},
				Records: []generation.ExtensionEntry{
					entry(driver, legacyArtifactKind, driverImage(extensionrecord.Sysext, "usr/lib/modules/6.12.1/extra/example.ko")),
					entry(tool, systemextensionbundle.ABIArtifactKind, extensionfacts.Image{FileName: "tool.raw", Class: extensionrecord.Sysext, Paths: fileInventory(tc.toolPaths...)}),
				},
				Layers: []generation.LayerEntry{{Image: extensionfacts.Image{
					FileName: kernelmodule.IndexExtensionName + ".raw", Class: extensionrecord.Sysext, Paths: fileInventory(indexed),
				}}},
			})

			var others []string
			var joined interface{ Unwrap() []error }
			if err != nil && !errors.As(err, &joined) {
				t.Fatalf("CheckSystemExtensionPaths() = %v, want path conflicts", err)
			}
			if err != nil {
				for _, reason := range joined.Unwrap() {
					others = append(others, reason.(systemextensionbundle.PathConflict).Other)
				}
			}
			slices.Sort(others)
			want := slices.Sorted(slices.Values(tc.owners))
			if !slices.Equal(others, want) {
				t.Fatalf("CheckSystemExtensionPaths() = %v, want conflicts with %q", err, want)
			}
		})
	}
}

// The base links the Kubernetes programs into the payload, which provides them.
// Any other image that does so would hide the link.
func TestPathsAllowOnlyKubernetesToProvideItsPrograms(t *testing.T) {
	request := keptExtensionPaths(t, systemextensionbundle.ABIArtifactKind, driverImage(extensionrecord.Sysext, "usr/bin/kubelet"), "none")
	node := request.CurrentManifest.Node
	records, err := generation.ReadExtensionRecords(request.Root, request.CurrentRecord.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	candidate := SystemExtensionPaths{
		TargetFacts: func() (targetfacts.Facts, error) {
			return targetfacts.Facts{BasePaths: pathinventory.Inventory{
				"usr/bin/kubelet": {Type: pathinventory.Symlink, Target: "/run/katl/kubernetes/usr/bin/kubelet"},
			}}, nil
		},
		Node:   node,
		Layers: []generation.LayerEntry{{Image: extensionfacts.Image{FileName: "kubernetes.raw", Class: extensionrecord.Sysext, Paths: fileInventory("usr/bin/kubelet")}}},
	}

	candidate.Records = records.Extensions
	_, err = CheckSystemExtensionPaths(candidate)
	if err == nil || !strings.Contains(err.Error(), "the KatlOS base") {
		t.Fatalf("extension providing kubelet: %v, want a conflict with the base", err)
	}

	candidate.Records[0].Record.Images[0].Paths = fileInventory("usr/bin/tool")
	if _, err := CheckSystemExtensionPaths(candidate); err != nil {
		t.Fatalf("Kubernetes layer providing kubelet: %v", err)
	}
}

// Published Kubernetes payloads and the endpoint advertiser both hold mkosi's
// SSH units. Neither is the operator's, so a selection is not judged by them.
func TestPathsIgnoreCollisionsBetweenKatlImages(t *testing.T) {
	request := keptExtensionPaths(t, legacyArtifactKind, driverImage(extensionrecord.Sysext, "usr/bin/tool"), "accept-and-warn")
	records, err := generation.ReadExtensionRecords(request.Root, request.CurrentRecord.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	units := fileInventory(
		"usr/lib/systemd/system-preset/80-mkosi-ssh.preset",
		"usr/lib/systemd/system/ssh.socket",
		"usr/lib/systemd/system/ssh@.service",
	)
	var layers []generation.LayerEntry
	for _, name := range []string{"katl-kubernetes.raw", "katl-endpoint-advertiser.raw"} {
		layers = append(layers, generation.LayerEntry{Image: extensionfacts.Image{FileName: name, Class: extensionrecord.Sysext, Paths: units}})
	}

	warnings, err := CheckSystemExtensionPaths(SystemExtensionPaths{
		TargetFacts: func() (targetfacts.Facts, error) {
			return targetfacts.Facts{Policy: targetfacts.Policy{LegacyAcceptanceRule: "accept-and-warn"}}, nil
		},
		Node:    request.CurrentManifest.Node,
		Records: records.Extensions,
		Layers:  layers,
	})

	if err != nil || len(warnings) != 0 {
		t.Fatalf("CheckSystemExtensionPaths() = %q, %v, want the selection admitted without warnings", warnings, err)
	}
}

// A published Kubernetes payload holds mkosi's SSH units, which a node that
// mounts the payload never takes from it, so a bundle with the same files is not
// in conflict. What the node does take still is.
func TestPathsJudgeKubernetesByWhatTheNodeTakes(t *testing.T) {
	const units = "usr/lib/systemd/system/"
	kubernetes := generation.LayerEntry{Image: extensionfacts.Image{
		FileName: "katl-kubernetes.raw", Class: extensionrecord.Sysext,
		Paths: fileInventory(units+"ssh.socket", units+"ssh@.service", units+"kubelet.service", "usr/lib/systemd/system-preset/80-mkosi-ssh.preset"),
	}}
	for name, tc := range map[string]struct {
		paths    []string
		conflict string
	}{
		"unused units": {paths: []string{units + "ssh.socket", units + "ssh@.service", "usr/lib/systemd/system-preset/80-mkosi-ssh.preset"}},
		"unit":         {paths: []string{units + "kubelet.service"}, conflict: "/" + units + "kubelet.service"},
	} {
		t.Run(name, func(t *testing.T) {
			selection := manifest.SystemExtension{Bundle: "registry.example/driver:1"}
			binding := systemextensionbundle.SelectionBinding(selection)

			_, err := CheckSystemExtensionPaths(SystemExtensionPaths{
				TargetFacts: func() (targetfacts.Facts, error) {
					return targetfacts.Facts{Policy: targetfacts.Policy{LegacyAcceptanceRule: "accept-and-warn"}}, nil
				},
				Node: manifest.NodeConfig{SystemExtensions: []manifest.SystemExtension{selection}},
				Records: []generation.ExtensionEntry{{
					Repository:        selection.Repository(),
					OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest,
					Payloads: binding.Payloads,
					Record:   extensionfacts.Record{Images: []extensionfacts.Image{driverImage(extensionrecord.Sysext, tc.paths...)}},
				}},
				Layers: []generation.LayerEntry{kubernetes},
			})

			if tc.conflict == "" {
				if err != nil {
					t.Fatalf("CheckSystemExtensionPaths() error = %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.conflict) {
				t.Fatalf("CheckSystemExtensionPaths() error = %v, want a conflict at %s", err, tc.conflict)
			}
		})
	}
}

func TestPathCheckPassesTheReplacementClaim(t *testing.T) {
	const template, unit = "usr/lib/systemd/system/getty@.service", "getty@tty1.service"
	claim := extensionfacts.Claim{Kind: extensionfacts.ReplacesUnitClaim, Name: unit}
	for name, claims := range map[string][]extensionfacts.Claim{"unclaimed": nil, "claimed": {claim}} {
		t.Run(name, func(t *testing.T) {
			selection := manifest.SystemExtension{Bundle: "registry.example/driver:1"}
			binding := systemextensionbundle.SelectionBinding(selection)
			_, err := CheckSystemExtensionPaths(SystemExtensionPaths{
				TargetFacts: func() (targetfacts.Facts, error) {
					return targetfacts.Facts{BasePaths: fileInventory(template)}, nil
				},
				Node: manifest.NodeConfig{SystemExtensions: []manifest.SystemExtension{selection}},
				Records: []generation.ExtensionEntry{{
					Repository:        selection.Repository(),
					OCIManifestDigest: binding.OCIManifestDigest, BundleManifestDigest: binding.BundleManifestDigest,
					Payloads: binding.Payloads,
					Record: extensionfacts.Record{
						ArtifactKind: systemextensionbundle.ABIArtifactKind, Claims: claims,
						Images: []extensionfacts.Image{driverImage(extensionrecord.Sysext, "usr/lib/systemd/system/"+unit)},
					},
				}},
			})

			var conflict systemextensionbundle.PathConflict
			if refused := errors.As(err, &conflict); refused != (claims == nil) || !refused && err != nil {
				t.Errorf("CheckSystemExtensionPaths() error = %v with claims %v", err, claims)
			}
		})
	}
}
