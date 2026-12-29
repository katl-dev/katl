package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/handoff"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/recoverykey"
)

func writeEncryptedClusterConfig(t *testing.T) string {
	t.Helper()
	path := writeClusterConfig(t)
	source := strings.Replace(configBundleSource(), "  defaults:\n", `  defaults:
    storage:
      state:
        encryption:
          type: luks2
          unlock:
            tpm2: {}
`, 1)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// keyInstaller is an installer that installs with the recovery key it is sent
// and reports proving it.
type keyInstaller struct {
	t *testing.T
	// config is the ClusterConfig whose recovery key file is read as each
	// request arrives.
	config string
	// noKeys is installer media that predates storage encryption.
	noKeys bool

	mu       sync.Mutex
	keys     map[string]string
	key      string
	saved    []recoverykey.Entry
	bundles  [][]byte
	accepted bool
}

func (i *keyInstaller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	i.mu.Lock()
	defer i.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/status":
		status := installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, "")
		if i.accepted {
			status = installTestStatus(handoff.HandoffAccepted, installstatus.StateRebootRequested, "Reboot")
			status.SelectedNode = "cp-1"
			status.InstallStatus.InstalledGeneration = "gen-0"
			for _, name := range slices.Sorted(maps.Keys(i.keys)) {
				status.InstallStatus.EncryptedVolumes = append(status.InstallStatus.EncryptedVolumes, installstatus.EncryptedVolume{
					Name: name, LUKSUUID: "luks-uuid", Proved: []string{installstatus.ProvedRecoveryKey, installstatus.ProvedTPM2},
				})
			}
		}
		_ = json.NewEncoder(w).Encode(status)
	case "POST /v1/recovery-keys":
		if i.noKeys {
			http.NotFound(w, r)
			return
		}
		var request handoff.RecoveryKeysRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			i.t.Error(err)
		}
		i.keys, i.key = request.Keys, request.Keys["state"]
		i.saved = savedKeys(i.t, i.config)
		_ = json.NewEncoder(w).Encode(handoff.RecoveryKeysResponse{Reference: "keys-1"})
	case "POST /v1/config-bundle":
		data, _ := io.ReadAll(r.Body)
		i.bundles = append(i.bundles, data)
		if r.URL.Query().Get("recoveryKeys") != "keys-1" {
			http.Error(w, "recovery keys are required", http.StatusBadRequest)
			return
		}
		i.accepted = true
		status := installTestStatus(handoff.HandoffAccepted, installstatus.StateRunning, "Partition")
		status.SelectedNode = "cp-1"
		_ = json.NewEncoder(w).Encode(status)
	default:
		http.NotFound(w, r)
	}
}

func savedKeys(t *testing.T, config string) []recoverykey.Entry {
	t.Helper()
	store, _, _, err := recoveryKeys(config)
	if err != nil {
		t.Error(err)
		return nil
	}
	entries, err := store.Entries()
	if err != nil {
		t.Error(err)
	}
	return entries
}

func installEncrypted(endpoint, config string, extra ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	args := append([]string{"install", "apply", "--config", config, "--endpoint", endpoint, "--node", "cp-1", "--timeout", "5s"}, extra...)
	err := run(context.Background(), args, &stdout, &stderr)
	output := stdout.String() + stderr.String()
	if err != nil {
		output += err.Error()
	}
	return output, err
}

func TestInstallApplySavesRecoveryKeyBeforeSendingIt(t *testing.T) {
	config := writeEncryptedClusterConfig(t)
	installFirstBootAgent(t, "gen-0")
	installer := &keyInstaller{t: t, config: config}
	server := httptest.NewServer(installer)
	defer server.Close()

	output, err := installEncrypted(server.URL, config)

	if err != nil {
		t.Fatalf("install apply = %v: %s", err, output)
	}
	if len(installer.saved) != 1 || string(installer.saved[0].Key.Secret()) != installer.key {
		t.Fatalf("the key sent to the installer was not saved when it arrived: %d saved keys", len(installer.saved))
	}
	entries := savedKeys(t, config)
	if len(entries) != 1 || entries[0].State != recoverykey.Active || entries[0].LUKSUUID != "luks-uuid" {
		t.Fatalf("saved keys after install = %+v", entries)
	}
	if strings.Contains(output, installer.key) || len(installer.bundles) != 1 || bytes.Contains(installer.bundles[0], []byte(installer.key)) {
		t.Fatalf("the recovery key is in the output or the config bundle:\n%s", output)
	}
	for _, want := range []string{"recovery-keys.yaml", "Back this file up", "state encrypted (LUKS2, TPM2 + recovery key)"} {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}
}

func TestInstallApplySavesTheKeyOfADeclaredDataVolume(t *testing.T) {
	config := writeClusterConfig(t)
	source := configBundleSource() + encryptedDataVolume
	if err := os.WriteFile(config, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	installFirstBootAgent(t, "gen-0")
	installer := &keyInstaller{t: t, config: config}
	server := httptest.NewServer(installer)
	defer server.Close()

	output, err := installEncrypted(server.URL, config)

	if err != nil {
		t.Fatalf("install apply = %v: %s", err, output)
	}
	if len(installer.keys) != 1 || len(installer.saved) != 1 || installer.saved[0].Volume.Name != "data" || string(installer.saved[0].Key.Secret()) != installer.keys["data"] {
		t.Fatalf("the data volume's key was not saved when it arrived: %d keys sent, %d saved", len(installer.keys), len(installer.saved))
	}
	entries := savedKeys(t, config)
	if len(entries) != 1 || entries[0].State != recoverykey.Active {
		t.Fatalf("saved keys after install = %+v", entries)
	}
	if strings.Contains(output, installer.keys["data"]) || len(installer.bundles) != 1 || bytes.Contains(installer.bundles[0], []byte(installer.keys["data"])) {
		t.Fatalf("the recovery key is in the output or the config bundle:\n%s", output)
	}
}

// Media that cannot encrypt must not be given the bundle, and the retried
// install must use the key already saved.
func TestInstallApplyKeepsItsRecoveryKeyAcrossAttempts(t *testing.T) {
	config := writeEncryptedClusterConfig(t)
	installer := &keyInstaller{t: t, config: config, noKeys: true}
	server := httptest.NewServer(installer)
	defer server.Close()

	output, err := installEncrypted(server.URL, config, "--no-wait")

	if err == nil || !strings.Contains(err.Error(), "boot installer media from the KatlOS release matching this katlctl") || len(installer.bundles) != 0 {
		t.Fatalf("install apply = %v with %d bundles sent: %s", err, len(installer.bundles), output)
	}
	first := savedKeys(t, config)
	if len(first) != 1 {
		t.Fatalf("saved keys = %d, want 1", len(first))
	}

	installer.noKeys = false
	if output, err := installEncrypted(server.URL, config, "--no-wait"); err != nil {
		t.Fatalf("install apply = %v: %s", err, output)
	}

	entries := savedKeys(t, config)
	if len(entries) != 1 || entries[0].State != recoverykey.Pending || installer.key != string(first[0].Key.Secret()) {
		t.Fatalf("saved keys = %+v, want the first key, still pending", entries)
	}
}

func TestInstallApplySendsNothingWhenTheKeyCannotBeKept(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, config string) string
		want  string
	}{
		{
			name: "key file cannot be written",
			setup: func(t *testing.T, config string) string {
				_, _, file, err := recoveryKeys(config)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(file, 0o700); err != nil {
					t.Fatal(err)
				}
				return config
			},
			want: "nothing was sent to the node",
		},
		{
			name: "config bundle",
			setup: func(t *testing.T, config string) string {
				// A trusted-network bundle installs without workstation
				// credentials, so only its missing key file stops it.
				data, err := os.ReadFile(config)
				if err != nil {
					t.Fatal(err)
				}
				data = bytes.Replace(data, []byte("managementAuthentication: mtls"), []byte("managementAuthentication: trusted-network"), 1)
				if err := os.WriteFile(config, data, 0o600); err != nil {
					t.Fatal(err)
				}
				archive, _, err := configbundle.BuildArchive(configbundle.BuildRequest{SourcePath: config})
				if err != nil {
					t.Fatal(err)
				}
				bundle := filepath.Join(filepath.Dir(config), "cluster.katlcfg")
				if err := os.WriteFile(bundle, archive, 0o600); err != nil {
					t.Fatal(err)
				}
				return bundle
			},
			want: "pass the ClusterConfig it was compiled from",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := writeEncryptedClusterConfig(t)
			var sent int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					sent++
				}
				_ = json.NewEncoder(w).Encode(installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, ""))
			}))
			defer server.Close()

			output, err := installEncrypted(server.URL, test.setup(t, config))

			if err == nil || !strings.Contains(err.Error(), test.want) || sent != 0 {
				t.Fatalf("install apply = %v after %d requests to the node: %s", err, sent, output)
			}
		})
	}
}

// Every command must find the one key file of a cluster, wherever the
// ClusterConfig keeps its management identity.
func TestRecoveryKeyFileLocation(t *testing.T) {
	for _, test := range []struct {
		name, authentication, identity string
		// want is relative to the directory of the ClusterConfig, or empty for
		// the directory of the default management identity.
		want string
	}{
		{name: "beside the named identity", authentication: "mtls", identity: "secrets/management.yaml", want: "secrets/recovery-keys.yaml"},
		{name: "beside the default identity", authentication: "mtls"},
		{name: "trusted network without an identity", authentication: "trusted-network", want: "recovery-keys.yaml"},
		{name: "trusted network with an identity", authentication: "trusted-network", identity: "secrets/management.yaml", want: "secrets/recovery-keys.yaml"},
	} {
		t.Run(test.name, func(t *testing.T) {
			workstationDir := t.TempDir()
			t.Setenv("KATLCTL_CONFIG", filepath.Join(workstationDir, "config.yaml"))
			t.Setenv("KATLCTL_CONFIG_DIR", "")
			source := strings.Replace(configBundleSource(), "managementAuthentication: mtls", "managementAuthentication: "+test.authentication, 1)
			if test.identity != "" {
				source = strings.Replace(source, "spec:\n", "spec:\n  managementIdentity: "+test.identity+"\n", 1)
			}
			config := filepath.Join(t.TempDir(), "cluster.yaml")
			if err := os.WriteFile(config, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}

			_, cluster, file, err := recoveryKeys(config)

			want := filepath.Join(workstationDir, "management", "recovery-keys.yaml")
			if test.want != "" {
				want = filepath.Join(filepath.Dir(config), test.want)
			}
			if err != nil || cluster != "lab" || file != want {
				t.Fatalf("recoveryKeys() = %s, %s, %v, want %s", cluster, file, err, want)
			}
		})
	}
}
