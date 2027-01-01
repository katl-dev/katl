package configbundle

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/payloadbundle"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/kubernetescompat"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

func TestBuildArchiveWritesDeterministicBundle(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, validSourceConfig())

	first, firstResult, err := BuildArchive(BuildRequest{SourcePath: sourcePath, KatlctlVersion: "test", KatlctlCommit: "abc123"})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	second, secondResult, err := BuildArchive(BuildRequest{SourcePath: sourcePath, KatlctlVersion: "test", KatlctlCommit: "abc123"})
	if err != nil {
		t.Fatalf("BuildArchive() second error = %v", err)
	}
	if !bytes.Equal(first, second) || firstResult.Digest != secondResult.Digest {
		t.Fatalf("bundle output is not deterministic")
	}
	files := readTarFiles(t, first)
	for _, name := range []string{"oci-layout", "index.json"} {
		if _, ok := files[name]; !ok {
			t.Fatalf("archive missing %s", name)
		}
	}
	manifestBlob := "blobs/sha256/" + strings.TrimPrefix(firstResult.Digest, "sha256:")
	manifestData, ok := files[manifestBlob]
	if !ok {
		t.Fatalf("archive missing manifest blob %s", manifestBlob)
	}
	var bundle BundleManifest
	if err := json.Unmarshal(manifestData, &bundle); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if bundle.Kind != "KatlConfigBundle" || bundle.ClusterName != "lab" || len(bundle.Nodes) != 2 {
		t.Fatalf("bundle manifest = %#v", bundle)
	}
	if bundle.Nodes[0].SystemRole != string(inventory.RoleControlPlane) || bundle.Nodes[1].SystemRole != string(inventory.RoleWorker) {
		t.Fatalf("compiled node roles = %#v", bundle.Nodes)
	}
	if bundle.Nodes[0].InstallMaterial.Digest == "" {
		t.Fatalf("control-plane node record = %#v", bundle.Nodes[0])
	}
	if len(bundle.Nodes[0].KubeadmInputs) != 1 || bundle.Nodes[0].KubeadmInputs[0].Annotations["dev.katl.kubeadm.resolved-id"] != "control-plane" {
		t.Fatalf("control-plane kubeadm inputs = %#v", bundle.Nodes[0].KubeadmInputs)
	}
	assertReleaseKubernetesPayload(t, bundle.Cluster.KubernetesPayloads, "v1.36.1")
	if !hasDescriptor(bundle.Descriptors, "source-normalized", "source/cluster.normalized.yaml") ||
		!hasDescriptor(bundle.Descriptors, "node-install-material", "nodes/cp-1/install/material.json") ||
		!hasDescriptor(bundle.Descriptors, "node-native-config", "nodes/worker-1/config/native.json") {
		t.Fatalf("descriptors missing expected members: %#v", bundle.Descriptors)
	}
	for _, desc := range bundle.Descriptors {
		blobPath := "blobs/sha256/" + strings.TrimPrefix(desc.Digest, "sha256:")
		if _, ok := files[blobPath]; !ok {
			t.Fatalf("descriptor %s missing blob %s", desc.FileName, blobPath)
		}
	}
}

func TestSelectedKubeadmConfigsDefaultsMissingNodeLocalAnnotation(t *testing.T) {
	data := []byte(defaultKubeadmJoinConfig())
	digest := digestBytes(data)
	node := NodeRecord{
		Name: "worker-1",
		KubeadmInputs: []Descriptor{{
			Role:      "kubeadm-input",
			Node:      "worker-1",
			Digest:    digest,
			SizeBytes: len(data),
			FileName:  "nodes/worker-1/kubernetes/kubeadm/config.yaml",
			Annotations: map[string]string{
				"dev.katl.kubeadm.resolved-id": "worker",
			},
		}},
	}
	configs, err := selectedKubeadmConfigs(ociArchive{blobs: map[string][]byte{digest: data}}, node)
	if err != nil {
		t.Fatalf("selectedKubeadmConfigs() error = %v", err)
	}
	if configs["worker"].NodeLocalKubelet {
		t.Fatal("missing node-local annotation selected node-local mode")
	}
}

func TestDecodeSourceAcceptsKernelCommandLineDefaultsAndNodeClear(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "  defaults:\n", `  defaults:
    kernel:
      commandLine:
        - intel_iommu=on
`, 1)
	source = strings.Replace(source, "    - name: worker-1\n", `    - name: worker-1
      kernel:
        commandLine: []
`, 1)

	config, err := DecodeSource(strings.NewReader(source))
	if err != nil {
		t.Fatalf("DecodeSource() error = %v", err)
	}
	if config.Spec.Defaults.Kernel == nil {
		t.Fatalf("default kernel config = %#v", config.Spec.Defaults.Kernel)
	}
	defaultCommandLine, defaultSet := config.Spec.Defaults.Kernel.CommandLine.Get()
	if !defaultSet || !slices.Equal(defaultCommandLine, []string{"intel_iommu=on"}) {
		t.Fatalf("default kernel config = %#v", config.Spec.Defaults.Kernel)
	}
	if config.Spec.Nodes[1].Kernel == nil {
		t.Fatalf("worker kernel override = %#v", config.Spec.Nodes[1].Kernel)
	}
	workerCommandLine, workerSet := config.Spec.Nodes[1].Kernel.CommandLine.Get()
	if !workerSet || len(workerCommandLine) != 0 {
		t.Fatalf("worker kernel override = %#v", config.Spec.Nodes[1].Kernel)
	}
}

func TestLowerSourceAppliesDocumentedLayeringContract(t *testing.T) {
	config, err := DecodeSource(strings.NewReader(`apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: layering
spec:
  managementAuthentication: trusted-network
  kubernetes:
    version: v1.36.1
  defaults:
    access:
      ssh:
        authorizedKeys:
          - ` + testSSHKey + `
    kernel:
      commandLine:
        - intel_iommu=on
    hostConfiguration:
      sysfs:
        - path: /sys/module/printk/parameters/time
          value: N
      fileSets:
        network:
          files:
            - path: /etc/systemd/network/20-common.network
              content: common
    systemExtensions:
      - bundle: registry.example/bird:v1
      - bundle: registry.example/tools:v1
    install:
      systemDisk:
        minSizeMiB: 65536
    storage:
      volumes:
        - name: data
          selector:
            disk:
              minSizeMiB: 1024
          filesystem: btrfs
          wipe: false
        - name: scratch
          selector:
            disk:
              minSizeMiB: 2048
          filesystem: xfs
    kubernetes:
      labels:
        environment: lab
        topology.kubernetes.io/zone: rack-a
      taints:
        - key: inherited
          effect: NoSchedule
  nodes:
    - name: inherited
      controlPlane: true
      install:
        systemDisk:
          byID: /dev/disk/by-id/inherited-root
    - name: cleared
      access:
        ssh:
          authorizedKeys: []
      kernel:
        commandLine: []
      hostConfiguration:
        sysfs: []
        fileSets: {}
      systemExtensions: []
      install:
        systemDisk:
          byID: /dev/disk/by-id/cleared-root
      storage:
        volumes: []
      kubernetes:
        labels: {}
        taints: []
    - name: overridden
      hostConfiguration:
        fileSets:
          network:
            state: absent
          host:
            files:
              - path: /etc/hostname-note
                content: overridden
      systemExtensions:
        - bundle: registry.example/bird:v2
        - release: registry.example/tools
          state: absent
      install:
        systemDisk:
          byID: /dev/disk/by-id/overridden-root
      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/overridden-data
            wipe: true
          - name: scratch
            state: absent
      kubernetes:
        labels:
          topology.kubernetes.io/zone: rack-b
        taints:
          - key: dedicated
            value: build
            effect: NoSchedule
`))
	if err != nil {
		t.Fatalf("DecodeSource() error = %v", err)
	}
	plan, err := LowerSource(config, PlanningInputs{})
	if err != nil {
		t.Fatalf("LowerSource() error = %v", err)
	}

	inherited := plan.Spec.Nodes[0].Overrides
	if !slices.Equal(inherited.SSH.AuthorizedKeys, []string{testSSHKey}) ||
		inherited.Kernel == nil || !slices.Equal(inherited.Kernel.CommandLine, []string{"intel_iommu=on"}) ||
		inherited.Install.TargetDisk == nil || inherited.Install.TargetDisk.ByID != "/dev/disk/by-id/inherited-root" ||
		inherited.Install.TargetDisk.MinSizeMiB != 65536 {
		t.Fatalf("omitted node fields did not inherit defaults: %#v", inherited)
	}

	cleared := plan.Spec.Nodes[1].Overrides
	if len(cleared.SSH.AuthorizedKeys) != 0 ||
		cleared.Kernel == nil || len(cleared.Kernel.CommandLine) != 0 ||
		len(cleared.HostConfiguration.Sysfs) != 0 || len(cleared.HostConfiguration.Sets) != 0 ||
		len(cleared.SystemExtensions) != 0 || len(cleared.Install.Volumes) != 0 ||
		len(cleared.Kubernetes.NodeLabels) != 0 || len(cleared.Kubernetes.NodeTaints) != 0 {
		t.Fatalf("explicitly empty node fields did not clear defaults: %#v", cleared)
	}
	if cleared.Install.TargetDisk == nil ||
		cleared.Install.TargetDisk.ByID != "/dev/disk/by-id/cleared-root" ||
		cleared.Install.TargetDisk.MinSizeMiB != 65536 {
		t.Fatalf("system disk constraints did not layer by field: %#v", cleared.Install.TargetDisk)
	}

	overridden := plan.Spec.Nodes[2].Overrides
	if len(overridden.HostConfiguration.Sets) != 1 || overridden.HostConfiguration.Sets["host"].Files[0].Path != "/etc/hostname-note" {
		t.Fatalf("named file sets did not replace or remove by name: %#v", overridden.HostConfiguration.Sets)
	}
	if len(overridden.SystemExtensions) != 1 || overridden.SystemExtensions[0].Repository() != "registry.example/bird" || overridden.SystemExtensions[0].Bundle != "registry.example/bird:v2" {
		t.Fatalf("system extensions did not replace or remove by repository: %#v", overridden.SystemExtensions)
	}
	if len(overridden.Install.Volumes) != 1 {
		t.Fatalf("named storage volumes did not compose or remove by name: %#v", overridden.Install.Volumes)
	}
	data := overridden.Install.Volumes[0]
	if data.Name != "data" || data.Selector.Disk == nil ||
		data.Selector.Disk.ByID != "/dev/disk/by-id/overridden-data" ||
		data.Selector.Disk.MinSizeMiB != 1024 || data.Filesystem != "btrfs" || !data.Wipe {
		t.Fatalf("storage volume fields did not inherit and override predictably: %#v", data)
	}
	if got := overridden.Kubernetes.NodeLabels; len(got) != 2 || got["environment"] != "lab" || got["topology.kubernetes.io/zone"] != "rack-b" {
		t.Fatalf("labels did not replace values by key: %#v", got)
	}
	if got := overridden.Kubernetes.NodeTaints; len(got) != 1 || got[0].Key != "dedicated" {
		t.Fatalf("taints did not replace the inherited list: %#v", got)
	}
}

func TestBuildArchiveRequiresExplicitPartitionSelector(t *testing.T) {
	source := strings.Replace(validSourceConfig(), `            selector:
              disk:
                byID: /dev/disk/by-id/ata-cp-data
`, `            selector:
              partition: {}
`, 1)
	_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
	if err == nil || !strings.Contains(err.Error(), "spec.nodes[\"cp-1\"].storage.volumes[0].selector.partition must set exactly one of byID, partUUID, filesystemUUID, or byVolumeName: true") {
		t.Fatalf("BuildArchive() error = %v, want explicit partition selector", err)
	}
}

func TestNormalizedSourcePreservesExplicitEmptyValues(t *testing.T) {
	config, err := DecodeSource(strings.NewReader(`apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: empty-values
spec:
  managementAuthentication: trusted-network
  nodes:
    - name: cp-1
      controlPlane: true
      access:
        ssh:
          authorizedKeys: []
      hostConfiguration:
        fileSets: {}
      storage:
        volumes: []
      kubernetes:
        labels: {}
        taints: []
`))
	if err != nil {
		t.Fatalf("DecodeSource() error = %v", err)
	}
	normalized, err := marshalCanonical(config)
	if err != nil {
		t.Fatalf("marshalCanonical() error = %v", err)
	}
	roundTripped, err := DecodeSource(bytes.NewReader(normalized))
	if err != nil {
		t.Fatalf("DecodeSource(normalized) error = %v", err)
	}
	node := roundTripped.Spec.Nodes[0]
	for name, present := range map[string]bool{
		"authorizedKeys":  optionalIsSet(node.Access.SSH.AuthorizedKeys),
		"fileSets":        optionalIsSet(node.HostConfiguration.FileSets),
		"storage.volumes": optionalIsSet(node.Storage.Volumes),
		"labels":          optionalIsSet(node.Kubernetes.Labels),
		"taints":          optionalIsSet(node.Kubernetes.Taints),
	} {
		if !present {
			t.Fatalf("normalized source lost explicit empty %s:\n%s", name, normalized)
		}
	}
	if optionalIsSet(node.SystemExtensions) {
		t.Fatalf("normalized source turned omitted systemExtensions into an explicit value:\n%s", normalized)
	}
}

func optionalIsSet[T any](value Optional[T]) bool {
	_, ok := value.Get()
	return ok
}

func TestDecodeSourceRejectsKatlOwnedKernelArgument(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "  defaults:\n", `  defaults:
    kernel:
      commandLine:
        - root=/dev/sda
`, 1)
	if _, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)}); err == nil || !strings.Contains(err.Error(), "managed by Katl") {
		t.Fatalf("BuildArchive() error = %v", err)
	}
}

func TestBuildArchiveResolvesAndVendorsSystemExtensionOnce(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "  defaults:\n", `  systemExtensionPolicy:
    provenance: report
    sources:
      - repository: registry.example/katl-dev/*
        github: katl-dev/extensions
  defaults:
    systemExtensions:
      - bundle: registry.example/katl-dev/bird:v3.1.2-katl.1
        configuration:
          files:
            - path: /etc/bird.conf
              content: |
                router id from "bird0";
        units:
          - name: bird.service
            enable: true
            requiredForBootHealth: true
            dropIns:
              - name: 10-site.conf
                content: |
                  [Service]
                  RestartSec=2s
`, 1)
	payloadData := []byte("verified sysext bytes")
	payload := payloadbundle.DescribeBytes(payloadData, systemextensionbundle.SysextRole, systemextensionbundle.SysextMediaType, "katl-bird.raw")
	bundle := systemextensionbundle.Bundle{
		APIVersion: systemextensionbundle.APIVersion, Kind: systemextensionbundle.Kind,
		Name: "bird", ArtifactKind: systemextensionbundle.ArtifactKind,
		ArtifactVersion: "v3.1.2-katl.1", PayloadVersion: "v3.1.2",
		Architecture: "x86_64", SupportedRuntimeInterfaces: []string{"katl-runtime-1"},
		CreatedAt: "2026-07-25T12:00:00Z", Payloads: []systemextensionbundle.Descriptor{payload.Descriptor},
	}
	customManifest, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	customDigest := digestBytes(customManifest)
	resolveCalls := 0
	resolver := func(_ context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		resolveCalls++
		if !strings.HasPrefix(request.Reference, "registry.example/katl-dev/bird:v3.1.2-katl.1") ||
			request.Architecture != "x86_64" || request.RuntimeInterface != "katl-runtime-1" {
			t.Fatalf("resolve request = %#v", request)
		}
		return systemextensionbundle.Resolved{
			Reference:            request.Reference,
			OCIManifestDigest:    "sha256:" + strings.Repeat("a", 64),
			BundleManifestDigest: customDigest,
			BundleManifest:       customManifest,
			Bundle:               bundle,
			Payloads:             []systemextensionbundle.Payload{{Descriptor: payload.Descriptor, Data: payload.Data}},
		}, nil
	}
	policy := extensionprovenance.Policy{
		Provenance: extensionprovenance.Report,
		Sources:    []extensionprovenance.Source{{Repository: "registry.example/katl-dev/*", GitHub: "katl-dev/extensions"}},
	}
	policyDigest, err := policy.Digest(extensionrelease.ValidateRepository)
	if err != nil {
		t.Fatal(err)
	}
	record := extensionprovenance.Record{
		Repository: "registry.example/katl-dev/bird", OCIManifestDigest: "sha256:" + strings.Repeat("a", 64), PolicyDigest: policyDigest,
		Verdict: extensionprovenance.Unsigned, AttestationsListed: true,
		Writer:     extensionprovenance.Writer{Role: extensionprovenance.Workstation, KatlVersion: "2026.11.1"},
		Identities: []extensionprovenance.Identity{}, Evidence: []extensionprovenance.Evidence{},
	}
	archive, result, err := BuildArchive(BuildRequest{
		SourcePath:                writeSource(t, source),
		Planning:                  PlanningInputs{KatlosImage: testKatlosImage()},
		ResolveSystemExtension:    resolver,
		SystemExtensionAdmissions: map[string][]extensionprovenance.Record{"cp-1": {record}},
	})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	if resolveCalls != 1 {
		t.Fatalf("resolver calls = %d, want one for shared defaults", resolveCalls)
	}
	wantPinned := "registry.example/katl-dev/bird:v3.1.2-katl.1@sha256:" + strings.Repeat("a", 64)
	if len(result.Warnings) != 2 || result.Warnings[0].Node != "cp-1" || result.Warnings[1].Node != "worker-1" ||
		result.Warnings[0].Path != `spec.nodes["cp-1"].systemExtensions[repository="registry.example/katl-dev/bird"].bundle` ||
		result.Warnings[0].SuggestedValue != wantPinned || result.Warnings[1].SuggestedValue != wantPinned {
		t.Fatalf("compilation warnings = %#v", result.Warnings)
	}
	files := readTarFiles(t, archive)
	normalized := files["blobs/sha256/"+strings.TrimPrefix(result.Manifest.Source.NormalizedConfig.Digest, "sha256:")]
	for _, compilerOwned := range []string{"ociManifestDigest", "bundleManifestDigest", "artifactVersion", "payloadVersion", "supportedRuntimeInterfaces", "payloads"} {
		if bytes.Contains(normalized, []byte(compilerOwned)) {
			t.Fatalf("normalized ClusterConfig exposes compiler-owned system extension field %q:\n%s", compilerOwned, normalized)
		}
	}
	if len(result.Manifest.Cluster.SystemExtensions) != 1 {
		t.Fatalf("bundle records = %#v", result.Manifest.Cluster.SystemExtensions)
	}
	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected.InstallManifest.Node.SystemExtensions) != 1 ||
		selected.InstallManifest.Node.SystemExtensions[0].OCIManifestDigest != "sha256:"+strings.Repeat("a", 64) ||
		len(selected.SystemExtensionPayloads) != 1 ||
		!bytes.Equal(selected.SystemExtensionPayloads[0].Data, payloadData) {
		t.Fatalf("selected system extension material = %#v / %#v", selected.InstallManifest.Node.SystemExtensions, selected.SystemExtensionPayloads)
	}
	gotDigest, err := selected.InstallManifest.Node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
	if err != nil || gotDigest != policyDigest {
		t.Fatalf("install policy digest = %q, want %q (%v)", gotDigest, policyDigest, err)
	}
	wantAdmissions, err := json.Marshal([]extensionprovenance.Record{record})
	if err != nil {
		t.Fatal(err)
	}
	gotAdmissions, err := json.Marshal(selected.Node.SystemExtensionAdmissions)
	if err != nil || !bytes.Equal(gotAdmissions, wantAdmissions) {
		t.Fatalf("install admissions = %s, want %s (%v)", gotAdmissions, wantAdmissions, err)
	}
	worker, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "worker-1"})
	if err != nil || len(worker.Node.SystemExtensionAdmissions) != 0 {
		t.Fatalf("worker received another node's admissions: %#v, %v", worker.Node.SystemExtensionAdmissions, err)
	}

	t.Run("inherited record in install material", func(t *testing.T) {
		inherited := mutateBundleManifest(t, archive, func(bundle *BundleManifest) {
			for i := range bundle.Nodes {
				if bundle.Nodes[i].Name == "cp-1" {
					admission := &bundle.Nodes[i].SystemExtensionAdmissions[0]
					admission.Verdict = extensionprovenance.Inherited
					admission.Writer.Role = extensionprovenance.Node
				}
			}
		})
		if _, err := ReadSelectedNode(bytes.NewReader(inherited), ReadOptions{NodeName: "cp-1"}); err == nil || !strings.Contains(err.Error(), "workstation-written") {
			t.Fatalf("install material error = %v", err)
		}
	})
	// A required policy compiles only verified selections, and install material
	// is judged again whoever compiled it.
	t.Run("required policy", func(t *testing.T) {
		requiredPolicy := policy
		requiredPolicy.Provenance = extensionprovenance.Required
		requiredDigest, err := requiredPolicy.Digest(extensionrelease.ValidateRepository)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile("../../extensionprovenance/testdata/record.json")
		if err != nil {
			t.Fatal(err)
		}
		var verified extensionprovenance.Record
		if err := json.Unmarshal(data, &verified); err != nil {
			t.Fatal(err)
		}
		verified.Repository, verified.OCIManifestDigest, verified.PolicyDigest = record.Repository, record.OCIManifestDigest, requiredDigest
		unsigned := record
		unsigned.PolicyDigest = requiredDigest
		build := func(record extensionprovenance.Record) ([]byte, error) {
			records := []extensionprovenance.Record{record}
			archive, _, err := BuildArchive(BuildRequest{
				SourcePath:                writeSource(t, strings.Replace(source, "provenance: report", "provenance: required", 1)),
				Planning:                  PlanningInputs{KatlosImage: testKatlosImage()},
				ResolveSystemExtension:    resolver,
				SystemExtensionAdmissions: map[string][]extensionprovenance.Record{"cp-1": records, "worker-1": records},
			})
			return archive, err
		}

		if _, err := build(unsigned); err == nil || !strings.Contains(err.Error(), "requires verified provenance") {
			t.Fatalf("BuildArchive(unsigned) error = %v, want a refusal", err)
		}
		archive, err := build(verified)
		if err != nil {
			t.Fatalf("BuildArchive(verified) error = %v", err)
		}
		unverified := mutateBundleManifest(t, archive, func(bundle *BundleManifest) {
			for i := range bundle.Nodes {
				if bundle.Nodes[i].Name == "cp-1" {
					bundle.Nodes[i].SystemExtensionAdmissions = []extensionprovenance.Record{unsigned}
				}
			}
		})
		if _, err := ReadSelectedNode(bytes.NewReader(unverified), ReadOptions{NodeName: "cp-1"}); err == nil || !strings.Contains(err.Error(), "requires verified provenance") {
			t.Fatalf("install material error = %v, want a refusal", err)
		}
	})
	inspection, err := InspectSelectedNode(selected)
	if err != nil {
		t.Fatal(err)
	}
	foundMutableWarning := false
	for _, warning := range inspection.Warnings {
		if warning.Path == `spec.nodes["cp-1"].systemExtensions[repository="registry.example/katl-dev/bird"].bundle` && strings.Contains(warning.Message, wantPinned) {
			foundMutableWarning = true
		}
	}
	if !foundMutableWarning {
		t.Fatalf("inspection warnings = %#v", inspection.Warnings)
	}

	pinnedSource := strings.Replace(source, "registry.example/katl-dev/bird:v3.1.2-katl.1", wantPinned, 1)
	_, pinnedResult, err := BuildArchive(BuildRequest{
		SourcePath:             writeSource(t, pinnedSource),
		Planning:               PlanningInputs{KatlosImage: testKatlosImage()},
		ResolveSystemExtension: resolver,
	})
	if err != nil {
		t.Fatalf("BuildArchive(pinned) error = %v", err)
	}
	if len(pinnedResult.Warnings) != 0 {
		t.Fatalf("pinned compilation warnings = %#v", pinnedResult.Warnings)
	}
}

func assertReleaseKubernetesPayload(t *testing.T, payloads []KubernetesPayloadRecord, version string) {
	t.Helper()
	if len(payloads) != 1 {
		t.Fatalf("Kubernetes payloads = %#v", payloads)
	}
	selection, err := kubernetescompat.Resolve(kubernetescompat.Request{
		KubernetesVersion: version,
		Architecture:      "x86_64",
		RuntimeInterface:  "katl-runtime-1",
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	image, err := kubernetesbundle.ParseImageReference(selection.Bundle)
	if err != nil {
		t.Fatalf("ParseImageReference() error = %v", err)
	}
	payload := payloads[0]
	if payload.RequestedVersion != version ||
		payload.ResolvedPayloadVersion != version ||
		payload.Ref != selection.Bundle ||
		payload.OCIManifestDigest != payloadbundle.ManifestDigest(image) ||
		payload.ArtifactVersion != "" ||
		payload.ResolverVersion != "release-compatibility-v1" ||
		payload.Architecture != "x86_64" ||
		len(payload.SupportedRuntimeInterfaces) != 1 ||
		payload.SupportedRuntimeInterfaces[0] != "katl-runtime-1" {
		t.Fatalf("Kubernetes payload = %#v", payload)
	}
}

func TestBuildArchiveCompilesBoundedNativeKubeadmInputByRole(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "kubeadm.yaml")
	writeFile(t, configPath, `apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
apiServer:
  extraArgs:
    - name: profiling
      value: "false"
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
shutdownGracePeriod: 45s
`)
	patchesDir := filepath.Join(dir, "kubeadm-patches")
	if err := os.MkdirAll(patchesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(patchesDir, "kube-apiserver0+merge.yaml"), "metadata:\n  labels:\n    katl.dev/profile: homelab\n")
	writeFile(t, filepath.Join(patchesDir, "kubeletconfiguration0+merge.yaml"), "shutdownGracePeriod: 45s\n")
	source := strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    kubeadm:\n      configFile: ./kubeadm.yaml\n      patchesDir: ./kubeadm-patches", 1)
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, source)
	archive, result, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}

	controlPlane, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode(control-plane) error = %v", err)
	}
	cp := controlPlane.KubeadmConfigs["control-plane"]
	cpConfig := string(cp.Config.Content)
	for _, want := range []string{"kind: InitConfiguration", "criSocket: unix:///run/containerd/containerd.sock", "value: katl.dev/zone=rack-a", "key: node-role.kubernetes.io/control-plane", "kind: ClusterConfiguration", "kubernetesVersion: v1.36.1", "name: profiling", "kind: KubeletConfiguration", "volumePluginDir: /var/lib/kubelet/plugins/volume/exec", "directory: /etc/katl/kubeadm/control-plane/patches"} {
		if !strings.Contains(cpConfig, want) {
			t.Fatalf("control-plane kubeadm input missing %q:\n%s", want, cpConfig)
		}
	}
	cpDocuments, err := decodeKubeadmDocuments(cp.Config.Content)
	if err != nil {
		t.Fatal(err)
	}
	if got := nestedString(kubeadmDocument(cpDocuments, "KubeletConfiguration"), "systemReserved", "memory"); got != "1Gi" {
		t.Fatalf("native kubelet config without memory reservation = %q, want 1Gi", got)
	}
	if len(cp.Patches) != 2 || cp.Patches[0].RenderPath != "/etc/katl/kubeadm/control-plane/patches/kube-apiserver0+merge.yaml" {
		t.Fatalf("control-plane patches = %#v", cp.Patches)
	}

	worker, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "worker-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode(worker) error = %v", err)
	}
	workerPlan := worker.KubeadmConfigs["worker"]
	workerConfig := string(workerPlan.Config.Content)
	for _, want := range []string{"kind: JoinConfiguration", "kind: KubeletConfiguration", "volumePluginDir: /var/lib/kubelet/plugins/volume/exec", "directory: /etc/katl/kubeadm/worker/patches"} {
		if !strings.Contains(workerConfig, want) {
			t.Fatalf("worker kubeadm input missing %q:\n%s", want, workerConfig)
		}
	}
	if strings.Contains(workerConfig, "kind: ClusterConfiguration") || strings.Contains(workerConfig, "name: profiling") {
		t.Fatalf("worker kubeadm input contains control-plane documents:\n%s", workerConfig)
	}
	if len(workerPlan.Patches) != 1 || workerPlan.Patches[0].RenderPath != "/etc/katl/kubeadm/worker/patches/kubeletconfiguration0+merge.yaml" {
		t.Fatalf("worker patches = %#v", workerPlan.Patches)
	}

	writeFile(t, filepath.Join(patchesDir, "kubeletconfiguration0+merge.yaml"), "shutdownGracePeriod: 60s\n")
	_, changed, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive(changed kubeadm input) error = %v", err)
	}
	if changed.Manifest.Source.SourceDigest == result.Manifest.Source.SourceDigest {
		t.Fatalf("source digest did not change with referenced kubeadm input: %s", changed.Manifest.Source.SourceDigest)
	}
}

func TestBuildArchiveAddsPerNodeKubeletConfiguration(t *testing.T) {
	dir := t.TempDir()
	kubeletPath := filepath.Join(dir, "worker-kubelet.yaml")
	writeFile(t, kubeletPath, `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
systemReserved:
  cpu: 500m
  memory: 1Gi
topologyManagerPolicy: restricted
`)
	source := strings.Replace(validSourceConfig(), "      kubernetes:\n        labels:\n          katl.dev/pool: workers", "      kubernetes:\n        kubelet:\n          configFile: ./worker-kubelet.yaml\n        labels:\n          katl.dev/pool: workers", 1)
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, source)
	archive, result, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "worker-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	if selected.NodeMaterial.KubeadmConfig.Ref != "node-worker-1" || !selected.NodeMaterial.KubeadmConfig.NodeLocalKubelet || selected.InstallManifest.Node.Kubernetes.Kubeadm.ConfigRef != "node-worker-1" {
		t.Fatalf("selected kubeadm ref = %#v / %#v", selected.NodeMaterial.KubeadmConfig, selected.InstallManifest.Node.Kubernetes.Kubeadm)
	}
	plan, ok := selected.KubeadmConfigs["node-worker-1"]
	if !ok || !plan.NodeLocalKubelet || !plan.SharedKubeletBase || len(plan.Patches) != 1 {
		t.Fatalf("per-node kubeadm plan = %#v", selected.KubeadmConfigs)
	}
	if !strings.Contains(string(plan.Config.Content), "directory: /etc/katl/kubeadm/node-worker-1/patches") || strings.Contains(string(plan.Config.Content), "topologyManagerPolicy: restricted") || !strings.Contains(string(plan.Patches[0].Content), "topologyManagerPolicy: restricted") || strings.Contains(string(plan.Patches[0].Content), "kind: KubeletConfiguration") {
		t.Fatalf("per-node kubelet material = config %s patch %s", plan.Config.Content, plan.Patches[0].Content)
	}
	report, err := InspectSelectedNode(selected)
	if err != nil {
		t.Fatalf("InspectSelectedNode() error = %v", err)
	}
	if report.Effective.Kubernetes.Kubelet == nil || report.Effective.Kubernetes.Kubelet.ConfigFile != "./worker-kubelet.yaml" || report.Derived.KubeadmConfig != "node-worker-1" {
		t.Fatalf("resolved kubelet config = %#v", report)
	}
	data, err := os.ReadFile(kubeletPath)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, kubeletPath, strings.Replace(string(data), "500m", "750m", 1))
	_, changed, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("changed BuildArchive() error = %v", err)
	}
	if changed.Manifest.Source.SourceDigest == result.Manifest.Source.SourceDigest {
		t.Fatalf("source digest did not include per-node kubelet input: %s", changed.Manifest.Source.SourceDigest)
	}
}

func TestBuildArchiveLayersDefaultKubeletConfiguration(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "default-kubelet.yaml"), `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
maxPods: 110
`)
	writeFile(t, filepath.Join(dir, "worker-kubelet.yaml"), `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
maxPods: 120
`)
	source := strings.Replace(validSourceConfig(), "  defaults:\n", "  defaults:\n    kubernetes:\n      kubelet:\n        configFile: ./default-kubelet.yaml\n", 1)
	source = strings.Replace(source, "      kubernetes:\n        labels:\n          katl.dev/pool: workers", "      kubernetes:\n        kubelet:\n          configFile: ./worker-kubelet.yaml\n        labels:\n          katl.dev/pool: workers", 1)
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, source)

	archive, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	for _, test := range []struct {
		node       string
		configFile string
		maxPods    string
		source     string
		kind       string
	}{
		{node: "cp-1", configFile: "./default-kubelet.yaml", maxPods: "110", source: "spec.defaults.kubernetes.kubelet.configFile", kind: "default"},
		{node: "worker-1", configFile: "./worker-kubelet.yaml", maxPods: "120", source: `spec.nodes["worker-1"].kubernetes.kubelet.configFile`, kind: "node"},
	} {
		t.Run(test.node, func(t *testing.T) {
			selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: test.node, AllowMissingKatlosImage: true})
			if err != nil {
				t.Fatalf("ReadSelectedNode() error = %v", err)
			}
			ref := nodeKubeadmConfigRef(test.node)
			plan, ok := selected.KubeadmConfigs[ref]
			if selected.NodeMaterial.KubeadmConfig.Ref != ref || !ok || !plan.NodeLocalKubelet {
				t.Fatalf("selected kubeadm plan = %#v / %#v", selected.NodeMaterial.KubeadmConfig, selected.KubeadmConfigs)
			}
			if !plan.SharedKubeletBase || strings.Contains(string(plan.Config.Content), "maxPods:") || !strings.Contains(string(plan.Patches[0].Content), "maxPods: "+test.maxPods) {
				t.Fatalf("explicit node overlay leaked into shared base: %#v", plan)
			}
			patches, err := decodeKubeadmDocuments(plan.Patches[0].Content)
			if err != nil {
				t.Fatal(err)
			}
			if got := nestedString(patches[0], "systemReserved", "memory"); got != "" {
				t.Fatalf("node-local patch contains an unselected memory reservation: %q", got)
			}
			if got := nestedString(patches[0], "volumePluginDir"); got != "" {
				t.Fatalf("node-local patch contains an unselected volume plugin directory: %q", got)
			}

			report, err := InspectSelectedNode(selected)
			if err != nil {
				t.Fatalf("InspectSelectedNode() error = %v", err)
			}
			if report.Effective.Kubernetes.Kubelet == nil || report.Effective.Kubernetes.Kubelet.ConfigFile != test.configFile || report.Derived.KubeadmConfig != ref {
				t.Fatalf("resolved kubelet config = %#v", report)
			}
			path := fmt.Sprintf(`spec.nodes[%q].kubernetes.kubelet.configFile`, test.node)
			if !slices.Contains(report.Provenance, FieldProvenance{Path: path, Source: test.source, Kind: test.kind}) {
				t.Fatalf("kubelet provenance = %#v", report.Provenance)
			}
		})
	}
}

func TestBuildArchiveRejectsInvalidPerNodeKubeletConfiguration(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "wrong kind", content: "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: NotKubelet\ncpuManagerPolicy: static\n", want: "kind must be KubeletConfiguration"},
		{name: "multiple documents", content: "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\ncpuManagerPolicy: static\n---\nfoo: bar\n", want: "multiple YAML documents"},
		{name: "Katl-owned path", content: "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nvolumePluginDir: /var/lib/kubelet/plugins/custom\n", want: "host path /var/lib/kubelet/plugins/custom is denied"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "worker-kubelet.yaml"), test.content)
			source := strings.Replace(validSourceConfig(), "      kubernetes:\n        labels:\n          katl.dev/pool: workers", "      kubernetes:\n        kubelet:\n          configFile: ./worker-kubelet.yaml\n        labels:\n          katl.dev/pool: workers", 1)
			sourcePath := filepath.Join(dir, "cluster.yaml")
			writeFile(t, sourcePath, source)
			_, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
			if err == nil || !strings.Contains(err.Error(), `spec.nodes["worker-1"].kubernetes.kubelet.configFile`) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("BuildArchive() error = %v, want public path and %q", err, test.want)
			}
		})
	}
}

func TestBuildArchiveRequiresConcreteKubeletConfiguration(t *testing.T) {
	defaultSource := strings.Replace(validSourceConfig(), "    access:\n", "    kubernetes:\n      kubelet: {}\n    access:\n", 1)
	if _, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, defaultSource)}); err == nil || !strings.Contains(err.Error(), "spec.defaults.kubernetes.kubelet.configFile is required") {
		t.Fatalf("default BuildArchive() error = %v", err)
	}
	emptySource := strings.Replace(validSourceConfig(), "      kubernetes:\n        labels:\n          katl.dev/pool: workers", "      kubernetes:\n        kubelet:\n          configFile: \"\"\n        labels:\n          katl.dev/pool: workers", 1)
	if _, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, emptySource)}); err == nil || !strings.Contains(err.Error(), `spec.nodes["worker-1"].kubernetes.kubelet.configFile is required`) {
		t.Fatalf("empty BuildArchive() error = %v", err)
	}
}

func TestBuildArchiveRendersExactKubernetesAddressPerNode(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "      kubernetes:\n        labels:\n          katl.dev/zone: rack-a", "      kubernetes:\n        address: 10.254.1.1\n        labels:\n          katl.dev/zone: rack-a", 1)
	source = strings.Replace(source, "      kubernetes:\n        labels:\n          katl.dev/pool: workers", "      kubernetes:\n        address: 10.254.1.3\n        labels:\n          katl.dev/pool: workers", 1)
	archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}

	controlPlane, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode(control-plane) error = %v", err)
	}
	cpDocuments, err := decodeKubeadmDocuments(controlPlane.KubeadmConfigs["control-plane"].Config.Content)
	if err != nil {
		t.Fatal(err)
	}
	init := kubeadmDocument(cpDocuments, "InitConfiguration")
	if got := nestedString(init, "localAPIEndpoint", "advertiseAddress"); got != "10.254.1.1" {
		t.Fatalf("control-plane advertiseAddress = %q", got)
	}
	if got := kubeletNodeIP(init); got != "10.254.1.1" {
		t.Fatalf("control-plane kubelet node-ip = %q", got)
	}

	worker, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "worker-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode(worker) error = %v", err)
	}
	workerDocuments, err := decodeKubeadmDocuments(worker.KubeadmConfigs["worker"].Config.Content)
	if err != nil {
		t.Fatal(err)
	}
	if got := kubeletNodeIP(kubeadmDocument(workerDocuments, "JoinConfiguration")); got != "10.254.1.3" {
		t.Fatalf("worker kubelet node-ip = %q", got)
	}
}

func TestBuildArchiveLeavesKubernetesAddressAutomaticWhenOmitted(t *testing.T) {
	archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, validSourceConfig())})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	controlPlane, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	documents, err := decodeKubeadmDocuments(controlPlane.KubeadmConfigs["control-plane"].Config.Content)
	if err != nil {
		t.Fatal(err)
	}
	init := kubeadmDocument(documents, "InitConfiguration")
	if got := nestedString(init, "localAPIEndpoint", "advertiseAddress"); got != "" {
		t.Fatalf("advertiseAddress = %q, want automatic selection", got)
	}
	if got := kubeletNodeIP(init); got != "" {
		t.Fatalf("kubelet node-ip = %q, want automatic selection", got)
	}
}

func TestBuildArchiveRejectsConflictingKatlOwnedKubeadmValues(t *testing.T) {
	tests := []struct {
		name   string
		config string
		want   string
	}{
		{
			name: "Kubernetes version",
			config: `apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
kubernetesVersion: v1.35.0
`,
			want: "does not match spec.kubernetes.version",
		},
		{
			name: "CRI socket",
			config: `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
nodeRegistration:
  criSocket: unix:///run/crio/crio.sock
`,
			want: "nodeRegistration.criSocket must be",
		},
		{
			name: "control-plane taints",
			config: `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
nodeRegistration:
  taints:
    - key: node-role.kubernetes.io/control-plane
      effect: NoSchedule
`,
			want: "nodeRegistration.taints must be empty",
		},
		{
			name: "volume plugin directory",
			config: `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
volumePluginDir: other
`,
			want: "volumePluginDir must be",
		},
		{
			name: "kubelet node IP",
			config: `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
nodeRegistration:
  kubeletExtraArgs:
    - name: node-ip
      value: 10.254.1.1
`,
			want: "node-ip is supplied from nodes[].kubernetes.address",
		},
		{
			name: "kubelet node labels",
			config: `apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
nodeRegistration:
  kubeletExtraArgs:
    - name: node-labels
      value: example.com/pool=a
`,
			want: "node-labels is supplied from nodes[].kubernetes.labels",
		},
		{
			name: "join taints",
			config: `apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
nodeRegistration:
  taints:
    - key: dedicated
      effect: NoSchedule
`,
			want: "configure node taints in nodes[].kubernetes.taints",
		},
		{
			name: "local API advertise address",
			config: `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
localAPIEndpoint:
  advertiseAddress: 10.254.1.1
`,
			want: "advertiseAddress is supplied from nodes[].kubernetes.address",
		},
		{
			name: "join local API advertise address",
			config: `apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
controlPlane:
  localAPIEndpoint:
    advertiseAddress: 10.254.1.3
`,
			want: "advertiseAddress is supplied from nodes[].kubernetes.address",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "kubeadm.yaml"), tt.config)
			source := strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    kubeadm:\n      configFile: ./kubeadm.yaml", 1)
			sourcePath := filepath.Join(dir, "cluster.yaml")
			writeFile(t, sourcePath, source)
			_, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("BuildArchive() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestBuildArchiveRejectsInvalidKubernetesAddress(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "      kubernetes:\n        labels:\n          katl.dev/zone: rack-a", "      kubernetes:\n        address: 10.254.1.0/31\n        labels:\n          katl.dev/zone: rack-a", 1)
	_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
	if err == nil || !strings.Contains(err.Error(), "must be a literal unicast IP address") {
		t.Fatalf("BuildArchive() error = %v", err)
	}
}

func TestBuildArchiveRequiresExplicitKubernetesVersion(t *testing.T) {
	for _, source := range []string{
		strings.Replace(validSourceConfig(), "  kubernetes:\n    version: v1.36.1\n", "", 1),
		strings.Replace(validSourceConfig(), "    version: v1.36.1", `    version: ""`, 1),
	} {
		_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
		if err == nil || !strings.Contains(err.Error(), "spec.kubernetes.version is required") {
			t.Fatalf("BuildArchive() error = %v, want required public version path", err)
		}
	}
}

func TestBuildArchiveRequiresKubernetesAddressPerNode(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "  defaults:\n", "  defaults:\n    kubernetes:\n      address: 10.254.1.1\n", 1)
	_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
	if err == nil || !strings.Contains(err.Error(), "must be set per node") {
		t.Fatalf("BuildArchive() error = %v", err)
	}
}

func TestBuildArchiveRejectsUnsafeAdvancedKubeadmInput(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "kubeadm.yaml"), `apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
apiServer:
  extraVolumes:
    - name: host-ssh
      hostPath: /etc/ssh
      mountPath: /safe/in-container
`)
	source := strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    kubeadm:\n      configFile: ./kubeadm.yaml", 1)
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, source)
	_, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err == nil || !strings.Contains(err.Error(), "host path /etc/ssh is denied") {
		t.Fatalf("BuildArchive() error = %v", err)
	}
}

func TestBuildArchiveRejectsEmptyAdvancedKubeadmInput(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    kubeadm: {}", 1)
	_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
	if err == nil || !strings.Contains(err.Error(), "spec.kubernetes.kubeadm.configFile is required") {
		t.Fatalf("BuildArchive() error = %v", err)
	}
}

func TestBuildArchiveDefaultsMinimalSource(t *testing.T) {
	sourcePath := writeSource(t, `apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: lab
spec:
  managementAuthentication: trusted-network
  kubernetes:
    version: v1.36.1
  defaults:
    access:
      ssh:
        authorizedKeys:
          - `+testSSHKey+`
  nodes:
    - name: cp-1
      controlPlane: true
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-root
      management:
        address: 192.0.2.11
`)
	archive, result, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	if result.Manifest.Cluster.BootstrapInventory.ControlPlaneEndpoint.String() != "192.0.2.11:6443" {
		t.Fatalf("bootstrap inventory = %#v", result.Manifest.Cluster.BootstrapInventory)
	}
	assertReleaseKubernetesPayload(t, result.Manifest.Cluster.KubernetesPayloads, "v1.36.1")
	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	if selected.InstallManifest.Node.Identity.Hostname != "cp-1" || selected.InstallManifest.Node.Bootstrap.Access.CredentialRef != "" {
		t.Fatalf("defaulted install manifest = %#v", selected.InstallManifest)
	}
	defaultNetwork := nativeFile(selected.NodeMaterial.NativeEtcFiles, "/etc/systemd/network/10-lan.network")
	if defaultNetwork == nil || !strings.Contains(defaultNetwork.Content, "[Match]\nType=ether\nKind=!*\n") || !strings.Contains(defaultNetwork.Content, "RequiredForOnline=routable") || !strings.Contains(defaultNetwork.Content, "DHCP=yes") {
		t.Fatalf("defaulted networkd files = %#v", selected.NodeMaterial.NativeEtcFiles)
	}
	if selected.NodeMaterial.KubeadmConfig.Ref != "control-plane" || selected.KubeadmConfigs["control-plane"].Config.RenderPath == "" {
		t.Fatalf("defaulted kubeadm = material %#v configs %#v", selected.NodeMaterial.KubeadmConfig, selected.KubeadmConfigs)
	}
	if config := string(selected.KubeadmConfigs["control-plane"].Config.Content); !strings.Contains(config, "volumePluginDir: /var/lib/kubelet/plugins/volume/exec") || !strings.Contains(config, "taints: []") || !strings.Contains(config, "podSubnet: 10.244.0.0/16") || !strings.Contains(config, "serviceSubnet: 10.96.0.0/12") {
		t.Fatalf("defaulted kubeadm does not keep plugins on writable state, allow control-plane scheduling, and declare the Pod and Service networks:\n%s", config)
	}
}

func TestBuildArchiveReservesSystemMemoryByDefault(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, validSourceConfig())

	archive, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	for _, node := range []struct{ name, ref string }{{"cp-1", "control-plane"}, {"worker-1", "worker"}} {
		selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: node.name, AllowMissingKatlosImage: true})
		if err != nil {
			t.Fatalf("ReadSelectedNode(%s) error = %v", node.name, err)
		}
		config := selected.KubeadmConfigs[node.ref].Config.Content
		documents, err := decodeKubeadmDocuments(config)
		if err != nil {
			t.Fatal(err)
		}
		if got := nestedString(kubeadmDocument(documents, "KubeletConfiguration"), "systemReserved", "memory"); got != "1Gi" {
			t.Fatalf("%s system memory reservation = %q, want 1Gi", node.name, got)
		}
	}
}

func TestBuildArchiveOverridesSystemMemoryReservation(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "kubeadm.yaml"), `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
systemReserved:
  cpu: 250m
  memory: 3Gi
allowedUnsafeSysctls:
  - net.ipv4.*
`)
	writeFile(t, filepath.Join(dir, "worker-kubelet.yaml"), `apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
systemReserved:
  memory: 4Gi
allowedUnsafeSysctls: null
`)
	source := strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    kubeadm:\n      configFile: ./kubeadm.yaml", 1)
	source = strings.Replace(source, "      kubernetes:\n        labels:\n          katl.dev/pool: workers", "      kubernetes:\n        kubelet:\n          configFile: ./worker-kubelet.yaml\n        labels:\n          katl.dev/pool: workers", 1)
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, source)

	archive, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	for _, node := range []struct {
		name, ref, want string
	}{
		{name: "cp-1", ref: "control-plane", want: "3Gi"},
		{name: "worker-1", ref: "node-worker-1", want: "3Gi"},
	} {
		selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: node.name, AllowMissingKatlosImage: true})
		if err != nil {
			t.Fatalf("ReadSelectedNode(%s) error = %v", node.name, err)
		}
		documents, err := decodeKubeadmDocuments(selected.KubeadmConfigs[node.ref].Config.Content)
		if err != nil {
			t.Fatal(err)
		}
		if got := nestedString(kubeadmDocument(documents, "KubeletConfiguration"), "systemReserved", "memory"); got != node.want {
			t.Fatalf("%s system memory reservation = %q, want %q", node.name, got, node.want)
		}
		if node.name == "worker-1" {
			patches, err := decodeKubeadmDocuments(selected.KubeadmConfigs[node.ref].Patches[0].Content)
			if err != nil {
				t.Fatal(err)
			}
			patch := patches[0]
			if nestedString(patch, "systemReserved", "cpu") != "" || nestedString(patch, "systemReserved", "memory") != "4Gi" {
				t.Fatalf("patch must contain only the explicit node memory reservation: %#v", patch)
			}
			if value, exists := patch["allowedUnsafeSysctls"]; !exists || value != nil {
				t.Fatalf("patch must retain the explicit field deletion: %#v", patch)
			}
		}
	}
}

func TestBuildArchiveKeepsOperatorClusterConfigurationAuthoritative(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "kubeadm.yaml"), `apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
clusterName: operator-cluster
`)
	source := strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    kubeadm:\n      configFile: ./kubeadm.yaml", 1)
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, source)

	archive, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	config := string(selected.KubeadmConfigs["control-plane"].Config.Content)
	if !strings.Contains(config, "clusterName: operator-cluster") {
		t.Fatalf("control-plane kubeadm input lost operator ClusterConfiguration:\n%s", config)
	}
	if strings.Contains(config, "podSubnet:") || strings.Contains(config, "serviceSubnet:") {
		t.Fatalf("control-plane kubeadm input silently supplemented operator ClusterConfiguration:\n%s", config)
	}
}

func TestBuildArchiveAcceptsCommonNetworkingThroughNativeKubeadm(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "kubeadm.yaml"), `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
skipPhases:
  - addon/kube-proxy
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
networking:
  podSubnet: 172.20.0.0/16
  serviceSubnet: 172.21.0.0/16
---
apiVersion: kubeproxy.config.k8s.io/v1alpha1
kind: KubeProxyConfiguration
mode: nftables
`)
	source := strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    kubeadm:\n      configFile: ./kubeadm.yaml", 1)
	sourcePath := filepath.Join(dir, "cluster.yaml")
	writeFile(t, sourcePath, source)
	archive, _, err := BuildArchive(BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	config := selected.KubeadmConfigs["control-plane"].Config.Content
	documents, err := decodeKubeadmDocuments(config)
	if err != nil {
		t.Fatalf("decode control-plane kubeadm input: %v", err)
	}
	init := kubeadmDocument(documents, "InitConfiguration")
	skipPhases, _ := init["skipPhases"].([]any)
	if len(skipPhases) != 1 || skipPhases[0] != "addon/kube-proxy" {
		t.Fatalf("InitConfiguration.skipPhases = %#v", skipPhases)
	}
	cluster := kubeadmDocument(documents, "ClusterConfiguration")
	if got := nestedString(cluster, "networking", "podSubnet"); got != "172.20.0.0/16" {
		t.Fatalf("ClusterConfiguration.networking.podSubnet = %q", got)
	}
	if got := nestedString(cluster, "networking", "serviceSubnet"); got != "172.21.0.0/16" {
		t.Fatalf("ClusterConfiguration.networking.serviceSubnet = %q", got)
	}
	proxy := kubeadmDocument(documents, "KubeProxyConfiguration")
	if got, _ := proxy["mode"].(string); got != "nftables" {
		t.Fatalf("KubeProxyConfiguration.mode = %q", got)
	}
}

func TestBuildArchiveRequiresControlPlaneNode(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "      controlPlane: true\n", "", 1)
	_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
	if err == nil || !strings.Contains(err.Error(), "at least one node with controlPlane: true") {
		t.Fatalf("BuildArchive() error = %v, want missing control-plane guidance", err)
	}
}

func TestBuildArchiveAccountsForOperationInputsWithoutAddingThemToIntent(t *testing.T) {
	image := testKatlosImage()
	bundle := "ghcr.io/katl-dev/kubernetes@sha256:" + strings.Repeat("a", 64)
	archive, result, err := BuildArchive(BuildRequest{
		SourcePath: writeSource(t, validSourceConfig()),
		Planning: PlanningInputs{
			KatlosImage:      image,
			KubernetesBundle: bundle,
			BootstrapAccess: map[string]inventory.Access{
				"cp-1": {Method: "agent", CredentialRef: "vsock:1234:10240"},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{ExpectedDigest: result.Digest, NodeName: "cp-1"})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	if selected.InstallManifest.KatlosImage != image {
		t.Fatalf("operation KatlOS image = %#v", selected.InstallManifest.KatlosImage)
	}
	if got := selected.InstallManifest.Node.Bootstrap.Access.CredentialRef; got != "vsock:1234:10240" {
		t.Fatalf("operation bootstrap access = %q", got)
	}
	if got := result.Manifest.Cluster.KubernetesPayloads[0].Ref; got != bundle {
		t.Fatalf("operation Kubernetes bundle = %q", got)
	}
	files := readTarFiles(t, archive)
	normalized := files["blobs/sha256/"+strings.TrimPrefix(result.Manifest.Source.NormalizedConfig.Digest, "sha256:")]
	for _, internal := range []string{"katlosImage", bundle, "credentialRef", "vsock:1234:10240"} {
		if bytes.Contains(normalized, []byte(internal)) {
			t.Fatalf("normalized ClusterConfig contains operation input %q:\n%s", internal, normalized)
		}
	}
}

func TestBuildArchiveDefersKatlosImageToInstallMedia(t *testing.T) {
	archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, validSourceConfig())})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	defaultImage := manifest.KatlosImage{
		LocalRef: "images/katlos-install.squashfs", SHA256: strings.Repeat("a", 64),
		SizeBytes: 1024, Version: "2026.7.0", Architecture: "x86_64",
		RuntimeInterface: "katl-runtime-1", Role: "install",
	}
	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", DefaultKatlosImage: defaultImage})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	if !selected.KatlosImageFromMedia || selected.InstallManifest.KatlosImage != defaultImage {
		t.Fatalf("selected media image = %#v, from media = %v", selected.InstallManifest.KatlosImage, selected.KatlosImageFromMedia)
	}
	if _, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1"}); err == nil || !strings.Contains(err.Error(), "katlosImage") {
		t.Fatalf("ReadSelectedNode() error = %v, want missing media image rejection", err)
	}
	selected, err = ReadSelectedNode(bytes.NewReader(archive), ReadOptions{NodeName: "cp-1", AllowMissingKatlosImage: true})
	if err != nil {
		t.Fatalf("ReadSelectedNode() runtime rendering error = %v", err)
	}
	if !manifest.KatlosImageEmpty(selected.InstallManifest.KatlosImage) || selected.KatlosImageFromMedia {
		t.Fatalf("selected runtime image = %#v, from media = %v", selected.InstallManifest.KatlosImage, selected.KatlosImageFromMedia)
	}
}

func TestBuildArchiveRejectsUnsafeDiskDefaults(t *testing.T) {
	_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, strings.Replace(validSourceConfig(), "minSizeMiB: 65536", "serial: shared-root", 1))})
	if err == nil || !strings.Contains(err.Error(), "identifying selectors byID, wwn, serial, byPath, gptGUID, and name must be set per node") {
		t.Fatalf("BuildArchive() error = %v, want unsafe disk defaults", err)
	}
}

func TestBuildArchiveRejectsUnsafeStorageDefaults(t *testing.T) {
	tests := []struct {
		name        string
		old         string
		replacement string
		want        string
	}{
		{name: "by ID", old: "              minSizeMiB: 1024\n", replacement: "              byID: /dev/disk/by-id/shared-data\n", want: "spec.defaults.storage.volumes[0].selector.disk.byID identifies a target"},
		{name: "WWN", old: "              minSizeMiB: 1024\n", replacement: "              wwn: shared-data\n", want: "spec.defaults.storage.volumes[0].selector.disk.wwn identifies a target"},
		{name: "serial", old: "              minSizeMiB: 1024\n", replacement: "              serial: shared-data\n", want: "spec.defaults.storage.volumes[0].selector.disk.serial identifies a target"},
		{name: "partition by ID", old: "            disk:\n              minSizeMiB: 1024\n", replacement: "            partition:\n              byID: /dev/disk/by-id/shared-data-part1\n", want: "spec.defaults.storage.volumes[0].selector.partition identifies a target"},
		{name: "partition UUID", old: "            disk:\n              minSizeMiB: 1024\n", replacement: "            partition:\n              partUUID: 01234567-89ab-cdef-0123-456789abcdef\n", want: "spec.defaults.storage.volumes[0].selector.partition identifies a target"},
		{name: "filesystem UUID", old: "            disk:\n              minSizeMiB: 1024\n", replacement: "            partition:\n              filesystemUUID: shared-data\n", want: "spec.defaults.storage.volumes[0].selector.partition identifies a target"},
		{name: "convention partition", old: "            disk:\n              minSizeMiB: 1024\n", replacement: "            partition:\n              byVolumeName: true\n", want: "spec.defaults.storage.volumes[0].selector.partition identifies a target"},
		{name: "wipe", old: "          filesystem: xfs\n", replacement: "          filesystem: xfs\n          wipe: true\n", want: "spec.defaults.storage.volumes[0].wipe must not be true"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := strings.Replace(validSourceConfig(), test.old, test.replacement, 1)
			_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("BuildArchive() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestBuildArchiveAcceptsSafeStorageDefaultsAndNodeAuthority(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "          filesystem: xfs\n", "          filesystem: xfs\n          wipe: false\n", 1)
	source = strings.Replace(source, "                byID: /dev/disk/by-id/ata-cp-data\n", "                byID: /dev/disk/by-id/ata-cp-data\n            wipe: true\n", 1)
	if _, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)}); err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
}

func TestBuildArchiveRejectsRemovedIntentMechanisms(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "KatlOS image",
			raw:  strings.Replace(validSourceConfig(), "  defaults:\n", "  katlosImage: {}\n  defaults:\n", 1),
			want: "spec.katlosImage: field is not supported",
		},
		{
			name: "wipe authorization",
			raw:  strings.Replace(validSourceConfig(), "      systemDisk:\n", "      wipeTarget: true\n      systemDisk:\n", 1),
			want: "spec.defaults.install.wipeTarget: field is not supported",
		},
		{
			name: "hostname alias",
			raw:  strings.Replace(validSourceConfig(), "      ssh:\n", "      hostname: cp-alias\n      ssh:\n", 1),
			want: "spec.defaults.access.hostname: field is not supported",
		},
		{
			name: "identity access block",
			raw:  strings.Replace(validSourceConfig(), "    access:\n", "    identity:\n", 1),
			want: "spec.defaults.identity: field is not supported",
		},
		{
			name: "bootstrap management block",
			raw:  strings.Replace(validSourceConfig(), "      management:\n", "      bootstrap:\n", 1),
			want: "spec.nodes[\"cp-1\"].bootstrap: field is not supported",
		},
		{
			name: "target disk defaults",
			raw:  strings.Replace(validSourceConfig(), "      systemDisk:\n        minSizeMiB:", "      targetDiskDefaults:\n        minSizeMiB:", 1),
			want: "spec.defaults.install.targetDiskDefaults: field is not supported",
		},
		{
			name: "target disk",
			raw: strings.Replace(validSourceConfig(),
				"      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-cp-root",
				"      install:\n        targetDisk:\n          byID: /dev/disk/by-id/ata-cp-root", 1),
			want: "spec.nodes[\"cp-1\"].install.targetDisk: field is not supported",
		},
		{
			name: "extra disks",
			raw: strings.Replace(validSourceConfig(),
				"      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-cp-root",
				"      install:\n        extraDisks: []\n        systemDisk:\n          byID: /dev/disk/by-id/ata-cp-root", 1),
			want: "spec.nodes[\"cp-1\"].install.extraDisks: field is not supported",
		},
		{
			name: "install volumes",
			raw: strings.Replace(validSourceConfig(),
				"      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-cp-root",
				"      install:\n        volumes: []\n        systemDisk:\n          byID: /dev/disk/by-id/ata-cp-root", 1),
			want: "spec.nodes[\"cp-1\"].install.volumes: field is not supported",
		},
		{
			name: "storage disks",
			raw:  strings.Replace(validSourceConfig(), "    storage:\n      volumes:\n", "    storage:\n      disks:\n", 1),
			want: "spec.defaults.storage.disks: field is not supported",
		},
		{
			name: "host configuration sets",
			raw:  strings.Replace(validSourceConfig(), "      fileSets:\n", "      sets:\n", 1),
			want: "spec.defaults.hostConfiguration.sets: field is not supported",
		},
		{
			name: "sysfs name",
			raw: strings.Replace(validSourceConfig(), "    hostConfiguration:\n", `    hostConfiguration:
      sysfs:
        - name: /sys/module/printk/parameters/time
          value: N
`, 1),
			want: "spec.defaults.hostConfiguration.sysfs[0].name: field is not supported",
		},
		{
			name: "file set notify",
			raw:  strings.Replace(validSourceConfig(), "        common-network:\n", "        common-network:\n          notify: {}\n", 1),
			want: "spec.defaults.hostConfiguration.fileSets.common-network.notify: field is not supported",
		},
		{
			name: "removed BGP configuration",
			raw: strings.Replace(validSourceConfig(), "    port: 6443\n", `    port: 6443
    advertisement:
      vip: 10.40.0.10
      bgp:
        localASN: 64512
        peers:
          - address: 10.0.0.1
            asn: 64500
        routeExchanges: []
`, 1),
			want: "spec.controlPlaneEndpoint.advertisement.bgp: field is not supported",
		},
		{
			name: "Kubernetes bundle",
			raw:  strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    bundle: ghcr.io/katl-dev/kubernetes:v1.36.1-katl.1", 1),
			want: "spec.kubernetes.bundle: field is not supported",
		},
		{
			name: "Kubernetes catalog",
			raw:  strings.Replace(validSourceConfig(), "    version: v1.36.1", "    version: v1.36.1\n    catalogRef: stable", 1),
			want: "spec.kubernetes.catalogRef: field is not supported",
		},
		{
			name: "node classes",
			raw:  strings.Replace(validSourceConfig(), "  defaults:\n", "  nodeClasses: {}\n  defaults:\n", 1),
			want: "spec.nodeClasses: field is not supported",
		},
		{
			name: "role defaults",
			raw:  strings.Replace(validSourceConfig(), "  nodes:\n", "  systemRoleDefaults: {}\n  nodes:\n", 1),
			want: "spec.systemRoleDefaults: field is not supported",
		},
		{
			name: "system role alias",
			raw:  strings.Replace(validSourceConfig(), "      controlPlane: true\n", "      systemRole: control-plane\n", 1),
			want: "spec.nodes[\"cp-1\"].systemRole: field is not supported",
		},
		{
			name: "platform endpoint",
			raw:  strings.Replace(validSourceConfig(), "  defaults:\n", "  platformAPIEndpoint: {}\n  defaults:\n", 1),
			want: "spec.platformAPIEndpoint: field is not supported",
		},
		{
			name: "node overrides wrapper",
			raw:  strings.Replace(validSourceConfig(), "      install:\n", "      overrides:\n        install:\n", 1),
			want: "spec.nodes[\"cp-1\"].overrides: field is not supported",
		},
		{
			name: "node labels alias",
			raw:  strings.Replace(validSourceConfig(), "        labels:\n", "        nodeLabels:\n", 1),
			want: "spec.nodes[\"cp-1\"].kubernetes.nodeLabels: field is not supported",
		},
		{
			name: "bootstrap credentials",
			raw:  strings.Replace(validSourceConfig(), "        address: 10.0.0.11", "        address: 10.0.0.11\n        access:\n          credentialRef: file:/tmp/token", 1),
			want: "spec.nodes[\"cp-1\"].management.access: field is not supported",
		},
		{
			name: "kubeadm profiles",
			raw:  strings.Replace(validSourceConfig(), "  nodes:\n", "  kubeadmConfigs: {}\n  nodes:\n", 1),
			want: "spec.kubeadmConfigs: field is not supported",
		},
		{
			name: "unsupported node range",
			raw: `apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: lab
spec:
  managementAuthentication: trusted-network
  nodeRange:
    prefix: worker
`,
			want: "spec.nodeRange: field is not supported",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, tt.raw)})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("BuildArchive() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestBuildArchiveRejectsUnknownTemplateFields(t *testing.T) {
	path := writeSource(t, `apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: lab
spec:
  managementAuthentication: trusted-network
  nodeTemplate:
    count: 3
`)
	_, _, err := BuildArchive(BuildRequest{SourcePath: path})
	if err == nil || !strings.Contains(err.Error(), "spec.nodeTemplate: field is not supported") {
		t.Fatalf("BuildArchive() error = %v, want unknown template field", err)
	}
}

func TestSourceSchemaExposesAuthoringContract(t *testing.T) {
	data, err := SourceSchema()
	if err != nil {
		t.Fatalf("SourceSchema() error = %v", err)
	}
	var document sourceSchema
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	if document.ID != SourceSchemaID {
		t.Fatalf("schema id = %q, want %q", document.ID, SourceSchemaID)
	}
	root := document.Defs["configbundle.SourceConfig"]
	for _, field := range []string{"apiVersion", "kind", "metadata", "spec"} {
		if _, ok := root.Properties[field]; !ok {
			t.Fatalf("root schema is missing %q", field)
		}
	}
	node := document.Defs["configbundle.SourceNode"]
	for _, field := range []string{"access", "controlPlane", "install", "kubernetes", "management", "storage"} {
		if _, ok := node.Properties[field]; !ok {
			t.Fatalf("source node schema is missing %q", field)
		}
	}
	for _, field := range []string{"bootstrap", "identity", "systemRole"} {
		if _, ok := node.Properties[field]; ok {
			t.Fatalf("source node schema exposes removed %q", field)
		}
	}
	assertSchemaFields(t, document.Defs, "configbundle.SourceInstallLayer", []string{"systemDisk"}, []string{"extraDisks", "targetDisk", "targetDiskDefaults", "volumes"})
	assertSchemaFields(t, document.Defs, "configbundle.SourceStorageLayer", []string{"volumes"}, []string{"disks"})
	assertSchemaFields(t, document.Defs, "configbundle.SourceHostConfiguration", []string{"fileSets", "sysfs"}, []string{"sets"})
	assertSchemaFields(t, document.Defs, "configbundle.SourceHostConfigurationSysfsSetting", []string{"path", "value"}, []string{"name"})
	assertSchemaFields(t, document.Defs, "configbundle.SourceHostConfigurationFileSet", []string{"directory", "destination", "files", "onChange", "state"}, []string{"notify"})
	assertSchemaFields(t, document.Defs, "configbundle.SourceSystemExtension",
		[]string{"bundle", "configuration", "release", "state", "units"},
		[]string{"name", "architecture", "artifactVersion", "bundleManifestDigest", "ociManifestDigest", "payloadVersion", "payloads", "supportedRuntimeInterfaces"})
	assertSchemaFields(t, document.Defs, "configbundle.SourceKubernetesLayer", []string{"address", "kubelet", "labels", "taints"}, nil)
	assertSchemaFields(t, document.Defs, "configbundle.SourceKubeletConfig", []string{"configFile"}, nil)
	assertSchemaRequired(t, document.Defs, "configbundle.SourceSpec", "nodes")
	assertSchemaRequired(t, document.Defs, "configbundle.SourceNode", "name")
	assertSchemaRequired(t, document.Defs, "configbundle.SourceHostConfigurationSysfsSetting", "path", "value")
	assertSchemaRequired(t, document.Defs, "configbundle.SourceKubeletConfig", "configFile")
	if selector := document.Defs["configbundle.SourceVolumeSelector"]; len(selector.OneOf) != 2 {
		t.Fatalf("volume selector oneOf branches = %d, want 2", len(selector.OneOf))
	}
	filesystem := document.Defs["configbundle.SourceStorageVolume"].Properties["filesystem"]
	if !slices.Equal(filesystem.Enum, []any{"xfs", "ext4", "btrfs"}) || filesystem.Description == "" {
		t.Fatalf("filesystem schema = %#v", filesystem)
	}
	port := document.Defs["controlplaneendpoint.Config"].Properties["port"]
	if port.Minimum == nil || *port.Minimum != 0 || port.Maximum == nil || *port.Maximum != 65535 || port.Default != float64(6443) {
		t.Fatalf("control-plane port schema = %#v", port)
	}
}

func assertSchemaFields(t *testing.T, definitions map[string]schemaObject, definition string, present, absent []string) {
	t.Helper()
	properties := definitions[definition].Properties
	for _, field := range present {
		if _, ok := properties[field]; !ok {
			t.Fatalf("%s schema is missing %q", definition, field)
		}
	}
	for _, field := range absent {
		if _, ok := properties[field]; ok {
			t.Fatalf("%s schema exposes removed %q", definition, field)
		}
	}
}

func assertSchemaRequired(t *testing.T, definitions map[string]schemaObject, definition string, required ...string) {
	t.Helper()
	for _, field := range required {
		if !slices.Contains(definitions[definition].Required, field) {
			t.Fatalf("%s schema does not require %q: %v", definition, field, definitions[definition].Required)
		}
	}
}

func TestReadSelectedNodeVerifiesBundleAndSelectsNodeMaterial(t *testing.T) {
	archive, result, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, validSourceConfig())})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}

	selected, err := ReadSelectedNode(bytes.NewReader(archive), ReadOptions{
		ExpectedDigest:     result.Digest,
		NodeName:           "cp-1",
		DefaultKatlosImage: testKatlosImage(),
	})
	if err != nil {
		t.Fatalf("ReadSelectedNode() error = %v", err)
	}
	if selected.BundleDigest != result.Digest || selected.SourceDigest == "" || selected.NodeMaterialDigest == "" || selected.InstallMaterialDigest == "" {
		t.Fatalf("selected digests = %#v", selected)
	}
	if selected.Node.Name != "cp-1" || selected.InstallManifest.Node.Identity.Hostname != "cp-1" {
		t.Fatalf("selected node/install material = %#v / %#v", selected.Node, selected.InstallManifest.Node.Identity)
	}
	if selected.Source.Kind != Kind || selected.Source.Metadata.Name != "lab" || len(selected.Source.Spec.Nodes) != 2 {
		t.Fatalf("selected normalized source = %#v", selected.Source)
	}
	if _, ok := selected.KubeadmConfigs["control-plane"]; !ok {
		t.Fatalf("KubeadmConfigs = %#v, want control-plane", selected.KubeadmConfigs)
	}
}

func TestReadBundleReturnsVerifiedBootstrapInventory(t *testing.T) {
	archive, result, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, validSourceConfig())})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	bundle, err := ReadBundle(bytes.NewReader(archive), result.Digest)
	if err != nil {
		t.Fatalf("ReadBundle() error = %v", err)
	}
	inv := bundle.Manifest.Cluster.BootstrapInventory
	if bundle.Digest != result.Digest || inv.ControlPlaneEndpoint.String() != "api.katl.test:6443" || len(inv.Nodes) != 2 {
		t.Fatalf("verified bundle = %#v inventory = %#v", bundle, inv)
	}
	if _, err := ReadBundle(bytes.NewReader(archive), "sha256:"+strings.Repeat("f", 64)); err == nil || !strings.Contains(err.Error(), "config bundle digest mismatch") {
		t.Fatalf("ReadBundle() mismatch error = %v", err)
	}
}

func TestReadSelectedNodeRejectsMissingNodeSelection(t *testing.T) {
	archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, validSourceConfig())})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}

	_, err = ReadSelectedNode(bytes.NewReader(archive), ReadOptions{})
	if err == nil || !strings.Contains(err.Error(), "selected node is required") {
		t.Fatalf("ReadSelectedNode() error = %v, want selected node rejection", err)
	}
}

func TestReadSelectedNodeRejectsBundleDigestMismatch(t *testing.T) {
	archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, validSourceConfig())})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}

	_, err = ReadSelectedNode(bytes.NewReader(archive), ReadOptions{
		ExpectedDigest: "sha256:" + strings.Repeat("0", 64),
		NodeName:       "cp-1",
	})
	if err == nil || !strings.Contains(err.Error(), "config bundle digest mismatch") {
		t.Fatalf("ReadSelectedNode() error = %v, want digest mismatch", err)
	}
}

func TestReadSelectedNodeRejectsAmbiguousSelection(t *testing.T) {
	archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, validSourceConfig())})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	mutated := mutateBundleManifest(t, archive, func(bundle *BundleManifest) {
		bundle.Nodes = append(bundle.Nodes, bundle.Nodes[0])
	})

	_, err = ReadSelectedNode(bytes.NewReader(mutated), ReadOptions{NodeName: "cp-1"})
	if err == nil || !strings.Contains(err.Error(), "duplicate selected node") {
		t.Fatalf("ReadSelectedNode() error = %v, want duplicate selected node", err)
	}
}

func TestReadSelectedNodeRejectsIncompatibleBundleMetadata(t *testing.T) {
	archive, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, validSourceConfig())})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*BundleManifest)
		want   string
	}{
		{
			name: "schema",
			mutate: func(bundle *BundleManifest) {
				bundle.BundleSchemaVersion = 2
			},
			want: "unsupported config bundle schema version",
		},
		{
			name: "installer feature",
			mutate: func(bundle *BundleManifest) {
				bundle.Compatibility.RequiredInstallerFeatures = []string{"unknown-feature-v1"}
			},
			want: "unsupported installer feature",
		},
		{
			name: "runtime interface",
			mutate: func(bundle *BundleManifest) {
				bundle.Compatibility.SupportedKatlOSRuntimeInterfaces = []string{"katl-runtime-2"}
			},
			want: "runtime interface",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mutated := mutateBundleManifest(t, archive, tt.mutate)
			_, err = ReadSelectedNode(bytes.NewReader(mutated), ReadOptions{NodeName: "cp-1", DefaultKatlosImage: testKatlosImage()})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ReadSelectedNode() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func readTarFiles(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := tr.Next()
		if err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("read tar: %v", err)
		}
		buf := new(bytes.Buffer)
		if _, err := buf.ReadFrom(tr); err != nil {
			t.Fatalf("read %s: %v", header.Name, err)
		}
		files[header.Name] = buf.Bytes()
	}
	return files
}

func mutateBundleManifest(t *testing.T, archive []byte, mutate func(*BundleManifest)) []byte {
	t.Helper()
	files := readTarFiles(t, archive)
	var index struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(files["index.json"], &index); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	if len(index.Manifests) != 1 {
		t.Fatalf("index manifests = %#v", index.Manifests)
	}
	oldDigest := index.Manifests[0].Digest
	oldPath := "blobs/sha256/" + strings.TrimPrefix(oldDigest, "sha256:")
	var bundle BundleManifest
	if err := json.Unmarshal(files[oldPath], &bundle); err != nil {
		t.Fatalf("decode bundle manifest: %v", err)
	}
	mutate(&bundle)
	data, err := marshalCanonical(bundle)
	if err != nil {
		t.Fatalf("marshal mutated bundle manifest: %v", err)
	}
	newDigest := digestBytes(data)
	members := []member{{
		descriptor: Descriptor{Digest: newDigest},
		data:       data,
	}}
	for name, data := range files {
		if !strings.HasPrefix(name, "blobs/sha256/") || name == oldPath {
			continue
		}
		digest := "sha256:" + strings.TrimPrefix(name, "blobs/sha256/")
		members = append(members, member{
			descriptor: Descriptor{Digest: digest},
			data:       data,
		})
	}
	out, err := writeOCIArchive(newDigest, members)
	if err != nil {
		t.Fatalf("write mutated archive: %v", err)
	}
	return out
}

func hasDescriptor(descriptors []Descriptor, role, fileName string) bool {
	for _, desc := range descriptors {
		if desc.Role == role && desc.FileName == fileName {
			return true
		}
	}
	return false
}

func writeSource(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	writeFile(t, path, content)
	return path
}

func validSourceConfig() string {
	return `apiVersion: config.katl.dev/v1alpha1
kind: ClusterConfig
metadata:
  name: lab
spec:
  managementAuthentication: trusted-network
  controlPlaneEndpoint:
    host: api.katl.test
    port: 6443
  kubernetes:
    version: v1.36.1
  defaults:
    install:
      systemDisk:
        minSizeMiB: 65536
    storage:
      volumes:
        - name: data
          selector:
            disk:
              minSizeMiB: 1024
          filesystem: xfs
    access:
      ssh:
        authorizedKeys:
          - ` + testSSHKey + `
    hostConfiguration:
      fileSets:
        common-network:
          files:
            - path: /etc/systemd/network/10-common.network
              content: |
                [Match]
                Name=enp1s0

                [Network]
                DHCP=yes
  nodes:
    - name: cp-1
      controlPlane: true
      management:
        address: 10.0.0.11
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-cp-root
      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/ata-cp-data
      kubernetes:
        labels:
          katl.dev/zone: rack-a
        taints:
          - key: node-role.kubernetes.io/control-plane
            effect: NoSchedule
    - name: worker-1
      management:
        address: 10.0.0.21
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-worker-root
      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/ata-worker-data
      kubernetes:
        labels:
          katl.dev/pool: workers
`
}

func nativeFile(files []confext.NativeEtcFile, path string) *confext.NativeEtcFile {
	for i := range files {
		if files[i].Path == path {
			return &files[i]
		}
	}
	return nil
}

func kubeadmDocument(documents []map[string]any, kind string) map[string]any {
	for _, document := range documents {
		if document["kind"] == kind {
			return document
		}
	}
	return nil
}

func nestedString(document map[string]any, path ...string) string {
	var value any = document
	for _, segment := range path {
		mapping, _ := value.(map[string]any)
		value = mapping[segment]
	}
	text, _ := value.(string)
	return text
}

func kubeletNodeIP(document map[string]any) string {
	registration, _ := document["nodeRegistration"].(map[string]any)
	arguments, _ := registration["kubeletExtraArgs"].([]any)
	for _, raw := range arguments {
		argument, _ := raw.(map[string]any)
		if argument["name"] == "node-ip" {
			value, _ := argument["value"].(string)
			return value
		}
	}
	return ""
}

const testSSHKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example"

func testKatlosImage() manifest.KatlosImage {
	return manifest.KatlosImage{
		LocalRef:         "images/katlos-install-test-x86_64.squashfs",
		SHA256:           strings.Repeat("a", 64),
		SizeBytes:        1073741824,
		Version:          "2026.7.0-test",
		Architecture:     "x86_64",
		RuntimeInterface: "katl-runtime-1",
		Role:             "install",
	}
}

func writeFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestBundleExcludesWorkstationSecretsPath(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "spec:\n", "spec:\n  managementIdentity: private/project-secrets.yaml\n", 1)
	archive, result, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})
	if err != nil {
		t.Fatal(err)
	}
	files := readTarFiles(t, archive)
	normalized := files["blobs/sha256/"+strings.TrimPrefix(result.Manifest.Source.NormalizedConfig.Digest, "sha256:")]
	if bytes.Contains(normalized, []byte("managementIdentity")) || bytes.Contains(normalized, []byte("project-secrets")) {
		t.Fatal("bundle carried workstation credential configuration to the node")
	}
}

func TestLowerSourceLayersSystemDiskCriteria(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "        minSizeMiB: 65536\n", "        minSizeMiB: 65536\n        type: nvme\n        size: \">= 500GB\"\n", 1)
	source = strings.Replace(source, "          byID: /dev/disk/by-id/ata-cp-root\n", "          name: /dev/nvme0n1\n          size: \"\"\n", 1)
	config, err := DecodeSource(strings.NewReader(source))
	if err != nil {
		t.Fatalf("DecodeSource() error = %v", err)
	}

	plan, err := LowerSource(config, PlanningInputs{})
	if err != nil {
		t.Fatalf("LowerSource() error = %v", err)
	}

	want := manifest.DiskSelector{Name: "/dev/nvme0n1", Type: "nvme", MinSizeMiB: 65536}
	if got := plan.Spec.Nodes[0].Overrides.Install.TargetDisk; got == nil || *got != want {
		t.Fatalf("target disk = %#v, want defaults layered field by field with size cleared: %#v", got, want)
	}
}

func TestBuildArchiveRejectsVolumeDiskSystemCriteria(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "                byID: /dev/disk/by-id/ata-cp-data\n", "                byID: /dev/disk/by-id/ata-cp-data\n                size: \">= 1TB\"\n", 1)
	if source == validSourceConfig() {
		t.Fatal("fixture has no volume disk selector to extend")
	}
	if _, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)}); err == nil || !strings.Contains(err.Error(), "size") {
		t.Fatalf("BuildArchive() error = %v, want volume disk size criterion rejected", err)
	}
}

func TestBuildArchiveRejectsSystemDiskChosenByDefaults(t *testing.T) {
	source := strings.Replace(validSourceConfig(), "        minSizeMiB: 65536\n", "        minSizeMiB: 65536\n        type: nvme\n", 1)
	source = strings.Replace(source, "      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-cp-root\n", "", 1)
	if !strings.Contains(source, "type: nvme") || strings.Contains(source, "ata-cp-root") {
		t.Fatal("fixture did not move the node's system disk choice into defaults")
	}

	_, _, err := BuildArchive(BuildRequest{SourcePath: writeSource(t, source)})

	if err == nil || !strings.Contains(err.Error(), "install.systemDisk must set at least one criterion of its own") {
		t.Fatalf("BuildArchive() error = %v, want refusal of a defaults-only system disk", err)
	}
}

// Bundle descriptors carry no file mode, so every rendered and persisted copy
// of kubeadm input takes the root-only mode. An implementation that keeps a
// 0644 literal on the consume path fails this.
func TestSelectedKubeadmConfigsAreRootOnly(t *testing.T) {
	data := []byte(defaultKubeadmJoinConfig())
	digest := digestBytes(data)
	node := NodeRecord{
		Name: "worker-1",
		KubeadmInputs: []Descriptor{{
			Role: "kubeadm-input", Node: "worker-1", Digest: digest, SizeBytes: len(data),
			FileName:    "nodes/worker-1/kubernetes/kubeadm/config.yaml",
			Annotations: map[string]string{"dev.katl.kubeadm.resolved-id": "worker"},
		}},
	}
	configs, err := selectedKubeadmConfigs(ociArchive{blobs: map[string][]byte{digest: data}}, node)
	if err != nil {
		t.Fatal(err)
	}
	plan := configs["worker"]
	for _, file := range plan.NativeEtcFiles() {
		if file.Mode != 0o600 {
			t.Errorf("rendered file %s mode = %04o, want 0600", file.Path, file.Mode)
		}
	}
}
