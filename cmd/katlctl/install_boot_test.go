package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"

	"github.com/katl-dev/katl/internal/installer/handoff"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
)

// rebootingInstaller serves a waiting installer that requests its reboot,
// having installed generation, once it accepts a configuration.
func rebootingInstaller(t *testing.T, node, generation string) *httptest.Server {
	t.Helper()
	var accepted atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		status := installTestStatus(handoff.HandoffWaiting, installstatus.StateWaitingForConfig, "")
		if accepted.Load() {
			status = installTestStatus(handoff.HandoffAccepted, installstatus.StateRebootRequested, "Reboot")
			status.BundleAccepted = true
			status.SelectedNode = node
			status.InstallStatus.InstalledGeneration = generation
		}
		_ = json.NewEncoder(w).Encode(status)
	})
	mux.HandleFunc("POST /v1/config-bundle", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		accepted.Store(true)
		status := installTestStatus(handoff.HandoffAccepted, installstatus.StateRunning, "WaitForLocalConfig")
		status.BundleAccepted = true
		status.SelectedNode = node
		_ = json.NewEncoder(w).Encode(status)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// installKatlcDialPerEndpoint answers each management endpoint with the client
// dial returns for it, or an error when the node is down.
func installKatlcDialPerEndpoint(t *testing.T, dial func(endpoint string) (agentapi.KatlcAgentClient, error)) {
	t.Helper()
	previous := dialKatlcAgent
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		client, err := dial(endpoint)
		if err != nil {
			return katlcAgentConnection{}, err
		}
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	t.Cleanup(func() { dialKatlcAgent = previous })
}

func firstBootClient(generation string) *fakeKatlcAgentClient {
	client := healthyHostClient("machine-cp-1", "first-boot", generation)
	client.nodeStatus.InventoryNodeName = "cp-1"
	return client
}

func TestInstallApplyWaitsForFirstBoot(t *testing.T) {
	t.Run("node answers after reboot", func(t *testing.T) {
		sourcePath := writeClusterConfig(t)
		installer := rebootingInstaller(t, "cp-1", "gen-0")
		var downFor atomic.Int32
		downFor.Store(3)
		var endpoints []string
		installKatlcDialPerEndpoint(t, func(endpoint string) (agentapi.KatlcAgentClient, error) {
			endpoints = append(endpoints, endpoint)
			if downFor.Add(-1) >= 0 {
				return nil, errors.New("connection refused")
			}
			return firstBootClient("gen-0"), nil
		})
		fastBootHealthPolls(t)

		var stdout, stderr bytes.Buffer
		err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer.URL, "--node", "cp-1", "--timeout", "5s"}, &stdout, &stderr)

		if err != nil {
			t.Fatalf("run() error = %v, stderr=%s", err, stderr.String())
		}
		// The node was down when the installer reported, and the command still
		// returned success once it answered at the configuration's address.
		if !strings.Contains(stdout.String(), "waiting for it to come back") || !strings.Contains(stderr.String(), "Node cp-1 is back and healthy on generation gen-0") {
			t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if len(endpoints) == 0 || endpoints[0] != "10.0.0.11:9443" {
			t.Fatalf("management endpoints dialled = %v, want the configured 10.0.0.11:9443", endpoints)
		}
	})

	t.Run("node never answers", func(t *testing.T) {
		sourcePath := writeClusterConfig(t)
		installer := rebootingInstaller(t, "cp-1", "gen-0")
		installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
			return nil, errors.New("connection refused")
		})
		fastBootHealthPolls(t)

		var stdout, stderr bytes.Buffer
		err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer.URL, "--node", "cp-1", "--output", "json", "--timeout", "1500ms"}, &stdout, &stderr)

		// Reporting success here would send the operator on to bootstrap a node
		// that is not running.
		if err == nil {
			t.Fatalf("run() succeeded for a node that never came back; stderr=%s", stderr.String())
		}
		for _, want := range []string{"install finished, but node cp-1 did not return healthy on generation gen-0", "check its console", "katlctl node status cp-1 --config " + sourcePath} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want %q", err, want)
			}
		}
		// The installer's own report is still delivered.
		var report installHandoffReport
		if jsonErr := json.Unmarshal(stdout.Bytes(), &report); jsonErr != nil || report.Handoff.InstallStatus.State != installstatus.StateRebootRequested {
			t.Fatalf("stdout = %q, decode error = %v", stdout.String(), jsonErr)
		}
	})

	t.Run("node reports a stale boot", func(t *testing.T) {
		sourcePath := writeClusterConfig(t)
		installer := rebootingInstaller(t, "cp-1", "gen-0")
		installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
			client := firstBootClient("gen-0")
			client.nodeStatus.AgentStartId = ""
			return client, nil
		})
		fastBootHealthPolls(t)

		err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer.URL, "--node", "cp-1", "--timeout", "1500ms"}, io.Discard, io.Discard)

		if err == nil || !strings.Contains(err.Error(), "did not return healthy") {
			t.Fatalf("run() error = %v, want a stall for an agent with no start identity", err)
		}
	})

	t.Run("no-wait does not look for the node", func(t *testing.T) {
		sourcePath := writeClusterConfig(t)
		installer := rebootingInstaller(t, "cp-1", "gen-0")
		installKatlcDialPerEndpoint(t, func(endpoint string) (agentapi.KatlcAgentClient, error) {
			t.Errorf("dialled %s with --no-wait", endpoint)
			return nil, errors.New("unexpected dial")
		})

		err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer.URL, "--node", "cp-1", "--no-wait"}, io.Discard, io.Discard)

		if err != nil {
			t.Fatalf("run() error = %v", err)
		}
	})

	t.Run("missing installed generation", func(t *testing.T) {
		sourcePath := writeClusterConfig(t)
		installer := rebootingInstaller(t, "cp-1", "")
		installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
			return firstBootClient("gen-0"), nil
		})

		err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer.URL, "--node", "cp-1", "--timeout", "5s"}, io.Discard, io.Discard)

		if err == nil || !strings.Contains(err.Error(), "did not report the installed generation") {
			t.Fatalf("run() error = %v", err)
		}
	})
}

func TestInstallApplyBulkWaitsForEveryNode(t *testing.T) {
	sourcePath := writeClusterConfig(t)
	source := strings.Replace(configBundleSource(), "      install:\n", "      kubernetes:\n        address: 192.0.2.11\n      install:\n", 1)
	source += "    - name: worker-1\n      management:\n        address: 10.0.0.12\n      kubernetes:\n        address: 192.0.2.12\n      install:\n        systemDisk:\n          byID: /dev/disk/by-id/worker-1\n"
	if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	cp := rebootingInstaller(t, "cp-1", "gen-0")
	worker := rebootingInstaller(t, "worker-1", "gen-0")
	routeInstallers(t, map[string]string{"10.0.0.11:8080": cp.Listener.Addr().String(), "10.0.0.12:8080": worker.Listener.Addr().String()})
	var cpAsked atomic.Bool
	installKatlcDialPerEndpoint(t, func(endpoint string) (agentapi.KatlcAgentClient, error) {
		if endpoint == "10.0.0.11:9443" {
			cpAsked.Store(true)
			return firstBootClient("gen-0"), nil
		}
		return nil, errors.New("connection refused")
	})
	fastBootHealthPolls(t)

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--output", "json", "--timeout", "1500ms"}, &stdout, &stderr)

	// One stalled node must not stop the others from being waited on and
	// reported, and must still fail the command.
	if err == nil || !strings.Contains(err.Error(), "node worker-1: install finished, but node worker-1 did not return healthy") || strings.Contains(err.Error(), "node cp-1") {
		t.Fatalf("run() error = %v, want only worker-1 reported as stalled", err)
	}
	if !cpAsked.Load() || !strings.Contains(stderr.String(), "Node cp-1 is back and healthy") {
		t.Fatalf("cp-1 was not waited for; stderr=%s", stderr.String())
	}
	var reports []installHandoffReport
	if jsonErr := json.Unmarshal(stdout.Bytes(), &reports); jsonErr != nil || len(reports) != 2 {
		t.Fatalf("stdout = %q, decode error = %v", stdout.String(), jsonErr)
	}
}

// installFirstBootAgent answers every management endpoint as a healthy node
// on its first boot of generation.
func installFirstBootAgent(t *testing.T, generation string) {
	t.Helper()
	installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) { return firstBootClient(generation), nil })
}
