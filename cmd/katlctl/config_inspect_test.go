package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/configbundle"
)

func TestConfigResolveShowsPublicEffectiveNode(t *testing.T) {
	source := configInspectionSource()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"config", "resolve", path, "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	var report struct {
		Kind    string `json:"kind"`
		Node    string `json:"node"`
		Derived struct {
			StorageVolumes []configbundle.DerivedVolume `json:"storageVolumes"`
		} `json:"derived"`
		Provenance []configbundle.FieldProvenance   `json:"provenance"`
		OwnedFiles []configbundle.OwnedFile         `json:"ownedFiles"`
		Warnings   []configbundle.ResolutionWarning `json:"warnings"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode output: %v\n%s", err, stdout.String())
	}
	if report.Kind != configbundle.NodeResolutionKind || report.Node != "cp-1" {
		t.Fatalf("report identity = %#v", report)
	}
	if len(report.Derived.StorageVolumes) != 1 || report.Derived.StorageVolumes[0].MountPath != "/var/mnt/data" || report.Derived.StorageVolumes[0].PartitionLabel != "u-data" {
		t.Fatalf("derived volumes = %#v", report.Derived.StorageVolumes)
	}
	if len(report.Provenance) == 0 || len(report.OwnedFiles) == 0 || len(report.Warnings) == 0 {
		t.Fatalf("inspection detail missing: provenance=%d files=%d warnings=%d", len(report.Provenance), len(report.OwnedFiles), len(report.Warnings))
	}
	for _, internal := range []string{`"targetDisk"`, `"sets"`, `"notify"`, `"name":"kernel.`} {
		if strings.Contains(stdout.String(), internal) {
			t.Fatalf("resolve output exposes internal field %q:\n%s", internal, stdout.String())
		}
	}
	for _, public := range []string{`"systemDisk"`, `"storage"`, `"volumes"`, `"classification"`} {
		if !strings.Contains(stdout.String(), public) {
			t.Fatalf("resolve output missing %q:\n%s", public, stdout.String())
		}
	}
	foundDefaultFilesystem := false
	foundDefaultSize := false
	foundNodeIdentity := false
	for _, entry := range report.Provenance {
		if entry.Source == `spec.defaults.storage.volumes[name="data"].filesystem` {
			foundDefaultFilesystem = true
		}
		if entry.Source == `spec.defaults.storage.volumes[name="data"].selector.disk.minSizeMiB` {
			foundDefaultSize = true
		}
		if entry.Source == `spec.nodes["cp-1"].storage.volumes[name="data"].selector.disk.byID` {
			foundNodeIdentity = true
		}
	}
	if !foundDefaultFilesystem || !foundDefaultSize || !foundNodeIdentity {
		t.Fatalf("provenance does not attribute layered storage fields: %#v", report.Provenance)
	}
}

func TestConfigDiffClassifiesLifecycleAndTargetChanges(t *testing.T) {
	dir := t.TempDir()
	beforePath := filepath.Join(dir, "before.yaml")
	afterPath := filepath.Join(dir, "after.yaml")
	before := configInspectionSource()
	after := strings.Replace(before, "/dev/disk/by-id/ata-cp-root", "/dev/disk/by-id/ata-new-root", 1)
	after = strings.Replace(after, "address: 10.0.0.11", "address: 10.0.0.12", 1)
	if err := os.WriteFile(beforePath, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(afterPath, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"config", "diff", beforePath, afterPath, "--node", "cp-1", "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	var report configbundle.ConfigDiff
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode output: %v\n%s", err, stdout.String())
	}
	if report.Classification.Overall != "operation-only" || len(report.Changes) != 2 {
		t.Fatalf("diff = %#v", report)
	}
	if report.Changes[0].RequiredOperation != "wipe-reinstall" || report.Changes[1].Classification != "online-applicable" {
		t.Fatalf("changes = %#v", report.Changes)
	}
}

func TestConfigDiffClassifiesManagementAddress(t *testing.T) {
	worker := `    - name: worker-1
      management:
        address: 10.0.0.21
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-worker-root
`
	for _, tc := range []struct {
		name, node, before, after string
		classification, message   string
	}{
		{
			// Nothing on a worker listens at its management address.
			name: "worker", node: "worker-1",
			before: "address: 10.0.0.21", after: "address: 10.0.0.22",
			classification: "target-only", message: "no node generation or mutation",
		},
		{
			// The proxy keeps serving kubernetes.address and moves its second
			// workstation listener with the management address.
			name: "multihomed control plane", node: "cp-1",
			before: "address: 10.0.0.11\n", after: "address: 192.168.1.12\n",
			classification: "online-applicable", message: "restarts the API proxy",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			beforePath := filepath.Join(dir, "before.yaml")
			afterPath := filepath.Join(dir, "after.yaml")
			before := configBundleSource() + worker
			before = strings.Replace(before, "      install:\n", "      kubernetes:\n        address: 10.0.0.11\n      install:\n", 1)
			after := strings.Replace(before, tc.before, tc.after, 1)
			if after == before {
				t.Fatal("fixture has no address to change")
			}
			if err := os.WriteFile(beforePath, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(afterPath, []byte(after), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if err := run(context.Background(), []string{"config", "diff", beforePath, afterPath, "--node", tc.node, "--output", "json"}, &stdout, &stderr); err != nil {
				t.Fatalf("run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			var report configbundle.ConfigDiff
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("decode output: %v\n%s", err, stdout.String())
			}
			if report.Classification.Overall != tc.classification || len(report.Changes) != 1 {
				t.Fatalf("diff = %#v", report)
			}
			change := report.Changes[0]
			if change.Path != `spec.nodes["`+tc.node+`"].management.address` || change.Classification != tc.classification || change.RequiredOperation != "" || !strings.Contains(change.Message, tc.message) {
				t.Fatalf("management address change = %#v", change)
			}
		})
	}
}

func TestConfigDiffNamesKubernetesAddressWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name, address string
		wantChange    bool
	}{
		{name: "same as management", address: "10.0.0.11"},
		{name: "different from management", address: "192.0.2.12", wantChange: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			beforePath := filepath.Join(dir, "before.yaml")
			afterPath := filepath.Join(dir, "after.yaml")
			before := configInspectionSource()
			after := strings.Replace(before, "      management:\n", "      kubernetes:\n        address: "+tc.address+"\n      management:\n", 1)
			if err := os.WriteFile(beforePath, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(afterPath, []byte(after), 0o600); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			if err := run(context.Background(), []string{"config", "diff", beforePath, afterPath, "--node", "cp-1", "--output", "json"}, &stdout, &stderr); err != nil {
				t.Fatalf("run() error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			var report configbundle.ConfigDiff
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("decode output: %v\n%s", err, stdout.String())
			}
			if !tc.wantChange {
				if len(report.Changes) != 0 || report.Classification.Overall != "no-change" {
					t.Fatalf("diff = %#v, want no change", report)
				}
				return
			}
			if len(report.Changes) != 1 {
				t.Fatalf("diff = %#v, want one change", report)
			}
			change := report.Changes[0]
			if change.Path != `spec.nodes["cp-1"].kubernetes.address` || change.Classification != "operation-only" {
				t.Fatalf("kubernetes address change = %#v", change)
			}
			for _, step := range []string{"katlctl node wipe", "reinstall", "katlctl node join"} {
				if !strings.Contains(change.Message, step) {
					t.Fatalf("message %q does not name %q", change.Message, step)
				}
			}
		})
	}
}

func TestConfigResolveRequiresSelectionForMultipleNodes(t *testing.T) {
	path := writeMultiControlPlaneClusterConfig(t)
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"config", "resolve", path}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "selected node is required") {
		t.Fatalf("run() error = %v, want explicit multi-node selection", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("stdout=%q stderr=%q, want empty", stdout.String(), stderr.String())
	}
}

func TestConfigDiffRefusesDifferentInferredNodes(t *testing.T) {
	dir := t.TempDir()
	beforePath := filepath.Join(dir, "before.yaml")
	afterPath := filepath.Join(dir, "after.yaml")
	before := configInspectionSource()
	after := strings.Replace(before, "name: cp-1", "name: cp-2", 1)
	if err := os.WriteFile(beforePath, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(afterPath, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"config", "diff", beforePath, afterPath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), `config diff resolved different nodes "cp-1" and "cp-2"`) || !strings.Contains(err.Error(), "node renames require an explicit lifecycle operation") {
		t.Fatalf("run() error = %v, want cross-node lifecycle refusal", err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("stdout=%q stderr=%q, want empty", stdout.String(), stderr.String())
	}
}

func TestConfigInspectionReportsPerNodeKubeletConfiguration(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"kubelet-a.yaml", "kubelet-b.yaml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nsystemReserved:\n  cpu: 500m\ntopologyManagerPolicy: restricted\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := strings.Replace(configInspectionSource(), "      management:\n", "      kubernetes:\n        kubelet:\n          configFile: ./kubelet-a.yaml\n      management:\n", 1)
	after := strings.Replace(before, "./kubelet-a.yaml", "./kubelet-b.yaml", 1)
	beforePath := filepath.Join(dir, "before.yaml")
	afterPath := filepath.Join(dir, "after.yaml")
	if err := os.WriteFile(beforePath, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(afterPath, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"config", "resolve", beforePath, "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("resolve error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	for _, want := range []string{`"kubelet"`, `"configFile": "./kubelet-a.yaml"`, `/etc/katl/kubeadm/node-cp-1/patches/10-node/kubeletconfiguration+merge.yaml`} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("resolve output missing %q:\n%s", want, stdout.String())
		}
	}
	stdout.Reset()
	if err := run(context.Background(), []string{"config", "diff", beforePath, afterPath, "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("diff error = %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `.kubernetes.kubelet`) || !strings.Contains(stdout.String(), `"requiredOperation": "kubeadm-aware operation"`) {
		t.Fatalf("diff output does not classify kubelet change:\n%s", stdout.String())
	}
}

// A v3 extension is admitted only against a known target KatlOS version, which
// diff does not have. It compares selections, so the registry is never read.
func TestConfigDiffComparesExtensionSelectionsWithoutFetchingThem(t *testing.T) {
	dir := t.TempDir()
	write := func(name, tag string) string {
		source := strings.Replace(configBundleSource(), "  defaults:\n", "  defaults:\n    systemExtensions:\n      - bundle: registry.invalid/chrony:"+tag+"\n", 1)
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	before := write("before.yaml", "4.6")
	after := write("after.yaml", "4.7")

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"config", "diff", before, after, "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("diff error = %v\nstderr=%s", err, stderr.String())
	}
	var diff struct {
		Changes []struct {
			Path   string                             `json:"path"`
			Before configbundle.SourceSystemExtension `json:"before"`
			After  configbundle.SourceSystemExtension `json:"after"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &diff); err != nil {
		t.Fatalf("decode output: %v\n%s", err, stdout.String())
	}
	if len(diff.Changes) != 1 || diff.Changes[0].Path != `spec.nodes["cp-1"].systemExtensions["registry.invalid/chrony"]` ||
		diff.Changes[0].Before.Bundle != "registry.invalid/chrony:4.6" || diff.Changes[0].After.Bundle != "registry.invalid/chrony:4.7" {
		t.Fatalf("changes = %+v, want the extension reference change", diff.Changes)
	}
}

// A v3 extension is admitted only against a known target KatlOS version, which
// resolve does not have. It shows the selection as written and reads the
// registry only for what a mutable tag names now.
func TestConfigResolveShowsExtensionSelectionsWithoutATarget(t *testing.T) {
	manifestDigest, registry := abiExtensionRegistry(t)
	var requests []string
	serveRegistry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		registry.ServeHTTP(w, r)
	}))

	tests := []struct {
		name         string
		reference    string
		wantPinned   string
		wantRequests []string
		wantError    string
	}{
		{
			name:         "tag",
			reference:    "registry.example/chrony:stable",
			wantPinned:   "registry.example/chrony:stable@" + manifestDigest,
			wantRequests: []string{"/v2/chrony/manifests/stable"},
		},
		{name: "digest", reference: "registry.example/chrony@" + manifestDigest},
		{
			name:         "missing tag",
			reference:    "registry.example/chrony:gone",
			wantRequests: []string{"/v2/chrony/manifests/gone"},
			wantError:    "registry.example/chrony",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests = nil
			source := strings.Replace(configBundleSource(), "  defaults:\n", "  defaults:\n    systemExtensions:\n      - bundle: "+test.reference+"\n", 1)
			path := filepath.Join(t.TempDir(), "cluster.yaml")
			if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			err := run(context.Background(), []string{"config", "resolve", path, "--output", "json"}, &stdout, &stderr)
			if !slices.Equal(requests, test.wantRequests) {
				t.Errorf("registry requests = %v, want %v", requests, test.wantRequests)
			}
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("resolve error = %v, want it to name %s", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve error = %v\nstderr=%s", err, stderr.String())
			}
			var report struct {
				Effective struct {
					SystemExtensions []configbundle.SourceSystemExtension `json:"systemExtensions"`
				} `json:"effective"`
				Warnings []configbundle.ResolutionWarning `json:"warnings"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("decode output: %v\n%s", err, stdout.String())
			}
			if len(report.Effective.SystemExtensions) != 1 || report.Effective.SystemExtensions[0].Bundle != test.reference {
				t.Fatalf("extensions = %+v, want %s as written", report.Effective.SystemExtensions, test.reference)
			}
			pinWarned := slices.ContainsFunc(report.Warnings, func(warning configbundle.ResolutionWarning) bool {
				return test.wantPinned != "" && strings.Contains(warning.Message, test.wantPinned)
			})
			if pinWarned != (test.wantPinned != "") || strings.Contains(stderr.String(), "mutable system-extension reference") != (test.wantPinned != "") {
				t.Fatalf("warnings = %+v\nstderr=%s, want pin %q", report.Warnings, stderr.String(), test.wantPinned)
			}
		})
	}
}

func configInspectionSource() string {
	source := strings.Replace(configBundleSource(), "  nodes:\n", `    storage:
      volumes:
        - name: data
          selector:
            disk:
              minSizeMiB: 1024
          filesystem: xfs
  nodes:
`, 1)
	return strings.Replace(source, "      install:\n", `      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/ata-cp-data
      install:
`, 1)
}
