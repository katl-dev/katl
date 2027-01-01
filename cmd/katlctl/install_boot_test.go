package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/test/bufconn"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"

	"github.com/katl-dev/katl/internal/installer/handoff"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/katlc/transport"
	"github.com/katl-dev/katl/internal/managementidentity"
)

// serveRebootingInstaller serves one rebootingInstaller in memory and returns
// its URL.
func serveRebootingInstaller(t *testing.T, node, generation string) string {
	t.Helper()
	// localhost is exempt from any proxy the environment names.
	serveInstallersInMemory(t, map[string]http.Handler{"localhost:8080": rebootingInstaller(node, generation)})
	return "http://localhost:8080"
}

// rebootingInstaller is a waiting installer that requests its reboot, having
// installed generation, once it accepts a configuration.
func rebootingInstaller(node, generation string) http.Handler {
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
	return mux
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
		synctest.Test(t, func(t *testing.T) {
			sourcePath := writeClusterConfig(t)
			installer := serveRebootingInstaller(t, "cp-1", "gen-0")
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
			err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer, "--node", "cp-1", "--timeout", "5s"}, &stdout, &stderr)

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
	})

	t.Run("node never answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sourcePath := writeClusterConfig(t)
			installer := serveRebootingInstaller(t, "cp-1", "gen-0")
			installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
				return nil, errors.New("connection refused")
			})
			fastBootHealthPolls(t)

			var stdout, stderr bytes.Buffer
			err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer, "--node", "cp-1", "--output", "json", "--timeout", "1500ms"}, &stdout, &stderr)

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
	})

	t.Run("node reports a stale boot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sourcePath := writeClusterConfig(t)
			installer := serveRebootingInstaller(t, "cp-1", "gen-0")
			installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
				client := firstBootClient("gen-0")
				client.nodeStatus.AgentStartId = ""
				return client, nil
			})
			fastBootHealthPolls(t)

			err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer, "--node", "cp-1", "--timeout", "1500ms"}, io.Discard, io.Discard)

			if err == nil || !strings.Contains(err.Error(), "did not return healthy") {
				t.Fatalf("run() error = %v, want a stall for an agent with no start identity", err)
			}
		})
	})

	t.Run("no-wait does not look for the node", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sourcePath := writeClusterConfig(t)
			installer := serveRebootingInstaller(t, "cp-1", "gen-0")
			installKatlcDialPerEndpoint(t, func(endpoint string) (agentapi.KatlcAgentClient, error) {
				t.Errorf("dialled %s with --no-wait", endpoint)
				return nil, errors.New("unexpected dial")
			})

			err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer, "--node", "cp-1", "--no-wait"}, io.Discard, io.Discard)

			if err != nil {
				t.Fatalf("run() error = %v", err)
			}
		})
	})

	t.Run("missing installed generation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sourcePath := writeClusterConfig(t)
			installer := serveRebootingInstaller(t, "cp-1", "")
			installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
				return firstBootClient("gen-0"), nil
			})

			err := run(context.Background(), []string{"install", "apply", "--config", sourcePath, "--endpoint", installer, "--node", "cp-1", "--timeout", "5s"}, io.Discard, io.Discard)

			if err == nil || !strings.Contains(err.Error(), "did not report the installed generation") {
				t.Fatalf("run() error = %v", err)
			}
		})
	})
}

func TestInstallApplyBulkWaitsForEveryNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sourcePath := writeClusterConfig(t)
		source := strings.Replace(configBundleSource(), "      install:\n", "      kubernetes:\n        address: 192.0.2.11\n      install:\n", 1)
		source += "    - name: worker-1\n      management:\n        address: 10.0.0.12\n      kubernetes:\n        address: 192.0.2.12\n      install:\n        systemDisk:\n          byID: /dev/disk/by-id/worker-1\n"
		if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		serveInstallersInMemory(t, map[string]http.Handler{
			"10.0.0.11:8080": rebootingInstaller("cp-1", "gen-0"),
			"10.0.0.12:8080": rebootingInstaller("worker-1", "gen-0"),
		})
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
	})
}

// installFirstBootAgent answers every management endpoint as a healthy node
// on its first boot of generation.
func installFirstBootAgent(t *testing.T, generation string) {
	t.Helper()
	installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) { return firstBootClient(generation), nil })
}

// initCluster creates a default-mTLS cluster the way an operator does, with
// `config init` and `config bundle`. The management identity lands in the
// secrets file beside the configuration, and the bundle carries none.
type initCluster struct {
	sourcePath, bundlePath, secretsPath string
}

func newInitCluster(t *testing.T, dir string) initCluster {
	t.Helper()
	keyPath := filepath.Join(dir, "ssh.pub")
	if err := os.WriteFile(keyPath, []byte(uxTestSSHKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cluster := initCluster{
		sourcePath:  filepath.Join(dir, "cluster.yaml"),
		bundlePath:  filepath.Join(dir, "cluster.katlcfg"),
		secretsPath: filepath.Join(dir, defaultManagementSecrets),
	}
	steps := [][]string{
		{"config", "init", cluster.sourcePath, "--management-authentication", "mtls", "--name", "lab", "--ssh-authorized-key", keyPath, "--node", "cp-1=control-plane,192.0.2.1,/dev/disk/by-id/test"},
		{"config", "bundle", cluster.sourcePath, "--output", cluster.bundlePath},
	}
	for _, args := range steps {
		var stderr bytes.Buffer
		if err := run(context.Background(), args, io.Discard, &stderr); err != nil {
			t.Fatalf("katlctl %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
		}
	}
	return cluster
}

// freshWorkstation is the operator's machine before any node is enrolled: an
// empty saved-context file and a cluster made by config init.
func freshWorkstation(t *testing.T) initCluster {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KATLCTL_CONFIG", filepath.Join(dir, "context", "katlctl.yaml"))
	t.Setenv("KATLCTL_CONFIG_DIR", "")
	return newInitCluster(t, dir)
}

// mtlsAgent is a node's management server. It answers a dial only after a real
// mutual TLS handshake with the credentials that the dial resolved, so a
// credential from the wrong source, cluster or node name is refused as the
// node would refuse it.
type mtlsAgent struct {
	attempts   atomic.Int32
	handshakes atomic.Int32
}

// installMTLSAgent serves node with a server certificate issued from the
// management secrets at secretsPath, and answers like a healthy first boot.
// Dials go through the real credential resolution of dialKatlcAgentTCP.
func installMTLSAgent(t *testing.T, secretsPath, node string, client agentapi.KatlcAgentClient) *mtlsAgent {
	t.Helper()
	identity, _, err := managementidentity.Read(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := managementidentity.IssueNode(identity, node, time.Now().UTC(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverConfig, _, err := transport.ServerTLSConfigForNode(issued)
	if err != nil {
		t.Fatal(err)
	}
	// gRPC clients require the server to select h2.
	serverConfig.NextProtos = []string{"h2"}
	agent := &mtlsAgent{}
	previous := dialKatlcAgentWithTransport
	dialKatlcAgentWithTransport = func(ctx context.Context, _, _ string, creds credentials.TransportCredentials) (katlcAgentConnection, error) {
		agent.attempts.Add(1)
		// Buffered, because a TLS 1.3 server writes after the client has finished.
		listener := bufconn.Listen(32 << 10)
		defer listener.Close()
		serverDone := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				serverDone <- err
				return
			}
			server := tls.Server(conn, serverConfig)
			serverDone <- server.HandshakeContext(ctx)
			// The client closes first: unlike a socket, this link fails a
			// closing write to a peer that has already gone.
			_, _ = io.Copy(io.Discard, server)
			_ = conn.Close()
		}()
		raw, err := listener.DialContext(ctx)
		if err != nil {
			return katlcAgentConnection{}, err
		}
		// gRPC takes the authority from the credentials' server name, the node's name.
		secure, _, err := creds.ClientHandshake(ctx, creds.Info().ServerName, raw)
		if err != nil {
			_ = raw.Close()
			return katlcAgentConnection{}, err
		}
		// A TLS 1.3 client finishes before the server has checked its certificate.
		if err := <-serverDone; err != nil {
			_ = secure.Close()
			return katlcAgentConnection{}, err
		}
		agent.handshakes.Add(1)
		return katlcAgentConnection{Client: client, Close: secure.Close}, nil
	}
	t.Cleanup(func() { dialKatlcAgentWithTransport = previous })
	return agent
}

// A config bundle carries no workstation credentials by design, so a first
// install from one cannot check the node's boot. It must say so and what to do
// next, succeed because the install did, and never dial without credentials,
// which would ask the operator to import an identity they never lost.
func TestInstallApplyFromBundleWithoutSavedContextDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cluster := freshWorkstation(t)
		installer := serveRebootingInstaller(t, "cp-1", "gen-0")
		var dials atomic.Int32
		installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
			dials.Add(1)
			return nil, errors.New("dialled without credentials")
		})

		var stdout, stderr bytes.Buffer
		err := run(context.Background(), []string{"install", "apply", "--config", cluster.bundlePath, "--endpoint", installer, "--node", "cp-1", "--timeout", "5s"}, &stdout, &stderr)

		if err != nil {
			t.Fatalf("run() error = %v, stderr=%s", err, stderr.String())
		}
		output := stdout.String() + stderr.String()
		for _, want := range []string{"node cp-1 installed and rebooting into generation gen-0", "katlctl context save --config CLUSTER.yaml"} {
			if !strings.Contains(output, want) {
				t.Fatalf("output missing %q:\n%s", want, output)
			}
		}
		for _, refuse := range []string{"identity import", "waiting for it to come back", "node-down"} {
			if strings.Contains(output, refuse) {
				t.Fatalf("output contains %q:\n%s", refuse, output)
			}
		}
		if dials.Load() != 0 {
			t.Fatalf("dialled the node %d times without credentials", dials.Load())
		}
	})
}

// The source configuration names its own secrets file, so its first install
// waits for the node with exactly that identity. An implementation that dials
// with any other credentials, or accepts any server certificate, is refused by
// the node here as a real node would refuse it.
func TestInstallApplyFromSourceWaitsWithItsOwnIdentity(t *testing.T) {
	tests := []struct {
		name         string
		otherCluster bool
		node         string
		wantHealthy  bool
	}{
		{name: "node of this cluster", node: "cp-1", wantHealthy: true},
		{name: "node of another cluster", otherCluster: true, node: "cp-1"},
		{name: "another node of this cluster", node: "cp-2"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cluster := freshWorkstation(t)
				secretsPath := cluster.secretsPath
				if test.otherCluster {
					secretsPath = newInitCluster(t, t.TempDir()).secretsPath
				}
				installer := serveRebootingInstaller(t, "cp-1", "gen-0")
				// The production poll interval: virtual time makes it free, and a
				// shorter one would spend real CPU on refused handshakes.
				agent := installMTLSAgent(t, secretsPath, test.node, firstBootClient("gen-0"))

				var stderr bytes.Buffer
				err := run(context.Background(), []string{"install", "apply", "--config", cluster.sourcePath, "--endpoint", installer, "--node", "cp-1", "--timeout", "1500ms"}, io.Discard, &stderr)

				if test.wantHealthy {
					if err != nil || !strings.Contains(stderr.String(), "Node cp-1 is back and healthy on generation gen-0") || agent.handshakes.Load() == 0 {
						t.Fatalf("run() error = %v after %d handshakes, stderr=%s", err, agent.handshakes.Load(), stderr.String())
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), "install finished, but node cp-1 did not return healthy") {
					t.Fatalf("run() error = %v, want a stall for a node this identity does not match", err)
				}
				if agent.attempts.Load() == 0 || agent.handshakes.Load() != 0 {
					t.Fatalf("%d attempts and %d handshakes, want attempts that were all refused", agent.attempts.Load(), agent.handshakes.Load())
				}
			})
		})
	}
}

// Once the cluster's context is saved from its source configuration, a bundle
// reinstall gets its credentials from that saved context, because the bundle
// has none of its own and its identity sits beside the source.
func TestInstallApplyFromBundleWaitsWithSavedContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cluster := freshWorkstation(t)
		agent := installMTLSAgent(t, cluster.secretsPath, "cp-1", firstBootClient("gen-0"))
		if err := run(context.Background(), []string{"context", "save", "--config", cluster.sourcePath}, io.Discard, io.Discard); err != nil {
			t.Fatalf("context save: %v", err)
		}
		saved := agent.handshakes.Load()
		installer := serveRebootingInstaller(t, "cp-1", "gen-0")

		var stdout, stderr bytes.Buffer
		err := run(context.Background(), []string{"install", "apply", "--config", cluster.bundlePath, "--endpoint", installer, "--node", "cp-1", "--timeout", "5s"}, &stdout, &stderr)

		if err != nil || !strings.Contains(stderr.String(), "Node cp-1 is back and healthy on generation gen-0") || strings.Contains(stderr.String(), "context save") {
			t.Fatalf("run() error = %v, stdout=%s stderr=%s", err, stdout.String(), stderr.String())
		}
		if agent.handshakes.Load() == saved {
			t.Fatal("the wait did not complete a handshake with the saved credentials")
		}
	})
}

// Without the cluster's secrets the source configuration cannot reach its
// nodes at all, and the operator must be told which file to restore before the
// installer is touched.
func TestInstallApplyFromSourceWithoutSecretsNamesThem(t *testing.T) {
	cluster := freshWorkstation(t)
	if err := os.Remove(cluster.secretsPath); err != nil {
		t.Fatal(err)
	}
	installer := serveRebootingInstaller(t, "cp-1", "gen-0")
	var dials atomic.Int32
	installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
		dials.Add(1)
		return nil, errors.New("unexpected dial")
	})

	err := run(context.Background(), []string{"install", "apply", "--config", cluster.sourcePath, "--endpoint", installer, "--node", "cp-1", "--timeout", "1m"}, io.Discard, io.Discard)

	if err == nil || !strings.Contains(err.Error(), cluster.secretsPath) || dials.Load() != 0 {
		t.Fatalf("run() error = %v after %d dials, want the secrets path %s", err, dials.Load(), cluster.secretsPath)
	}
}

// The waits poll until a node answers, but only for errors that waiting can
// cure. A credential error is permanent, so retrying until the timeout hides
// the remedy that the error carries.
func TestNodeWaitsClassifyDialErrors(t *testing.T) {
	remedy := errors.New("no saved management access for endpoint 10.0.0.11:9443; run 'katlctl context save --config CLUSTER.yaml'")
	waits := map[string]func(context.Context) error{
		"boot health": func(ctx context.Context) error {
			target := bootWaitTarget{nodeName: "cp-1", endpoints: []string{"10.0.0.11:9443"}}
			_, _, err := waitNodeBootHealth(ctx, target, "", "gen-0", nodeRecoveryRequirement{}, "wait", io.Discard)
			return err
		},
		"kubernetes recovery": func(ctx context.Context) error {
			_, _, err := waitNodeKubernetesRecovery(ctx, "cp-1", "10.0.0.11:9443", nodeRecoveryRequirement{}, "wait", io.Discard)
			return err
		},
	}
	for name, wait := range waits {
		t.Run(name+"/credential error ends the wait", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dials atomic.Int32
				installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
					dials.Add(1)
					return nil, managementCredentialError{remedy}
				})
				fastBootHealthPolls(t)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				err := wait(ctx)

				if !errors.Is(err, remedy) || !strings.Contains(err.Error(), "cannot check node cp-1") || dials.Load() != 1 {
					t.Fatalf("error = %v after %d dials, want the remedy after one dial", err, dials.Load())
				}
			})
		})

		t.Run(name+"/transport error keeps waiting", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dials atomic.Int32
				installKatlcDialPerEndpoint(t, func(string) (agentapi.KatlcAgentClient, error) {
					dials.Add(1)
					return nil, errors.New("connection refused")
				})
				fastBootHealthPolls(t)
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				defer cancel()

				err := wait(ctx)

				if !errors.Is(err, context.DeadlineExceeded) || dials.Load() < 3 {
					t.Fatalf("error = %v after %d dials, want a timeout after repeated dials", err, dials.Load())
				}
			})
		})
	}
}

// A credential the transport rejects is permanent, so the wait must end on it
// at once. An implementation that returns the rejection as a plain error is
// polled again until the timeout.
func TestNodeWaitEndsOnRejectedCredentials(t *testing.T) {
	var dials atomic.Int32
	old := dialKatlcAgent
	t.Cleanup(func() { dialKatlcAgent = old })
	dialKatlcAgent = func(ctx context.Context, endpoint string) (katlcAgentConnection, error) {
		dials.Add(1)
		return dialKatlcAgentTCP(withManagementDial(ctx, "cp-1", &managementidentity.ClientCredentials{}), endpoint)
	}
	fastBootHealthPolls(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, _, err := waitNodeKubernetesRecovery(ctx, "cp-1", "10.0.0.11:9443", nodeRecoveryRequirement{}, "wait", io.Discard)

	if err == nil || !strings.Contains(err.Error(), "management credentials for node \"cp-1\"") || errors.Is(err, context.DeadlineExceeded) || dials.Load() != 1 {
		t.Fatalf("error = %v after %d dials, want the credential rejection after one dial", err, dials.Load())
	}
}
