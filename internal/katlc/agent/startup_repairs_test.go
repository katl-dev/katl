package agent

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/nodeidentity"
)

// An agent that never calls the repairs, or calls them after it is ready,
// still reports a 0644 file when it says it is ready.
func TestServeRepairsKubeadmInputBeforeReady(t *testing.T) {
	root := t.TempDir()
	identity, err := managementidentity.Generate(managementidentity.GenerateOptions{ClusterName: "test", Now: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := managementidentity.EnsureNode(&identity, "node-a", time.Now().UTC(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeidentity.WriteManagementIdentity(root, "node-a", managementidentity.NodeCredentials{
		CACertificate: node.CACertificate, ServerCertificate: node.ServerCertificate, ServerPrivateKey: node.ServerPrivateKey,
	}); err != nil {
		t.Fatal(err)
	}
	stored := filepath.Join(root, "var/lib/katl/cluster/kubeadm/control-plane/config.yaml")
	if err := os.MkdirAll(filepath.Dir(stored), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, []byte("token: abcdef.0123456789abcdef\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stored, 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var modeAtReady os.FileMode
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, ServeConfig{Root: root, Listen: "tcp://127.0.0.1:0", Dispatcher: &shutdownTestDispatcher{called: make(chan struct{})}}, func(net.Addr) error {
			if info, err := os.Stat(stored); err == nil {
				modeAtReady = info.Mode().Perm()
			}
			close(ready)
			return nil
		})
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serve() ended before ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("agent never became ready")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("serve() error = %v", err)
	}
	if modeAtReady != 0o600 {
		t.Fatalf("stored kubeadm input mode when ready = %04o, want 0600", modeAtReady)
	}
}

// A runner that stops at the first failure leaves later repairs undone.
func TestStartupRepairsContinueAfterFailure(t *testing.T) {
	var ran []string
	repair := func(name string, err error) startupRepair {
		return startupRepair{name, func(string) error { ran = append(ran, name); return err }}
	}
	previous := startupRepairs
	t.Cleanup(func() { startupRepairs = previous })
	startupRepairs = []startupRepair{repair("first", errors.New("broken")), repair("second", nil)}

	runStartupRepairs(t.TempDir())

	if len(ran) != 2 || ran[0] != "first" || ran[1] != "second" {
		t.Fatalf("repairs run = %v, want first then second", ran)
	}
}

// An agent whose registry lacks the manifest repair leaves credentials stored
// by earlier versions on disk although the repair itself works.
func TestStartupRepairsRemoveManagementCredentialsFromManifests(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "var/lib/katl/install/manifest.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `{"node":{"identity":{"hostname":"cp-1","management":{"serverPrivateKey":"SECRETKEYBODY"}}}}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	runStartupRepairs(root)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "SECRETKEYBODY") || strings.Contains(string(data), "management") {
		t.Fatalf("registered repairs left the management block:\n%s", data)
	}
}
