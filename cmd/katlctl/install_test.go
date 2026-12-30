package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/handoff"
	"github.com/katl-dev/katl/internal/installer/manifest"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/kernelmodule"
)

func TestConfigInitFromInstallerAddress(t *testing.T) {
	status := installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, "")
	status.Disks = []handoff.HandoffDisk{{
		Path: "/dev/vda", ByID: []string{"/dev/disk/by-id/virtio-root"}, Selectable: true,
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(status)
	}))
	defer server.Close()

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("KATLCTL_CONFIG", filepath.Join(dir, "katlctl.yaml"))
	oldAgent := sshAgentPublicKeys
	sshAgentPublicKeys = func() ([]byte, error) { return []byte(uxTestSSHKey + "\n"), nil }
	t.Cleanup(func() { sshAgentPublicKeys = oldAgent })

	address := strings.TrimPrefix(server.URL, "http://")
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"config", "init",
		"--management-authentication", "trusted-network",
		"--name", "direct-lab",
		"--installer", address,
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v\nstderr=%s", err, stderr.String())
	}
	source, err := configbundle.DecodeSource(bytes.NewReader(stdout.Bytes()))
	if err != nil {
		t.Fatalf("DecodeSource() error = %v\n%s", err, stdout.String())
	}
	if len(source.Spec.Nodes) != 1 || source.Spec.Nodes[0].Name != "cp-1" || source.Spec.Nodes[0].Install.SystemDisk == nil || source.Spec.Nodes[0].Install.SystemDisk.ByID.Value() != "/dev/disk/by-id/virtio-root" {
		t.Fatalf("generated source = %#v", source)
	}
	if got := source.Spec.Nodes[0].Management.Address; got != "127.0.0.1" {
		t.Fatalf("management address = %q", got)
	}
}

func TestConfigInitInstallerInputValidation(t *testing.T) {
	endpoint, err := normalizeInstallerAddress("192.0.2.11")
	if err != nil || endpoint != "http://192.0.2.11:8080" {
		t.Fatalf("normalizeInstallerAddress() = %q, %v", endpoint, err)
	}

	var stdout, stderr bytes.Buffer
	err = run(context.Background(), []string{
		"config", "init",
		"--node", "cp-1=control-plane,192.0.2.11,/dev/disk/by-id/ata-root",
		"--installer", "192.0.2.11",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "--node and --installer cannot be used together") {
		t.Fatalf("run() error = %v", err)
	}
}

func TestConfigInitRequiresOneSelectableInstallerDisk(t *testing.T) {
	for _, tt := range []struct {
		name  string
		disks []handoff.HandoffDisk
		want  string
	}{
		{
			name:  "none",
			disks: []handoff.HandoffDisk{{Path: "/dev/vda"}},
			want:  "0 selectable disks",
		},
		{
			name: "multiple",
			disks: []handoff.HandoffDisk{
				{Path: "/dev/vda", ByID: []string{"/dev/disk/by-id/root"}, Selectable: true},
				{Path: "/dev/vdb", ByID: []string{"/dev/disk/by-id/data"}, Selectable: true},
			},
			want: "2 selectable disks: /dev/vda (",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status := installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, "")
			status.Disks = tt.disks
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(status)
			}))
			defer server.Close()

			var out bytes.Buffer
			err := run(context.Background(), []string{"config", "init", "--installer", server.URL}, &out, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) || out.Len() != 0 {
				t.Fatalf("output = %q, error = %v, want %q and no config", &out, err, tt.want)
			}
		})
	}
}

func TestInstallRequiresAddress(t *testing.T) {
	path := writeClusterConfig(t)
	source := strings.Replace(configBundleSource(), "      management:\n        address: 10.0.0.11\n", "", 1)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name string
		args []string
	}{
		{"status without config", []string{"install", "status"}},
		{"status with config", []string{"install", "status", "--config", path}},
		{"ssh", []string{"install", "ssh", "--config", path}},
		{"apply", []string{"install", "apply", "--config", path}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := run(context.Background(), tt.args, &out, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "Pass --endpoint ADDRESS or set management.address") || out.Len() != 0 {
				t.Fatalf("output = %q, error = %v, want guidance for a missing installer address", &out, err)
			}
		})
	}
}

func TestInstallStatusReportsWaitingInstaller(t *testing.T) {
	server := handoff.NewHandoffServerWithDefaultImage(nil, manifest.KatlosImage{
		LocalRef:         "images/katlos-install-test-x86_64.squashfs",
		SHA256:           strings.Repeat("a", 64),
		SizeBytes:        1,
		Version:          "test",
		Architecture:     "x86_64",
		RuntimeInterface: "katl-runtime-1",
		Role:             "install",
	})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"install", "status", "--endpoint", strings.TrimPrefix(ts.URL, "http://"), "--output", "json"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr=%s", err, stderr.String())
	}
	var report installHandoffReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.Kind != "InstallHandoffReport" || report.Endpoint != ts.URL || report.Handoff.State != handoff.HandoffWaiting || report.Handoff.InstallStatus.State != installstatus.StateWaitingForConfig {
		t.Fatalf("report = %#v", report)
	}
}

func TestInstallStatusReportsDiskDiscoveryFailure(t *testing.T) {
	server := handoff.NewHandoffServer(nil)
	server.SetDiscovery(discovery.StaticDiscoverySource{Err: fmt.Errorf("lsblk discovery: exit status 1")})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	var stdout bytes.Buffer
	if err := run(context.Background(), []string{"install", "status", "--endpoint", strings.TrimPrefix(ts.URL, "http://")}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(stdout.String(), "lsblk discovery: exit status 1") || !strings.Contains(stdout.String(), "katlctl install status") {
		t.Fatalf("status output does not explain the discovery failure:\n%s", stdout.String())
	}
}

func TestInstallStatusListsWaitingInstallerDisks(t *testing.T) {
	server := handoff.NewHandoffServer(nil)
	server.SetDiscovery(discovery.StaticDiscoverySource{Facts: discovery.HardwareFacts{BlockDevices: []discovery.BlockDevice{
		{Path: "/dev/vda", Type: discovery.DeviceDisk, SizeBytes: 64 << 30, Rotational: true, ByPath: []string{"/dev/disk/by-path/pci-0000:00:04.0"}},
		{Path: "/dev/sda", Type: discovery.DeviceDisk, SizeBytes: 16 << 30, Model: "USB", Mountpoints: []string{"/run/media"}, ByID: []string{"/dev/disk/by-id/usb-stick"}},
	}}})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	var stdout bytes.Buffer
	if err := run(context.Background(), []string{"install", "status", "--endpoint", strings.TrimPrefix(ts.URL, "http://")}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`/dev/vda\s+64.0GiB\s+hdd\s+-\s+yes\s+byPath="/dev/disk/by-path/pci-0000:00:04.0"`,
		`/dev/sda\s+16.0GiB\s+ssd\s+USB\s+no \(mounted\)`,
	} {
		if !regexp.MustCompile(want).MatchString(stdout.String()) {
			t.Errorf("status output missing %q:\n%s", want, stdout.String())
		}
	}
}

func TestInstallApplyCompilesAndSubmitsSource(t *testing.T) {
	server := handoff.NewHandoffServerWithDefaultImage(nil, manifest.KatlosImage{
		LocalRef:         "images/katlos-install-test-x86_64.squashfs",
		SHA256:           strings.Repeat("a", 64),
		SizeBytes:        1,
		Version:          "test",
		Architecture:     "x86_64",
		RuntimeInterface: "katl-runtime-1",
		Role:             "install",
	})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	sourcePath := writeClusterConfig(t)
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	routeInstallers(t, map[string]string{"10.99.0.11:8080": ts.Listener.Addr().String()})
	source = bytes.Replace(source, []byte("10.0.0.11"), []byte("10.99.0.11"), 1)
	source = bytes.Replace(source, []byte("      install:\n"), []byte("      kubernetes:\n        address: 192.0.2.11\n      install:\n"), 1)
	if err := os.WriteFile(sourcePath, source, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err = run(context.Background(), []string{
		"install", "apply", "--config", sourcePath,
		"--output", "json",
		"--no-wait",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr=%s", err, stderr.String())
	}
	var report installHandoffReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if report.SelectedNode != "cp-1" || report.Handoff.State != handoff.HandoffAccepted || !report.Handoff.BundleAccepted || strings.Contains(stdout.String(), "bundleDigest") {
		t.Fatalf("report = %#v", report)
	}
	payload := server.Bundle()
	if payload.NodeName != "cp-1" || len(payload.Data) == 0 {
		t.Fatalf("server bundle = node=%q bytes=%d", payload.NodeName, len(payload.Data))
	}
}

func TestInstallUsesMediaExtensionTarget(t *testing.T) {
	server := handoff.NewHandoffServerWithDefaultImage(nil, manifest.KatlosImage{
		LocalRef:         "images/katlos.squashfs",
		SHA256:           strings.Repeat("a", 64),
		SizeBytes:        1,
		Version:          "2026.9.2",
		Architecture:     "x86_64",
		RuntimeInterface: "katl-runtime-1",
		Role:             "install",
		ExtensionRelease: &extensionrelease.Manifest{
			Target: extensionrelease.Target{
				Version:          "2026.9.2",
				Architecture:     "x86_64",
				Flavour:          "standard",
				RuntimeInterface: "katl-runtime-1",
				Kernel: kernelmodule.Target{
					Release:       "6.12.0",
					RuntimeSHA256: strings.Repeat("b", 64),
				},
			},
			Extensions: map[string]string{},
		},
	})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	sourcePath := writeClusterConfig(t)
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	source = bytes.Replace(source, []byte("  defaults:\n"), []byte("  defaults:\n    systemExtensions:\n      - release: registry.example/unavailable\n"), 1)
	if err := os.WriteFile(sourcePath, source, 0o600); err != nil {
		t.Fatal(err)
	}

	err = run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", ts.URL, "--no-wait"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "unavailable for KatlOS 2026.9.2") {
		t.Fatalf("install did not use media's release mapping: %v", err)
	}
	if server.Status().State != handoff.HandoffWaiting {
		t.Fatal("submitted installation with an unavailable extension")
	}
}

func TestInstallSSHEnablesAccessWithoutStartingInstall(t *testing.T) {
	path := writeClusterConfig(t)
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source = bytes.Replace(source, []byte("  defaults:\n"), []byte("  defaults:\n    systemExtensions:\n      - release: registry.example/drbd9\n"), 1)
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatal(err)
	}
	server := handoff.NewHandoffServerWithDefaultImage(nil, manifest.KatlosImage{
		LocalRef:         "images/katlos-install-test-x86_64.squashfs",
		SHA256:           strings.Repeat("a", 64),
		SizeBytes:        1,
		Version:          "test",
		Architecture:     "x86_64",
		RuntimeInterface: "katl-runtime-1",
		Role:             "install",
	})
	var configured []string
	server.SetSSHConfigurer(func(_ context.Context, keys []string) error {
		configured = append([]string(nil), keys...)
		return nil
	})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	bundlePath, _ := writeConfigBundle(t)
	for _, configPath := range []string{path, bundlePath, path} {
		var stdout, stderr bytes.Buffer
		err = run(context.Background(), []string{
			"install", "ssh",
			"--config", configPath,
			"--endpoint", ts.URL,
			"--node", "cp-1",
		}, &stdout, &stderr)
		if err != nil {
			t.Fatalf("install ssh error = %v, stderr=%s", err, stderr.String())
		}
		if !strings.Contains(stdout.String(), "installer SSH enabled for cp-1 with 1 authorized key(s)") || !strings.Contains(stdout.String(), "Next: ssh root@127.0.0.1") {
			t.Fatalf("stdout = %q", stdout.String())
		}
	}
	if len(configured) != 1 || !strings.Contains(configured[0], "katl@example") {
		t.Fatalf("configured keys = %#v", configured)
	}
	if status := server.Status(); status.State != handoff.HandoffWaiting || !status.SSHAccess.Enabled || len(server.Bundle().Data) != 0 {
		t.Fatalf("server status = %#v, bundle bytes=%d", status, len(server.Bundle().Data))
	}
}

func TestInstallApplyAcceptsGeneratedConfigByAddress(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "cluster.yaml")
	keyPath := filepath.Join(dir, "id_ed25519.pub")
	if err := os.WriteFile(keyPath, []byte(uxTestSSHKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{
		"config", "init", outputPath,
		"--ssh-authorized-key", keyPath,
		"--node", "cp-1=control-plane,192.0.2.11,/dev/disk/by-id/ata-cp-root",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("config init error = %v, stderr=%s", err, stderr.String())
	}

	server := handoff.NewHandoffServerWithDefaultImage(nil, manifest.KatlosImage{
		LocalRef:         "katlos-install.raw",
		SHA256:           strings.Repeat("a", 64),
		SizeBytes:        1,
		Version:          "test",
		Architecture:     "x86_64",
		RuntimeInterface: "katl-runtime-1",
		Role:             "install",
	})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), []string{
		"install", "apply", "--config", outputPath,
		"--output", "json",
		"--endpoint", strings.TrimPrefix(ts.URL, "http://"),
		"--node", "192.0.2.11",
		"--no-wait",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("install apply error = %v, stderr=%s", err, stderr.String())
	}
	if payload := server.Bundle(); payload.NodeName != "cp-1" || len(payload.Data) == 0 {
		t.Fatalf("server bundle = node=%q bytes=%d", payload.NodeName, len(payload.Data))
	}
}

func TestSelectInstallNode(t *testing.T) {
	manifest := configbundle.BundleManifest{
		Nodes: []configbundle.NodeRecord{{Name: "cp-1"}, {Name: "worker-1"}},
		Cluster: configbundle.ClusterRecord{BootstrapInventory: inventory.Inventory{Nodes: []inventory.Node{
			{Name: "cp-1", Address: mustManagement(t, "192.0.2.11")},
			{Name: "worker-1", Address: mustManagement(t, "192.0.2.21")},
		}}},
	}
	for _, test := range []struct {
		name     string
		selector string
		want     string
		wantErr  string
	}{
		{name: "name", selector: "cp-1", want: "cp-1"},
		{name: "address", selector: "192.0.2.21", want: "worker-1"},
		{name: "address with agent port", selector: "192.0.2.21:19443", want: "worker-1"},
		{name: "required for multiple", wantErr: "contains 2 nodes"},
		{name: "unknown", selector: "192.0.2.99", wantErr: "cp-1 (192.0.2.11)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := selectInstallNode(manifest, test.selector)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("selectInstallNode() error = %v, want %q", err, test.wantErr)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("selectInstallNode() = %q, %v, want %q", got, err, test.want)
			}
		})
	}

	single := manifest
	single.Nodes = single.Nodes[:1]
	if got, err := selectInstallNode(single, ""); err != nil || got != "cp-1" {
		t.Fatalf("single-node selection = %q, %v", got, err)
	}
	manifest.Cluster.BootstrapInventory.Nodes[1].Address = mustManagement(t, "192.0.2.11")
	if _, err := selectInstallNode(manifest, "192.0.2.11"); err == nil || !strings.Contains(err.Error(), "matches multiple nodes") {
		t.Fatalf("ambiguous address error = %v", err)
	}
}

func TestInstallApplySharedManagementHost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	source := strings.Replace(configBundleSource(), "managementAuthentication: mtls", "managementAuthentication: trusted-network", 1)
	image := manifest.KatlosImage{
		LocalRef: "images/katlos-test-x86_64.squashfs", SHA256: strings.Repeat("a", 64), SizeBytes: 1,
		Version: "test", Architecture: "x86_64", RuntimeInterface: "katl-runtime-1", Role: "install",
	}
	workers := []*handoff.HandoffServer{
		handoff.NewHandoffServerWithDefaultImage(nil, image),
		handoff.NewHandoffServerWithDefaultImage(nil, image),
	}
	routes := map[string]string{}
	for i, worker := range workers {
		server := httptest.NewServer(worker.Handler())
		t.Cleanup(server.Close)
		if i == 0 {
			routes["198.18.0.10:8080"] = server.Listener.Addr().String()
		}
		routes[fmt.Sprintf("198.18.0.10:%d", 9080+i)] = server.Listener.Addr().String()
		source += fmt.Sprintf("    - name: worker-%d\n      management:\n        address: 198.18.0.10:%d\n      kubernetes:\n        address: 192.0.2.%d\n      install:\n        systemDisk:\n          byID: /dev/disk/by-id/worker-%d\n", i+1, 19443+i, 21+i, i+1)
	}
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	routeInstallers(t, routes)

	apply := func(node string, extra ...string) error {
		args := []string{"install", "apply", "--config", path, "--node", node, "--no-wait"}
		return run(context.Background(), append(args, extra...), io.Discard, io.Discard)
	}
	for _, endpoint := range [][]string{nil, {"--endpoint", "198.18.0.10:8080"}} {
		err := apply("198.18.0.10:19444", endpoint...)
		for i, worker := range workers {
			if payload := worker.Bundle(); len(payload.Data) != 0 {
				t.Fatalf("installer %d received config for %q without a distinct endpoint", i+1, payload.NodeName)
			}
		}
		if err == nil || !strings.Contains(err.Error(), "is shared") || !strings.Contains(err.Error(), "--endpoint") {
			t.Fatalf("ambiguous apply error = %v", err)
		}
	}

	for i, worker := range workers {
		name := fmt.Sprintf("worker-%d", i+1)
		endpoint := fmt.Sprintf("198.18.0.10:%d", 9080+i)
		if err := apply(fmt.Sprintf("198.18.0.10:%d", 19443+i), "--endpoint", endpoint); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
		if payload := worker.Bundle(); payload.NodeName != name || len(payload.Data) == 0 {
			t.Fatalf("installer for %s received payload for %q (%d bytes)", name, payload.NodeName, len(payload.Data))
		}
	}
}

func TestInstallEndpoint(t *testing.T) {
	for _, test := range []struct {
		name       string
		endpoint   string
		configured string
		want       string
	}{
		{name: "configured IPv4", configured: "192.0.2.11", want: "http://192.0.2.11:8080"},
		{name: "configured IPv6", configured: "2001:db8::11", want: "http://[2001:db8::11]:8080"},
		{name: "configured hostname", configured: "installer.home.arpa", want: "http://installer.home.arpa:8080"},
		{name: "configured address with an agent port", configured: "192.0.2.11:19443", want: "http://192.0.2.11:8080"},
		{name: "explicit bare IP overrides configured address", endpoint: "192.0.2.42", configured: "192.0.2.11", want: "http://192.0.2.42:8080"},
		{name: "explicit host and port overrides configured address", endpoint: "installer.test:9080", configured: "192.0.2.11", want: "http://installer.test:9080"},
		{name: "explicit complete HTTP URL overrides configured address", endpoint: "http://installer.test:8080", configured: "192.0.2.11", want: "http://installer.test:8080"},
		{name: "explicit complete HTTPS URL overrides configured address", endpoint: "https://installer.test:8443", configured: "192.0.2.11", want: "https://installer.test:8443"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveInstallEndpoint(test.endpoint, mustManagement(t, test.configured).InstallerEndpoint())
			if err != nil || got != test.want {
				t.Fatalf("resolveInstallEndpoint() = %q, %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestInstallApplyHelpKeepsBundleInternal(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"install", "apply", "--help"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr=%s", err, stderr.String())
	}
	help := stdout.String()
	if !strings.Contains(help, "katlctl install apply --config cluster.yaml") || !strings.Contains(help, "--config string") {
		t.Fatalf("help does not advertise unified config input:\n%s", help)
	}
	for _, guidance := range []string{"configured node name or bootstrap address", "overrides the selected node's bootstrap address"} {
		if !strings.Contains(help, guidance) {
			t.Fatalf("help does not explain %q:\n%s", guidance, help)
		}
	}
	for _, hiddenDetail := range []string{"--config-bundle", "--source", "--token", "--token-file"} {
		if strings.Contains(help, hiddenDetail) {
			t.Fatalf("help exposes %q:\n%s", hiddenDetail, help)
		}
	}
}

func TestInstallApplyWaitsForRebootReady(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	installFirstBootAgent(t, "gen-0")
	var statusRequests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		request := statusRequests.Add(1)
		status := installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, "")
		if request > 1 {
			status = installTestStatus(handoff.HandoffAccepted, installstatus.StateRebootRequested, "Reboot")
			status.BundleAccepted = true
			status.SelectedNode = "cp-1"
			status.InstallStatus.InstalledGeneration = "gen-0"
		}
		_ = json.NewEncoder(w).Encode(status)
	})
	mux.HandleFunc("POST /v1/config-bundle", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.URL.Query().Get("node") != "cp-1" || !strings.HasPrefix(r.URL.Query().Get("digest"), "sha256:") || r.URL.Query().Get("acknowledgeStorageWipe") != "cp-1/data" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		status := installTestStatus(handoff.HandoffAccepted, installstatus.StateRunning, "WaitForLocalConfig")
		status.BundleAccepted = true
		status.SelectedNode = "cp-1"
		_ = json.NewEncoder(w).Encode(status)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"install", "apply", "--config", sourcePath,
		"--output", "json",
		"--endpoint", ts.URL,
		"--node", "cp-1",
		"--acknowledge-storage-wipe", "cp-1/data",
		"--timeout", "5s",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v, stderr=%s", err, stderr.String())
	}
	var report installHandoffReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Handoff.InstallStatus.State != installstatus.StateRebootRequested || !strings.Contains(stderr.String(), "reboot-requested") {
		t.Fatalf("report=%#v stderr=%q", report, stderr.String())
	}
}

func TestInstallApplyReportsClassifiedFailure(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	var statusRequests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		state := installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, "")
		if statusRequests.Add(1) > 1 {
			state = installTestStatus(handoff.HandoffAccepted, installstatus.StateFailedBeforeMutation, "Validate")
			state.InstallStatus.LastError = "target disk was not found"
			state.InstallStatus.RetryHint = "correct the failure, then run katlctl install apply --config " + installstatus.ConfigPlaceholder + " --node cp-1"
		}
		_ = json.NewEncoder(w).Encode(state)
	})
	mux.HandleFunc("POST /v1/config-bundle", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(installTestStatus(handoff.HandoffAccepted, installstatus.StateRunning, "Validate"))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"install", "apply", "--config", sourcePath, "--endpoint", ts.URL,
		"--node", "cp-1", "--timeout", "5s",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "failed-before-mutation") {
		t.Fatalf("run() error = %v", err)
	}

	wantRemedy := "target disk was not found; correct the failure, then run katlctl install apply --config " + sourcePath + " --node cp-1"
	if got := strings.Count(stdout.String()+err.Error(), "target disk was not found"); got != 1 {
		t.Fatalf("failure reported %d times, want once:\nstdout=%s\nerr=%v", got, &stdout, err)
	}
	if !strings.Contains(stdout.String(), "Failure: "+wantRemedy+"\n") {
		t.Fatalf("stdout missing %q:\n%s", wantRemedy, &stdout)
	}
}

func TestInstallApplyJSONFailureNamesConfig(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	var statusRequests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		state := installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, "")
		if statusRequests.Add(1) > 1 {
			state = installTestStatus(handoff.HandoffAccepted, installstatus.StateFailedBeforeMutation, "Validate")
			state.InstallStatus.LastError = "target disk was not found"
			state.InstallStatus.RetryHint = "run katlctl install apply --config " + installstatus.ConfigPlaceholder
		}
		_ = json.NewEncoder(w).Encode(state)
	})
	mux.HandleFunc("POST /v1/config-bundle", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(installTestStatus(handoff.HandoffAccepted, installstatus.StateRunning, "Validate"))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"install", "apply", "--config", sourcePath, "--endpoint", ts.URL,
		"--node", "cp-1", "--timeout", "5s", "--output", "json",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "run katlctl install apply --config "+sourcePath) {
		t.Fatalf("run() error = %v", err)
	}
}

func TestInstallStatusRemedyUsesConfig(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		state := installTestStatus(handoff.HandoffAccepted, installstatus.StateFailedBeforeMutation, "Validate")
		state.InstallStatus.LastError = "target disk was not found"
		state.InstallStatus.RetryHint = "run katlctl install apply --config " + installstatus.ConfigPlaceholder
		_ = json.NewEncoder(w).Encode(state)
	}))
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"install", "status", "--config", sourcePath, "--endpoint", ts.URL, "--node", "cp-1"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if want := "run katlctl install apply --config " + sourcePath + "\n"; !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout missing %q:\n%s", want, &stdout)
	}
}

func TestInstallApplyValidatesLocallyBeforeNetwork(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"install", "apply", "--config", sourcePath, "--endpoint", ts.URL,
		"--node", "missing-node", "--no-wait",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "missing-node") {
		t.Fatalf("run() error = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("network requests = %d, want 0", requests.Load())
	}
}

func TestInstallApplySendsNoAuthorization(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, ""))
			return
		}
		requests.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Katl-Install-Token") != "" {
			http.Error(w, "unexpected authorization", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(installTestStatus(handoff.HandoffAccepted, installstatus.StateRunning, "Validate"))
	}))
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"install", "apply", "--config", sourcePath, "--endpoint", ts.URL,
		"--node", "cp-1", "--no-wait",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("POST requests = %d, want 1", requests.Load())
	}
}

func TestInstallApplyRejectsInvalidEndpoint(t *testing.T) {
	for _, endpoint := range []string{"installer.test:8080", "ftp://installer.test", "http://user@installer.test", "http://installer.test/path", "http://installer.test?token=secret"} {
		var stdout, stderr bytes.Buffer
		err := run(context.Background(), []string{"install", "status", "--endpoint", endpoint}, &stdout, &stderr)
		if err == nil {
			t.Fatalf("endpoint %q succeeded", endpoint)
		}
	}
}

func installTestStatus(handoffState handoff.HandoffState, state, step string) handoff.HandoffStatus {
	return handoff.HandoffStatus{
		State: handoffState,
		InstallStatus: installstatus.Record{
			APIVersion:  installstatus.APIVersion,
			Kind:        installstatus.Kind,
			State:       state,
			CurrentStep: step,
			UpdatedAt:   time.Now().UTC(),
		},
	}
}

func TestInstallApplyRejectsUnavailableStatusAfterSubmission(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	var submitted atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			submitted.Store(true)
			_ = json.NewEncoder(w).Encode(installTestStatus(handoff.HandoffAccepted, installstatus.StateRunning, "Partition"))
			return
		}
		if submitted.Load() {
			http.Error(w, "gone", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, ""))
	}))
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"install", "apply", "--config", sourcePath, "--endpoint", ts.URL,
		"--node", "cp-1", "--timeout", "3s",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "became unavailable") || !strings.Contains(err.Error(), "Partition") {
		t.Fatalf("run() error = %v", err)
	}
}

func TestInstallRequestRejectsOversizedResponse(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, strings.Repeat("x", maxInstallResponseSize+1))
	}))
	defer ts.Close()
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"install", "status", "--endpoint", ts.URL}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "response exceeds") {
		t.Fatalf("run() error = %v", err)
	}
}

func TestInstallStatusConfigSelection(t *testing.T) {
	server := httptest.NewServer(handoff.NewHandoffServerWithDefaultImage(nil, manifest.KatlosImage{}).Handler())
	defer server.Close()
	routeInstallers(t, map[string]string{"10.99.0.11:8080": server.Listener.Addr().String()})
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	// Status only needs addresses; credentials and host configuration files can be unavailable.
	source := strings.Replace(configBundleSource(), "address: 10.0.0.11", "address: 10.99.0.11", 1)
	source = strings.Replace(source, "managementAuthentication: mtls", "managementAuthentication: mtls\n  managementIdentity: unavailable-secret.yaml", 1)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, selection := range [][]string{{}, {"cp-1"}, {"--node", "cp-1"}} {
		var out bytes.Buffer
		args := append([]string{"install", "status"}, selection...)
		args = append(args, "--config", path, "-o", "json")
		if err := run(context.Background(), args, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		var report installHandoffReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if report.Endpoint != "http://10.99.0.11:8080" {
			t.Fatalf("endpoint %s", report.Endpoint)
		}
	}
}

func TestInstallReportShowsInstallationProgress(t *testing.T) {
	var out bytes.Buffer
	report := newInstallHandoffReport("http://192.0.2.1:8080", "cp-1", installTestStatus(handoff.HandoffAccepted, installstatus.StateRebootRequested, "Reboot"))
	if err := writeInstallReport(&out, "text", report); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "reboot-requested") || strings.Contains(out.String(), "install-starting") || !strings.Contains(out.String(), "cluster bootstrap") || !strings.Contains(out.String(), "katlctl node join cp-1 --config") {
		t.Fatalf("misleading final report: %s", &out)
	}
}

func TestInstallReportIncludesFailure(t *testing.T) {
	var out bytes.Buffer
	report := newInstallHandoffReport("http://192.0.2.1:8080", "cp-1", installTestStatus(handoff.HandoffAccepted, installstatus.StateFailedBeforeMutation, "Check disk"))
	report.Handoff.InstallStatus.LastError = "target disk is unavailable"
	report.Handoff.InstallStatus.RetryHint = "check the configured disk path"
	if err := writeInstallReport(&out, "text", report); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"target disk is unavailable", "check the configured disk path"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q: %s", want, &out)
		}
	}
}

func TestInstallApplyNoWaitingInstaller(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		state   handoff.HandoffState
		args    []string
		verbose bool
	}{
		{name: "selected node busy", status: http.StatusOK, state: handoff.HandoffAccepted, args: []string{"--node", "cp-1"}},
		{name: "only node unavailable", status: http.StatusServiceUnavailable},
		{name: "verbose logs the skip", status: http.StatusServiceUnavailable, args: []string{"--verbose"}, verbose: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("submitted config to a non-waiting installer")
				}
				if test.status != http.StatusOK {
					http.Error(w, "unavailable", test.status)
					return
				}
				_ = json.NewEncoder(w).Encode(installTestStatus(test.state, installstatus.StateRunning, "Install"))
			}))
			defer ts.Close()
			routeInstallers(t, map[string]string{"10.99.0.11:8080": ts.Listener.Addr().String()})
			sourcePath := writeClusterConfig(t)
			source := strings.Replace(configBundleSource(), "10.0.0.11", "10.99.0.11", 1)
			if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			args := append([]string{"install", "apply", "--config", sourcePath, "--no-wait"}, test.args...)
			err := run(context.Background(), args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "no waiting installer found at http://10.99.0.11:8080") || !strings.Contains(err.Error(), "--endpoint") {
				t.Fatalf("run() error = %v", err)
			}
			if strings.Contains(stdout.String(), "cp-1") {
				t.Fatalf("text output reported a skipped node:\n%s", stdout.String())
			}
			logged := strings.Contains(stderr.String(), "skipping node cp-1 at http://10.99.0.11:8080")
			hinted := strings.Contains(err.Error(), "rerun with --verbose")
			if logged != test.verbose || hinted == test.verbose {
				t.Fatalf("verbose=%v: skip logged=%v, hint=%v\nstderr: %s\nerror: %v", test.verbose, logged, hinted, stderr.String(), err)
			}
		})
	}
}

func TestInstallApplyStorageRejectionNamesSelector(t *testing.T) {
	disk := func(path, byID string) discovery.BlockDevice {
		return discovery.BlockDevice{Path: path, Type: discovery.DeviceDisk, ByID: []string{byID}, SizeBytes: 64 << 30}
	}
	root := disk("/dev/vda", "/dev/disk/by-id/ata-cp-root")
	const dataVolume = `      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/ata-cp-data
            filesystem: xfs
`
	for _, test := range []struct {
		name string
		// systemDisk replaces cp-1's system disk selector; volumes adds
		// cp-1's storage section.
		systemDisk string
		volumes    string
		disks      []discovery.BlockDevice
		rejection  string
		nextStep   string
		// flags are added to the command, and the next step repeats them.
		flags []string
	}{
		{
			name:       "system disk matches none with a named image",
			systemDisk: "byID: /dev/disk/by-id/virtio-nosuchdisk",
			disks:      []discovery.BlockDevice{root},
			rejection:  `target disk selector (byID="/dev/disk/by-id/virtio-nosuchdisk") matched no whole disk; disks present: /dev/vda`,
			nextStep:   `edit spec.nodes["cp-1"].install.systemDisk in CONFIG so it selects exactly one suitable disk, then rerun: katlctl install apply --config 'CONFIG' --node 'cp-1' --endpoint 'ENDPOINT' --katlos-image-url 'IMAGEURL' --katlos-image-metadata 'METADATA'`,
			flags:      writeImageMetadata(t, nil),
		},
		{
			name:       "system disk matches none",
			systemDisk: "byID: /dev/disk/by-id/virtio-nosuchdisk",
			disks:      []discovery.BlockDevice{root},
			rejection:  `target disk selector (byID="/dev/disk/by-id/virtio-nosuchdisk") matched no whole disk; disks present: /dev/vda`,
			nextStep:   `edit spec.nodes["cp-1"].install.systemDisk in CONFIG so it selects exactly one suitable disk, then rerun: katlctl install apply --config 'CONFIG' --node 'cp-1' --endpoint 'ENDPOINT'`,
		},
		{
			name:       "system disk matches several",
			systemDisk: "type: ssd",
			disks:      []discovery.BlockDevice{root, disk("/dev/vdb", "/dev/disk/by-id/ata-cp-data")},
			rejection:  `target disk selector (type="ssd") matched 2 whole disks`,
			nextStep:   `edit spec.nodes["cp-1"].install.systemDisk in CONFIG so it selects exactly one suitable disk, then rerun: katlctl install apply --config 'CONFIG' --node 'cp-1' --endpoint 'ENDPOINT'`,
		},
		{
			name:      "volume disk matches none",
			volumes:   strings.Replace(dataVolume, "            filesystem", "            wipe: true\n            filesystem", 1),
			disks:     []discovery.BlockDevice{root},
			rejection: `volume "data" disk: target disk selector (byID="/dev/disk/by-id/ata-cp-data") matched no whole disk`,
			nextStep:  `edit spec.nodes["cp-1"].storage.volumes[name="data"].selector.disk in CONFIG so it selects exactly one suitable disk, then rerun: katlctl install apply --config 'CONFIG' --node 'cp-1' --endpoint 'ENDPOINT'`,
		},
		{
			// The selector resolved; the remedy is the installer's own.
			name:      "volume disk without its partition",
			volumes:   dataVolume,
			disks:     []discovery.BlockDevice{root, disk("/dev/vdb", "/dev/disk/by-id/ata-cp-data")},
			rejection: `volume "data" disk: partition label u-data was not found on /dev/vdb; set wipe to true to initialize this disk`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			sourcePath := writeClusterConfig(t)
			source, err := os.ReadFile(sourcePath)
			if err != nil {
				t.Fatal(err)
			}
			if test.systemDisk != "" {
				source = bytes.Replace(source, []byte("byID: /dev/disk/by-id/ata-cp-root"), []byte(test.systemDisk), 1)
			}
			source = append(source, test.volumes...)
			if err := os.WriteFile(sourcePath, source, 0o644); err != nil {
				t.Fatal(err)
			}
			server := handoff.NewHandoffServerWithDefaultImage(nil, manifest.KatlosImage{
				LocalRef:         "images/katlos-install-test-x86_64.squashfs",
				SHA256:           strings.Repeat("a", 64),
				SizeBytes:        1,
				Version:          "test",
				Architecture:     "x86_64",
				RuntimeInterface: "katl-runtime-1",
				Role:             "install",
			})
			server.SetDiscovery(discovery.StaticDiscoverySource{Facts: discovery.HardwareFacts{BlockDevices: test.disks}})
			ts := httptest.NewServer(server.Handler())
			defer ts.Close()

			var stdout, stderr bytes.Buffer
			err = run(context.Background(), append([]string{
				"install", "apply", "--config", sourcePath, "--node", "cp-1", "--endpoint", ts.URL, "--no-wait",
			}, test.flags...), &stdout, &stderr)

			if err == nil || !strings.Contains(err.Error(), "submit installer config bundle: HTTP 400: plan storage targets: ") || !strings.Contains(err.Error(), test.rejection) {
				t.Fatalf("run() error = %v, want rejection containing %q", err, test.rejection)
			}
			replacements := []string{"CONFIG", sourcePath, "ENDPOINT", ts.URL}
			if len(test.flags) > 0 {
				replacements = append(replacements, "IMAGEURL", test.flags[1], "METADATA", test.flags[3])
			}
			nextStep := strings.NewReplacer(replacements...).Replace(test.nextStep)
			if test.nextStep == "" {
				if strings.Contains(err.Error(), "then rerun: ") {
					t.Fatalf("run() error = %v, want no selector guidance", err)
				}
				return
			}
			if !strings.HasSuffix(err.Error(), "; "+nextStep) {
				t.Fatalf("run() error =\n%v\nwant it to end with\n%s", err, nextStep)
			}
		})
	}
}

func TestInstallApplyOtherRejectionKeepsInstallerMessage(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, ""))
	})
	const rejection = "invalid destructive storage acknowledgement: unknown volume"
	mux.HandleFunc("POST /v1/config-bundle", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, rejection, http.StatusBadRequest)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{
		"install", "apply", "--config", sourcePath, "--node", "cp-1", "--endpoint", ts.URL, "--no-wait",
	}, &stdout, &stderr)

	if err == nil || !strings.HasSuffix(err.Error(), "submit installer config bundle: HTTP 400: "+rejection) {
		t.Fatalf("run() error = %v, want the installer rejection unchanged", err)
	}
}
