package handoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/manifest"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
)

func TestHandoffServerHealthStatusAndAnnouncement(t *testing.T) {
	server := newTestHandoffServer(t)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz error = %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/v1/status")
	if err != nil {
		t.Fatalf("GET /v1/status error = %v", err)
	}
	defer resp.Body.Close()
	var status HandoffStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.State != HandoffWaiting || status.ManifestAccepted {
		t.Fatalf("status = %#v", status)
	}
	if status.InstallStatus.State != "waiting-for-config" || status.InstallStatus.InputMode != "local-handoff" || status.InstallStatus.InputSource != "local-handoff" {
		t.Fatalf("install status = %#v", status.InstallStatus)
	}

	announcement := server.Announcement("http://192.0.2.10:8080/")
	if announcement != "katlos-install waiting for config at http://192.0.2.10:8080/v1/config-bundle" {
		t.Fatalf("announcement = %q", announcement)
	}
}

func TestHandoffStatusReportsStableSelectableDisks(t *testing.T) {
	server := newTestHandoffServer(t)
	server.SetDiscovery(discovery.StaticDiscoverySource{Facts: discovery.HardwareFacts{
		BlockDevices: []discovery.BlockDevice{
			{Path: "/dev/vda", Type: discovery.DeviceDisk, ByID: []string{"/dev/disk/by-id/virtio-root"}, Model: "Virtual Disk", SizeBytes: 64 << 30},
			{Path: "/dev/vdb", Type: discovery.DeviceDisk, Serial: "data", SizeBytes: 128 << 30, Partitions: []discovery.BlockDevice{{Path: "/dev/vdb1", Mountpoints: []string{"/mnt"}}}},
		},
	}})
	status := server.Status()
	if len(status.Disks) != 2 || !status.Disks[0].Selectable || status.Disks[0].ByID[0] != "/dev/disk/by-id/virtio-root" {
		t.Fatalf("disks = %#v", status.Disks)
	}
	if status.Disks[1].Selectable || !status.Disks[1].Mounted {
		t.Fatalf("mounted disk = %#v", status.Disks[1])
	}
}

func TestHandoffServerConfiguresSSHWithoutStartingInstall(t *testing.T) {
	server := newTestHandoffServer(t)
	var configured []string
	server.SetSSHConfigurer(func(_ context.Context, keys []string) error {
		configured = append([]string(nil), keys...)
		return nil
	})
	request := httptest.NewRequest(http.MethodPost, "/v1/ssh-access", strings.NewReader(`{"authorizedKeys":["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example"]}`))
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("POST /v1/ssh-access status = %d, body=%s", response.Code, response.Body.String())
	}
	var status HandoffStatus
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		t.Fatalf("decode SSH access response: %v", err)
	}
	if status.State != HandoffWaiting || !status.SSHAccess.Enabled || status.SSHAccess.Account != "root" || status.SSHAccess.AuthorizedKeyCount != 1 {
		t.Fatalf("SSH access status = %#v", status)
	}
	if len(configured) != 1 || !strings.Contains(configured[0], "katl@example") {
		t.Fatalf("configured keys = %#v", configured)
	}
	if len(server.Bundle().Data) != 0 || len(server.Manifest()) != 0 {
		t.Fatal("SSH access handoff started an install")
	}
	if got := server.Status().SSHAccess; !got.Enabled || got.AuthorizedKeyCount != 1 {
		t.Fatalf("durable live SSH status = %#v", got)
	}
}

func TestHandoffServerRefusesUnavailableSSHConfiguration(t *testing.T) {
	server := newTestHandoffServer(t)
	request := httptest.NewRequest(http.MethodPost, "/v1/ssh-access", strings.NewReader(`{"authorizedKeys":["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example"]}`))
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusNotImplemented || !strings.Contains(response.Body.String(), "unavailable") {
		t.Fatalf("POST /v1/ssh-access status = %d, body=%s", response.Code, response.Body.String())
	}
}

func TestSSHAccessRejectsInvalidKeys(t *testing.T) {
	for _, body := range []string{
		`{"authorizedKeys":[]}`,
		`{"authorizedKeys":["not a key"]}`,
		`{"authorizedKeys":["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm comment\nsecond line"]}`,
		strings.Repeat(" ", 64<<10) + `{}`,
	} {
		server := newTestHandoffServer(t)
		server.SetSSHConfigurer(func(context.Context, []string) error {
			t.Error("invalid request changed SSH access")
			return nil
		})
		request := httptest.NewRequest(http.MethodPost, "/v1/ssh-access", strings.NewReader(body))
		response := httptest.NewRecorder()

		server.Handler().ServeHTTP(response, request)

		if response.Code != http.StatusBadRequest || server.Status().SSHAccess.Enabled {
			t.Fatalf("invalid request: status=%d enabled=%v", response.Code, server.Status().SSHAccess.Enabled)
		}
	}
}

func TestHandoffStatusUsesDurableInstallerState(t *testing.T) {
	server := newTestHandoffServer(t)
	durable := server.Status().InstallStatus
	durable.State = "reboot-requested"
	durable.CurrentStep = "Reboot"
	durable.InstalledGeneration = "0"
	server.SetStatusReader(func() (installstatus.Record, error) {
		return durable, nil
	})
	server.SetEncryptedVolumesReader(func() ([]installstatus.EncryptedVolume, error) {
		return []installstatus.EncryptedVolume{{Name: "data"}}, nil
	})
	server.SetWarningsReader(func() ([]string, error) {
		return []string{"legacy bundle"}, nil
	})

	status := server.Status()
	if len(status.EncryptedVolumes) != 1 || status.EncryptedVolumes[0].Name != "data" {
		t.Fatalf("encrypted volumes = %#v", status.EncryptedVolumes)
	}
	if len(status.Warnings) != 1 || status.Warnings[0] != "legacy bundle" {
		t.Fatalf("warnings = %q", status.Warnings)
	}
	if status.InstallStatus.State != "reboot-requested" || status.InstallStatus.CurrentStep != "Reboot" || status.InstallStatus.InstalledGeneration != "0" {
		t.Fatalf("durable install status = %#v", status.InstallStatus)
	}

	server.SetStatusReader(func() (installstatus.Record, error) {
		return installstatus.Record{}, os.ErrNotExist
	})
	if fallback := server.Status().InstallStatus; fallback.State != "waiting-for-config" {
		t.Fatalf("fallback status = %#v", fallback)
	}
}

func TestHandoffStatusDoesNotRegressNewAttemptToOlderDurableState(t *testing.T) {
	server := newTestHandoffServer(t)
	durable := installstatus.New(installstatus.StateFailedBeforeMutation, time.Now().Add(-time.Hour))
	durable.LastError = "old failure"
	server.SetStatusReader(func() (installstatus.Record, error) {
		return durable, nil
	})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	resp := postManifest(t, ts.URL, validManifestJSON())
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", resp.StatusCode)
	}
	status := server.Status()
	if status.InstallStatus.State != installstatus.StateRunning || status.InstallStatus.LastError != "" {
		t.Fatalf("accepted status regressed to old durable state = %#v", status.InstallStatus)
	}
}

func TestHandoffServerAcceptsOneManifest(t *testing.T) {
	server := newTestHandoffServer(t)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	manifest := validManifestJSON()
	resp := postManifest(t, ts.URL, manifest)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST valid manifest status = %d, want 200", resp.StatusCode)
	}
	if got := string(server.Manifest()); got != string(manifest) {
		t.Fatalf("stored manifest = %s", got)
	}
	status := server.Status()
	if status.InstallStatus.RequestDigest == "" || status.InstallStatus.InputSource != "local-handoff" || status.InstallStatus.KatlosImage.SHA256 == "" {
		t.Fatalf("accepted status missing digest/image: %#v", status.InstallStatus)
	}
	if status.InstallStatus.KatlosImage.URL != "https://example.invalid/katlos-install.squashfs" {
		t.Fatalf("status image URL = %q", status.InstallStatus.KatlosImage.URL)
	}

	resp = postManifest(t, ts.URL, manifest)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second POST status = %d, want 409", resp.StatusCode)
	}
}

func TestAutomaticRetry(t *testing.T) {
	for _, test := range []struct {
		name       string
		state      string
		mutated    bool
		wantStatus int
	}{
		{"before mutation", installstatus.StateFailedBeforeMutation, false, http.StatusOK},
		{"after mutation", installstatus.StateFailedAfterMutation, true, http.StatusConflict},
		{"inconsistent status", installstatus.StateFailedBeforeMutation, true, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestHandoffServer(t)
			server.BeginAutomatic("cp-1")
			ts := httptest.NewServer(server.Handler())
			defer ts.Close()

			response := postManifest(t, ts.URL, validManifestJSON())
			response.Body.Close()
			if response.StatusCode != http.StatusConflict {
				t.Fatalf("competing install status = %d", response.StatusCode)
			}

			failure := installstatus.New(test.state, time.Now())
			failure.DestructiveMutation = test.mutated
			failure.LastError = "automatic installation failed"
			server.PrepareRetry(failure)
			response, err := http.Get(ts.URL + "/v1/status")
			if err != nil {
				t.Fatal(err)
			}
			var observed HandoffStatus
			err = json.NewDecoder(response.Body).Decode(&observed)
			response.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if test.wantStatus == http.StatusOK && observed.InstallStatus.LastError != failure.LastError {
				t.Fatalf("retry lost failure evidence: %+v", observed)
			}

			response = postManifest(t, ts.URL, validManifestJSON())
			response.Body.Close()
			if response.StatusCode != test.wantStatus {
				t.Fatalf("retry status = %d, want %d", response.StatusCode, test.wantStatus)
			}
		})
	}
}

func TestHandoffServerAllowsRetryOnlyBeforeMutation(t *testing.T) {
	server := newTestHandoffServer(t)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	resp := postManifest(t, ts.URL, validManifestJSON())
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first POST status = %d, want 200", resp.StatusCode)
	}

	failure := installstatus.New(installstatus.StateFailedBeforeMutation, time.Now().Add(time.Second))
	failure.CurrentStep = "PlanInstall"
	failure.LastError = "target disk selector matched no disks"
	if !server.PrepareRetry(failure) {
		t.Fatal("PrepareRetry() = false for failed-before-mutation")
	}
	status := server.Status()
	if status.State != HandoffWaiting || status.ManifestAccepted || status.BundleAccepted || status.SelectedNode != "" {
		t.Fatalf("retry status = %#v", status)
	}
	if status.InstallStatus.State != installstatus.StateFailedBeforeMutation || status.InstallStatus.LastError != failure.LastError {
		t.Fatalf("retry install status = %#v", status.InstallStatus)
	}

	resp = postManifest(t, ts.URL, validManifestJSON())
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retry POST status = %d, want 200", resp.StatusCode)
	}

	refused := installstatus.New(installstatus.StateInstallRefused, time.Now().Add(2*time.Second))
	refused.RefusalReason = "existing signatures require explicit approval"
	if !server.PrepareRetry(refused) {
		t.Fatal("PrepareRetry() = false for install refusal before mutation")
	}
	resp = postManifest(t, ts.URL, validManifestJSON())
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-refusal retry status = %d, want 200", resp.StatusCode)
	}

	unsafe := installstatus.New(installstatus.StateFailedAfterMutation, time.Now().Add(2*time.Second))
	unsafe.DestructiveMutation = true
	if server.PrepareRetry(unsafe) {
		t.Fatal("PrepareRetry() = true after destructive mutation")
	}
	if status := server.Status(); status.State != HandoffAccepted || !status.ManifestAccepted {
		t.Fatalf("unsafe retry changed accepted handoff = %#v", status)
	}
}

func TestHandoffServerAcceptsConfigBundleWithSelectedNode(t *testing.T) {
	server := newTestHandoffServer(t)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	bundle, result := validConfigBundle(t)

	resp := postBundle(t, ts.URL, "cp-1", result.Digest, bundle)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST valid bundle status = %d, want 200", resp.StatusCode)
	}
	payload := server.Bundle()
	if !bytes.Equal(payload.Data, bundle) || payload.NodeName != "cp-1" {
		t.Fatalf("stored bundle = %d bytes node=%q", len(payload.Data), payload.NodeName)
	}
	status := server.Status()
	if !status.BundleAccepted || status.ManifestAccepted || status.SelectedNode != "cp-1" {
		t.Fatalf("handoff status = %#v", status)
	}
	if status.InstallStatus.BundleDigest != result.Digest || status.InstallStatus.SourceDigest == "" || status.InstallStatus.NodeMaterialDigest == "" {
		t.Fatalf("install status missing bundle digests: %#v", status.InstallStatus)
	}

	resp = postManifest(t, ts.URL, validManifestJSON())
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("manifest after bundle status = %d, want 409", resp.StatusCode)
	}
}

func TestHandoffServerHonorsWipeForNonBlankStorage(t *testing.T) {
	server := newTestHandoffServer(t)
	server.SetDiscovery(discovery.StaticDiscoverySource{Facts: discovery.HardwareFacts{BlockDevices: []discovery.BlockDevice{
		{Path: "/dev/vda", Type: discovery.DeviceDisk, ByID: []string{"/dev/disk/by-id/ata-root"}, SizeBytes: 64 << 30},
		{Path: "/dev/vdb", Type: discovery.DeviceDisk, DiskSeq: 2, ByDiskSeq: "/dev/disk/by-diskseq/2", ByID: []string{"/dev/disk/by-id/ata-data"}, SizeBytes: 64 << 30, PartitionSignature: "gpt"},
	}}})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	source := strings.Replace(validBundleSourceConfig(), "      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-root\n", `      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-root
      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/ata-data
            filesystem: xfs
            wipe: true
`, 1)
	bundle, result := configBundleFromSource(t, source)

	resp := postBundle(t, ts.URL, "cp-1", result.Digest, bundle)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("wipe POST status=%d body=%s", resp.StatusCode, body)
	}
}

func TestHandoffServerHonorsWipeForRawManifestStorage(t *testing.T) {
	server := newTestHandoffServer(t)
	server.SetDiscovery(discovery.StaticDiscoverySource{Facts: discovery.HardwareFacts{BlockDevices: []discovery.BlockDevice{
		{Path: "/dev/vda", Type: discovery.DeviceDisk, ByID: []string{"/dev/disk/by-id/ata-root"}, SizeBytes: 64 << 30},
		{Path: "/dev/vdb", Type: discovery.DeviceDisk, DiskSeq: 2, ByDiskSeq: "/dev/disk/by-diskseq/2", ByID: []string{"/dev/disk/by-id/ata-data"}, SizeBytes: 64 << 30, PartitionSignature: "gpt"},
	}}})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	install := []byte(`"targetDisk": {"byID": "/dev/disk/by-id/ata-root"},
			"volumes": [{
				"name": "data",
				"selector": {"disk": {"byID": "/dev/disk/by-id/ata-data"}},
				"filesystem": "xfs",
				"wipe": true
			}]`)
	input := bytes.Replace(validManifestJSON(), []byte(`"targetDisk": {"byID": "/dev/disk/by-id/ata-root"}`), install, 1)

	resp := postManifest(t, ts.URL, input)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("wipe POST status=%d body=%s", resp.StatusCode, body)
	}
}

func TestHandoffServerRejectsConfigBundleWithoutSelectedNode(t *testing.T) {
	server := newTestHandoffServer(t)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	bundle, result := validConfigBundle(t)

	resp := postBundle(t, ts.URL, "", result.Digest, bundle)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST bundle without node status = %d, want 400", resp.StatusCode)
	}
	if server.Status().State != HandoffWaiting {
		t.Fatalf("state = %s, want waiting after invalid bundle", server.Status().State)
	}
}

func TestHandoffServerValidatesBeforeAccepting(t *testing.T) {
	server := newTestHandoffServer(t)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	resp := postManifest(t, ts.URL, []byte(`{"apiVersion":"wrong","kind":"InstallManifest"}`))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid manifest status = %d, want 400", resp.StatusCode)
	}
	if server.Status().State != HandoffWaiting {
		t.Fatalf("state = %s, want waiting after invalid manifest", server.Status().State)
	}
}

func TestValidateManifestEnvelope(t *testing.T) {
	if err := ValidateInstallManifestEnvelope(validManifestJSON()); err != nil {
		t.Fatalf("ValidateInstallManifestEnvelope(valid) error = %v", err)
	}

	namedManifest := bytes.Replace(validManifestJSON(), []byte(`"node": {`), []byte(`"metadata": {"name": "lab-node-01"}, "node": {`), 1)
	err := ValidateInstallManifestEnvelope(namedManifest)
	if err == nil {
		t.Fatal("ValidateInstallManifestEnvelope() error = nil, want metadata rejection")
	}
	if !strings.Contains(err.Error(), "unknown field") || !strings.Contains(err.Error(), "metadata") {
		t.Fatalf("error = %q, want metadata rejection", err)
	}

	unsafeManifest := []byte(`{
		"apiVersion": "install.katl.dev/v1alpha1",
		"kind": "InstallManifest",
		"node": {
			"identity": {
				"hostname": "lab-node-01",
				"ssh": {"authorizedKeys": ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example"]}
			},
			"systemRole": "control-plane"
		},
		"install": {
    "wipeTarget": true,
			"targetDisk": {"byID": "/dev/disk/by-id/ata-root"}
		},
		"katlosImage": {
			"url": "https://example.invalid/katlos-install.squashfs",
			"sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"sizeBytes": 1073741824,
			"version": "2026.06.04",
			"architecture": "x86_64",
			"runtimeInterface": "katl-runtime-1",
			"role": "install"
		},
		"etc": {
			"files": {
				"/etc/kubernetes/admin.conf": "unsafe\n"
			}
		}
	}`)
	err = ValidateInstallManifestEnvelope(unsafeManifest)
	if err == nil {
		t.Fatal("ValidateInstallManifestEnvelope() error = nil, want top-level etc rejection")
	}
	if !strings.Contains(err.Error(), "unknown field") || !strings.Contains(err.Error(), "etc") {
		t.Fatalf("error = %q, want top-level etc rejection", err)
	}
}

func newTestHandoffServer(t *testing.T) *HandoffServer {
	t.Helper()
	return NewHandoffServerWithDefaultImage(nil, manifest.KatlosImage{
		LocalRef:         "images/katlos-install-test-x86_64.squashfs",
		SHA256:           strings.Repeat("a", 64),
		SizeBytes:        1,
		Version:          "test",
		Architecture:     "x86_64",
		RuntimeInterface: "katl-runtime-1",
		Role:             "install",
	})
}

func postManifest(t *testing.T, baseURL string, manifest []byte, acknowledgements ...string) *http.Response {
	t.Helper()
	query := url.Values{}
	for _, acknowledgement := range acknowledgements {
		query.Add("acknowledgeStorageWipe", acknowledgement)
	}
	endpoint := baseURL + "/v1/install"
	if encoded := query.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(manifest))
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/install error = %v", err)
	}
	return resp
}

func postBundle(t *testing.T, baseURL, node, digest string, bundle []byte, acknowledgements ...string) *http.Response {
	t.Helper()
	query := url.Values{"node": []string{node}, "digest": []string{digest}}
	for _, acknowledgement := range acknowledgements {
		query.Add("acknowledgeStorageWipe", acknowledgement)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/config-bundle?"+query.Encode(), bytes.NewReader(bundle))
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/config-bundle error = %v", err)
	}
	return resp
}

func validConfigBundle(t *testing.T) ([]byte, configbundle.Result) {
	return configBundleFromSource(t, validBundleSourceConfig())
}

func configBundleFromSource(t *testing.T, source string) ([]byte, configbundle.Result) {
	t.Helper()
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "cluster.yaml")
	if err := os.WriteFile(sourcePath, []byte(source), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	archive, result, err := configbundle.BuildArchive(configbundle.BuildRequest{SourcePath: sourcePath})
	if err != nil {
		t.Fatalf("BuildArchive() error = %v", err)
	}
	return archive, result
}

func validManifestJSON() []byte {
	return []byte(`{
		"apiVersion": "install.katl.dev/v1alpha1",
		"kind": "InstallManifest",
		"node": {
			"identity": {
				"hostname": "lab-node-01",
				"ssh": {
					"authorizedKeys": [
						"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example"
					]
				}
			},
			"systemRole": "control-plane"
		},
		"install": {
    "wipeTarget": true,
			"targetDisk": {"byID": "/dev/disk/by-id/ata-root"}
		},
		"katlosImage": {
			"url": "https://example.invalid/katlos-install.squashfs",
			"sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"sizeBytes": 1073741824,
			"version": "2026.06.04",
			"architecture": "x86_64",
			"runtimeInterface": "katl-runtime-1",
			"role": "install"
		}
	}`)
}

func validBundleSourceConfig() string {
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
    access:
      ssh:
        authorizedKeys:
          - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example
  nodes:
    - name: cp-1
      controlPlane: true
      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-root
`
}

func TestHandoffStatusReportsDisksWithoutHardwareIdentity(t *testing.T) {
	server := newTestHandoffServer(t)
	server.SetDiscovery(discovery.StaticDiscoverySource{Facts: discovery.HardwareFacts{BlockDevices: []discovery.BlockDevice{{
		Path: "/dev/vda", Type: discovery.DeviceDisk, SizeBytes: 64 << 30, Rotational: true,
		ByPath:             []string{"/dev/disk/by-path/pci-0000:00:04.0"},
		PartitionSignature: "gpt", PartitionTableUUID: "6f1e3c2a-8d4b-4f5e-9a7c-1b2d3e4f5a6b",
	}}}})

	got := server.Status().Disks
	want := []HandoffDisk{{
		Path: "/dev/vda", ByPath: []string{"/dev/disk/by-path/pci-0000:00:04.0"}, GPTGUID: "6f1e3c2a-8d4b-4f5e-9a7c-1b2d3e4f5a6b",
		Type: discovery.DiskTypeHDD, SizeBytes: 64 << 30, Selectable: true,
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("disks = %#v, want %#v", got, want)
	}
}

func TestHandoffServerResolvesSystemDiskSelectors(t *testing.T) {
	facts := discovery.HardwareFacts{BlockDevices: []discovery.BlockDevice{
		{Path: "/dev/vda", Type: discovery.DeviceDisk, SizeBytes: 64 << 30, ByPath: []string{"/dev/disk/by-path/pci-0000:00:04.0"}},
		{Path: "/dev/vdb", Type: discovery.DeviceDisk, SizeBytes: 64 << 30, ByPath: []string{"/dev/disk/by-path/pci-0000:00:05.0"}},
	}}
	for _, tt := range []struct {
		name     string
		selector string
		status   int
		want     string
	}{
		{"kernel name", "name: /dev/vda", http.StatusOK, ""},
		{"attachment path and size", "byPath: /dev/disk/by-path/pci-0000:00:05.0\n          size: \">= 32GiB\"", http.StatusOK, ""},
		{"ambiguous size", "size: 64GiB", http.StatusBadRequest, "matched 2 whole disks"},
		{"no match", "name: /dev/sda", http.StatusBadRequest, "byPath=/dev/disk/by-path/pci-0000:00:05.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := newTestHandoffServer(t)
			server.SetDiscovery(discovery.StaticDiscoverySource{Facts: facts})
			ts := httptest.NewServer(server.Handler())
			defer ts.Close()
			source := strings.Replace(validBundleSourceConfig(), "          byID: /dev/disk/by-id/ata-root\n", "          "+tt.selector+"\n", 1)
			bundle, result := configBundleFromSource(t, source)

			resp := postBundle(t, ts.URL, "cp-1", result.Digest, bundle)
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode != tt.status || !strings.Contains(string(body), tt.want) {
				t.Fatalf("status=%d body=%s, want %d containing %q", resp.StatusCode, body, tt.status, tt.want)
			}
		})
	}
}

// changingDisks is a discovery source whose disks a test changes between
// requests, as hot-attaching or detaching a disk does.
type changingDisks struct {
	mu    sync.Mutex
	disks []discovery.BlockDevice
}

func (c *changingDisks) set(disks ...discovery.BlockDevice) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disks = disks
}

func (c *changingDisks) Discover(context.Context) (discovery.HardwareFacts, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return discovery.HardwareFacts{BlockDevices: append([]discovery.BlockDevice(nil), c.disks...)}, nil
}

var (
	rootDisk = discovery.BlockDevice{Path: "/dev/vda", Type: discovery.DeviceDisk, ByID: []string{"/dev/disk/by-id/ata-root"}, SizeBytes: 64 << 30}
	dataDisk = discovery.BlockDevice{Path: "/dev/vdb", Type: discovery.DeviceDisk, DiskSeq: 2, ByDiskSeq: "/dev/disk/by-diskseq/2", ByID: []string{"/dev/disk/by-id/ata-data"}, SizeBytes: 64 << 30}
)

func TestHandoffStatusReflectsCurrentDisks(t *testing.T) {
	disks := &changingDisks{}
	disks.set(rootDisk)
	server := newTestHandoffServer(t)
	server.SetDiscovery(disks)
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	paths := func() []string {
		t.Helper()
		resp, err := http.Get(ts.URL + "/v1/status")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var status HandoffStatus
		if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, disk := range status.Disks {
			paths = append(paths, disk.Path)
		}
		return paths
	}

	if got := paths(); !reflect.DeepEqual(got, []string{"/dev/vda"}) {
		t.Fatalf("initial disks = %v, want [/dev/vda]", got)
	}

	disks.set(rootDisk, dataDisk)
	if got := paths(); !reflect.DeepEqual(got, []string{"/dev/vda", "/dev/vdb"}) {
		t.Fatalf("disks after attach = %v, want [/dev/vda /dev/vdb]", got)
	}

	disks.set(rootDisk)
	if got := paths(); !reflect.DeepEqual(got, []string{"/dev/vda"}) {
		t.Fatalf("disks after detach = %v, want [/dev/vda]", got)
	}
}

func TestHandoffServerValidatesAgainstCurrentDisks(t *testing.T) {
	source := strings.Replace(validBundleSourceConfig(), "      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-root\n", `      install:
        systemDisk:
          byID: /dev/disk/by-id/ata-root
      storage:
        volumes:
          - name: data
            selector:
              disk:
                byID: /dev/disk/by-id/ata-data
            filesystem: xfs
            wipe: true
`, 1)
	bundle, result := configBundleFromSource(t, source)

	for _, tt := range []struct {
		name   string
		before []discovery.BlockDevice
		after  []discovery.BlockDevice
		status int
		want   string
	}{
		{"attached", []discovery.BlockDevice{rootDisk}, []discovery.BlockDevice{rootDisk, dataDisk}, http.StatusOK, ""},
		{"detached", []discovery.BlockDevice{rootDisk, dataDisk}, []discovery.BlockDevice{rootDisk}, http.StatusBadRequest, `volume "data"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			disks := &changingDisks{}
			disks.set(tt.before...)
			server := newTestHandoffServer(t)
			server.SetDiscovery(disks)
			ts := httptest.NewServer(server.Handler())
			defer ts.Close()
			if got := len(server.Status().Disks); got != len(tt.before) {
				t.Fatalf("initial inventory has %d disks, want %d", got, len(tt.before))
			}

			disks.set(tt.after...)
			resp := postBundle(t, ts.URL, "cp-1", result.Digest, bundle)
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode != tt.status || !strings.Contains(string(body), tt.want) {
				t.Fatalf("POST status=%d body=%s, want %d containing %q", resp.StatusCode, body, tt.status, tt.want)
			}
		})
	}
}

func TestHandoffServerReportsDiscoveryFailure(t *testing.T) {
	server := newTestHandoffServer(t)
	server.SetDiscovery(discovery.StaticDiscoverySource{Err: errors.New("lsblk discovery: exit status 1")})
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	status := server.Status()
	if len(status.Disks) != 0 || !strings.Contains(status.DiskInventoryError, "lsblk discovery") {
		t.Fatalf("status disks=%v error=%q, want no disks and the discovery error", status.Disks, status.DiskInventoryError)
	}

	bundle, result := validConfigBundle(t)
	resp := postBundle(t, ts.URL, "cp-1", result.Digest, bundle)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "lsblk discovery") {
		t.Fatalf("POST status=%d body=%s, want 400 naming the discovery error", resp.StatusCode, body)
	}
	if server.Status().State != HandoffWaiting {
		t.Fatal("installer accepted a bundle it could not validate")
	}
}

func TestHandoffStatusOmitsDisksOnceAccepted(t *testing.T) {
	server := newTestHandoffServer(t)
	server.SetDiscovery(discovery.StaticDiscoverySource{Err: errors.New("lsblk discovery: exit status 1")})
	server.BeginAutomatic("cp-1")

	status := server.Status()
	if len(status.Disks) != 0 || status.DiskInventoryError != "" {
		t.Fatalf("accepted install reports disks=%v error=%q, want no inventory", status.Disks, status.DiskInventoryError)
	}
}

func TestHandoffDiskWithMountedMappingIsNotSelectable(t *testing.T) {
	disks := handoffDisks(discovery.HardwareFacts{
		BlockDevices: []discovery.BlockDevice{{
			Path: "/dev/sda", Type: discovery.DeviceDisk,
			Partitions: []discovery.BlockDevice{{
				Path: "/dev/sda1", Type: discovery.DevicePartition,
				Partitions: []discovery.BlockDevice{{Path: "/dev/mapper/data", Type: discovery.DeviceCrypt}},
			}},
		}},
		Mounts: []discovery.MountFact{{Source: "/dev/mapper/data", Target: "/var/mnt/data"}},
	})

	if !disks[0].Mounted || disks[0].Selectable {
		t.Fatalf("disk = %+v, want mounted and not selectable", disks[0])
	}
}
