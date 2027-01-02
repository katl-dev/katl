package agent

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/bootstrapplan"
	"github.com/katl-dev/katl/internal/installer/operation"
)

const joinHostsFile = "127.0.0.1 localhost\n"

// joinHost models the host state a join changes, including what Linux refuses:
// a second route to the same prefix and an unmount of something not mounted.
type joinHost struct {
	t      *testing.T
	root   string
	mounts []string          // /etc/hosts contents below each mount
	routes map[string]string // prefix to routing protocol
	tables map[string]bool
}

func newJoinHost(t *testing.T, root string) *joinHost {
	t.Helper()
	writeTestFile(t, filepath.Join(root, "etc/hosts"), joinHostsFile)
	return &joinHost{t: t, root: root, routes: map[string]string{"10.41.0.0/24": "bird"}, tables: map[string]bool{}}
}

func (h *joinHost) run(_ context.Context, argv []string, _ func(int)) ToolResult {
	hosts := filepath.Join(h.root, "etc/hosts")
	fail := func(message string) ToolResult { return ToolResult{ExitStatus: 1, Stderr: []byte(message)} }
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			h.t.Fatal(err)
		}
		return string(data)
	}
	switch args := argv[1:]; {
	case argv[0] == directAPIMount:
		h.mounts = append(h.mounts, read(hosts))
		writeTestFile(h.t, hosts, read(args[1]))
	case argv[0] == directAPIUnmount:
		if len(h.mounts) == 0 {
			return fail("not mounted")
		}
		writeTestFile(h.t, hosts, h.mounts[len(h.mounts)-1])
		h.mounts = h.mounts[:len(h.mounts)-1]
	case argv[0] == directAPINFT && args[0] == "destroy":
		delete(h.tables, args[3])
	case argv[0] == directAPINFT && args[0] == "add" && args[1] == "table":
		h.tables[args[3]] = true
	case argv[0] == managedEndpointIP && args[0] == "-json":
		return ToolResult{Stdout: []byte(`[{"dst":"192.0.2.11","dev":"enp1s0"}]`)}
	case argv[0] == managedEndpointIP && args[0] == "route" && args[1] == "add":
		if _, ok := h.routes[args[2]]; ok {
			return fail("RTNETLINK answers: File exists")
		}
		h.routes[args[2]] = ""
		if i := slices.Index(args, "proto"); i >= 0 {
			h.routes[args[2]] = args[i+1]
		}
	case argv[0] == managedEndpointIP && args[0] == "route" && args[1] == "del":
		if _, ok := h.routes[args[2]]; !ok {
			return fail("RTNETLINK answers: No such process")
		}
		delete(h.routes, args[2])
	case argv[0] == managedEndpointIP && args[1] == "route" && args[2] == "flush":
		maps.DeleteFunc(h.routes, func(prefix, protocol string) bool {
			return protocol == args[4] && strings.Contains(prefix, ":") == (args[0] == "-6")
		})
	}
	return ToolResult{}
}

func (h *joinHost) assertUnchanged() {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.root, "etc/hosts"))
	if err != nil {
		h.t.Fatal(err)
	}
	if string(data) != joinHostsFile || len(h.mounts) != 0 || len(h.tables) != 0 || !maps.Equal(h.routes, map[string]string{"10.41.0.0/24": "bird"}) {
		h.t.Fatalf("host still changed: hosts = %q, mounts = %d, tables = %v, routes = %v", data, len(h.mounts), h.tables, h.routes)
	}
}

// joinPaths installs each join's network changes as the executor does, and
// returns what the executor runs after kubeadm.
var joinPaths = []struct {
	name    string
	install func(t *testing.T, host *joinHost) (func() error, error)
}{
	{"direct", func(t *testing.T, host *joinHost) (func() error, error) {
		discovery := writeDirectJoinDiscovery(t, host.root, "https://192.0.2.11:6443")
		path, err := installDirectControlPlaneJoinPath(t.Context(), host.root, "api.katl.test:7443", discovery, host.run)
		return func() error { return path.cleanup(t.Context(), host.root, host.run) }, err
	}},
	{"managed endpoint", func(t *testing.T, host *joinHost) (func() error, error) {
		writeManagedEndpointTestConfig(t, host.root)
		discovery := writeDirectJoinDiscovery(t, host.root, "https://192.0.2.11:6443")
		route, err := pinManagedEndpointForJoin(t.Context(), host.root, discovery, host.run)
		return func() error { return removeManagedJoinRoute(t.Context(), route, host.run) }, err
	}},
}

func TestStartupRemovesJoinNetworkOfStoppedAgent(t *testing.T) {
	for _, tc := range joinPaths {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t)
			host := newJoinHost(t, server.Root)
			const id = "interrupted-join"
			if _, err := server.Store.Create(operation.OperationRecord{OperationID: id, OperationKind: bootstrapplan.OperationKindJoinControlPlane, RequestDigest: strings.Repeat("a", 64), Scope: "node", ResourceLocks: []string{"node"}, BootstrapRequest: &operation.BootstrapRequest{InventoryNodeName: "cp-2", SystemRole: "control-plane", KubernetesPayloadVersion: "v1.36.1", BootstrapProfileRef: "default"}}, "accepted", server.Now()); err != nil {
				t.Fatal(err)
			}
			if err := server.Store.Begin(id); err != nil {
				t.Fatal(err)
			}
			// The agent stops here, before it can remove what it installed.
			if _, err := tc.install(t, host); err != nil {
				t.Fatal(err)
			}
			executor := newExecutorFor(server.BootMover, server.Root, server.Store, "restarted")
			executor.RunEndpointLifecycle = host.run

			if !server.recoverStartup(t.Context(), executor, []string{id}) {
				t.Fatal("startup recovery did not settle")
			}

			host.assertUnchanged()
		})
	}
}

func TestJoinReplacesLeftoverJoinNetwork(t *testing.T) {
	for _, tc := range joinPaths {
		t.Run(tc.name, func(t *testing.T) {
			host := newJoinHost(t, t.TempDir())
			if _, err := tc.install(t, host); err != nil {
				t.Fatal(err)
			}

			cleanup, err := tc.install(t, host)
			if err != nil {
				t.Fatal(err)
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}

			host.assertUnchanged()
		})
	}
}
