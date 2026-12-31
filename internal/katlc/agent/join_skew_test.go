package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/operation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func reportAPIServerVersion(version string) ToolRunner {
	return func(context.Context, []string, func(int)) ToolResult {
		return ToolResult{Stdout: []byte(`{"gitVersion":"` + version + `"}`)}
	}
}

func TestJoinRefusesKubeletTheControlPlaneDoesNotSupport(t *testing.T) {
	for _, test := range []struct {
		name, kind, server, want string
		accepted                 bool
	}{
		{name: "worker ahead", kind: "bootstrap-join-worker", server: "v1.34.3", want: "katlctl kubernetes upgrade"},
		{name: "control plane ahead", kind: "bootstrap-join-control-plane", server: "v1.34.3", want: "set spec.kubernetes.version to v1.34.3"},
		{name: "worker too old", kind: "bootstrap-join-worker", server: "v1.39.0", want: "set spec.kubernetes.version to v1.39.0"},
		{name: "same minor, older patch server", kind: "bootstrap-join-worker", server: "v1.35.0", accepted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer(t)
			role, material := "worker", validWorkerJoinMaterial()
			if test.kind == "bootstrap-join-control-plane" {
				role, material = "control-plane", validControlPlaneJoinMaterial()
			}
			server.seedBootstrapRuntime(t, role)
			if role == "control-plane" {
				writeStoredKubeadmConfig(t, server.Root, "default")
			}
			server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
			material.DiscoveryKubeconfig = []byte("discovery credentials\n")
			var asked string
			server.RunKubernetesStatus = func(ctx context.Context, argv []string, started func(int)) ToolResult {
				data, err := os.ReadFile(argv[2])
				if err != nil {
					t.Fatal(err)
				}
				asked = string(data)
				return reportAPIServerVersion(test.server)(ctx, argv, started)
			}
			req := submitRequest("join")
			req.OperationKind = test.kind
			req.Bootstrap.SystemRole = role
			req.Bootstrap.WorkerJoinMaterial = material

			_, err := server.SubmitOperation(context.Background(), req)
			if asked != "discovery credentials\n" {
				t.Fatalf("API server asked with %q, want the join's discovery credentials", asked)
			}
			if test.accepted {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("SubmitOperation = %v, want refusal naming %q", err, test.want)
			}
			assertNoOperation(t, server.Root)
		})
	}
}

func TestExternalWorkerJoinRefusesKubeletAheadOfControlPlane(t *testing.T) {
	server := newTestServer(t)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "external-test")
	req := externalWorkerRequest(t, server, executor)
	server.Dispatcher = executor
	server.RunKubernetesStatus = reportAPIServerVersion("v1.34.3")

	_, err := server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "upgrade the external control plane") {
		t.Fatalf("SubmitOperation = %v, want external refusal", err)
	}
	assertNoOperation(t, server.Root)
}

func assertNoOperation(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("refused join left %d operation entries", len(entries))
	}
}
