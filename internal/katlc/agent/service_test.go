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

	"github.com/katl-dev/katl/internal/nodeidentity"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/managementidentity"
)

type shutdownTestDispatcher struct {
	called chan struct{}
}

func (d *shutdownTestDispatcher) Dispatch(context.Context, operation.OperationRecord) error {
	return nil
}

func (d *shutdownTestDispatcher) Shutdown(context.Context) error {
	close(d.called)
	return nil
}

func TestServeShutsDownDispatcher(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dispatcher := &shutdownTestDispatcher{called: make(chan struct{})}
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
	err = Serve(ctx, ServeConfig{
		Root:       root,
		Listen:     "tcp://127.0.0.1:0",
		Dispatcher: dispatcher,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve() error = %v, want context cancellation", err)
	}
	select {
	case <-dispatcher.called:
	default:
		t.Fatal("Serve did not shut down its dispatcher")
	}
}

func TestParseListenAcceptsTCPOnly(t *testing.T) {
	network, address, err := parseListen("tcp://0.0.0.0:9443")
	if err != nil {
		t.Fatal(err)
	}
	if network != "tcp" || address != "0.0.0.0:9443" {
		t.Fatalf("parseListen = %q %q, want tcp 0.0.0.0:9443", network, address)
	}

	for _, value := range []string{"unix:///run/katlc.sock", "localhost:9443", "tcp://"} {
		t.Run(value, func(t *testing.T) {
			if _, _, err := parseListen(value); err == nil {
				t.Fatalf("parseListen(%q) succeeded, want error", value)
			}
		})
	}
}

func TestServeNotifiesReadyOnceListening(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "notify")
	notify, err := net.ListenPacket("unixgram", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer notify.Close()
	t.Setenv("NOTIFY_SOCKET", socketPath)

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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bound := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, ServeConfig{Root: root, Listen: "tcp://127.0.0.1:0", Dispatcher: &shutdownTestDispatcher{called: make(chan struct{})}}, func(address net.Addr) error {
			bound <- address.String()
			return notifyReady()
		})
	}()

	if err := notify.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _, err := notify.ReadFrom(buf)
	if err != nil {
		t.Fatalf("no readiness message: %v", err)
	}
	if got := string(buf[:n]); got != "READY=1" {
		t.Fatalf("notification = %q, want READY=1", got)
	}

	// The endpoint must already accept connections when readiness is reported.
	conn, err := net.DialTimeout("tcp", <-bound, time.Second)
	if err != nil {
		t.Fatalf("endpoint refused after READY=1: %v", err)
	}
	conn.Close()

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve() error = %v, want context cancellation", err)
	}
}

// Rejects a repair that runs after the listener is ready, which would leave the
// credentials readable while the agent already serves.
func TestServeRepairsPersistedManifestsBeforeReady(t *testing.T) {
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
	path := filepath.Join(root, "var/lib/katl/generations/1/manifest.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `{"node":{"identity":{"hostname":"cp-1","management":{"serverPrivateKey":"SECRETKEYBODY"}}}}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	atReady := make(chan []byte, 1)
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, ServeConfig{Root: root, Listen: "tcp://127.0.0.1:0", Dispatcher: &shutdownTestDispatcher{called: make(chan struct{})}}, func(net.Addr) error {
			data, _ := os.ReadFile(path)
			atReady <- data
			return nil
		})
	}()

	data := <-atReady
	cancel()
	<-done
	if strings.Contains(string(data), "SECRETKEYBODY") || strings.Contains(string(data), "management") {
		t.Fatalf("manifest was not repaired before the agent became ready:\n%s", data)
	}
	if !strings.Contains(string(data), "cp-1") {
		t.Fatalf("repair dropped unrelated fields:\n%s", data)
	}
}
