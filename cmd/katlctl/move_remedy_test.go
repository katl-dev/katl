package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// moveWorld is a trusted-network cluster whose nodes answer only at the
// addresses in answers, so a command that dials an address the node has not
// been given fails as it would on a real network.
type moveWorld struct {
	configPath string
	// answers maps "host:port" to the agent that answers there.
	answers map[string]*fakeKatlcAgentClient
	joined  []string
	// joinedAt maps a joined node to the Kubernetes host the join planned for it.
	joinedAt map[string]string
	kubectl  *fakeKubectlRunner
}

type moveNode struct {
	name         string
	controlPlane bool
	old, moved   string
	pinned       bool
	// pin is a kubernetes.address other than old.
	pin string
}

func moveAgent(node moveNode) *fakeKatlcAgentClient {
	client := healthyHostClient("machine-"+node.name, "agent-1", "generation-1")
	client.nodeStatus.InventoryNodeName = node.name
	client.nodeStatus.EnrollmentId = "enrollment-" + node.name
	client.nodeStatus.ApiVersion = operation.APIVersion
	client.nodeStatus.SupportedOperationKinds = []string{wipeClusterOperationKind}
	role := "worker"
	if node.controlPlane {
		role = "control-plane"
	}
	client.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "ready", Role: role, NodeName: node.name, KubeletActive: true, NodeReady: true, ControlPlaneComponentsReady: node.controlPlane}
	client.submitAccepted = &agentapi.OperationAccepted{
		OperationId:   "wipe-" + node.name,
		OperationKind: wipeClusterOperationKind,
		RequestDigest: strings.Repeat("a", 64),
		InitialStatus: &agentapi.OperationStatus{Phase: "completed", Terminal: true, Result: "succeeded"},
	}
	return client
}

// newMoveWorld writes a cluster.yaml whose management.address of every node
// with a moved address already names it, while the node still answers at its
// old address.
func newMoveWorld(t *testing.T, nodes []moveNode, derivedEndpoint bool) *moveWorld {
	t.Helper()
	t.Setenv("KATLCTL_CONFIG", filepath.Join(t.TempDir(), "katlctl.yaml"))
	t.Setenv("KATLCTL_CONFIG_DIR", "")
	source := strings.Replace(configBundleSource(), "managementAuthentication: mtls", "managementAuthentication: trusted-network", 1)
	if derivedEndpoint {
		source = strings.Replace(source, "  controlPlaneEndpoint:\n    host: api.katl.test\n    port: 6443\n", "", 1)
	}
	// configBundleSource ends with its own cp-1 entry.
	source = strings.TrimSuffix(source, "    - name: cp-1\n      controlPlane: true\n      management:\n        address: 10.0.0.11\n      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-cp-root\n")
	world := &moveWorld{answers: map[string]*fakeKatlcAgentClient{}, joinedAt: map[string]string{}, kubectl: &fakeKubectlRunner{}}
	for _, node := range nodes {
		address := node.old
		if node.moved != "" {
			address = node.moved
		}
		pin := node.pin
		if node.pinned {
			pin = node.old
		}
		if pin != "" {
			pin = "      kubernetes:\n        address: " + pin + "\n"
		}
		source += fmt.Sprintf("    - name: %s\n      controlPlane: %t\n      management:\n        address: %s\n      install:\n        systemDisk:\n          byID: /dev/disk/by-id/ata-%s-root\n%s", node.name, node.controlPlane, address, node.name, pin)
		agent := moveAgent(node)
		if node.controlPlane {
			agent.etcdStatus = healthyThreeMemberEtcdStatus()
		}
		world.answers[node.old+":9443"] = agent
	}
	world.configPath = filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(world.configPath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}

	oldDial, oldConnector, oldKubectl, oldJoin := dialKatlcAgent, newWipeClusterConnector, operatorKubectlRunner, runAgentNodeJoin
	t.Cleanup(func() {
		dialKatlcAgent, newWipeClusterConnector, operatorKubectlRunner, runAgentNodeJoin = oldDial, oldConnector, oldKubectl, oldJoin
	})
	dialKatlcAgent = func(_ context.Context, endpoint string) (katlcAgentConnection, error) {
		client, ok := world.answers[endpoint]
		if !ok {
			return katlcAgentConnection{}, fmt.Errorf("no route to host %s", endpoint)
		}
		return katlcAgentConnection{Client: client, Close: func() error { return nil }}, nil
	}
	newWipeClusterConnector = func() cluster.AgentConnector { return world }
	operatorKubectlRunner = world.kubectl
	runAgentNodeJoin = func(_ context.Context, request cluster.Request, node string, _ cluster.AgentBootstrapDependencies) (cluster.Result, error) {
		world.joined = append(world.joined, node)
		// The join reaches the node at the address cluster.yaml gives it and
		// leaves it joined, healthy and committed.
		for _, planned := range request.Inventory.Nodes {
			if planned.Name != node {
				continue
			}
			world.joinedAt[node] = planned.KubernetesHost().String()
			agent := world.answers[planned.ManagementEndpoint().String()]
			if agent == nil {
				return cluster.Result{}, fmt.Errorf("no route to host %s", planned.ManagementEndpoint())
			}
			agent.nodeStatus.CurrentGenerationId = "bootstrap-join-example-candidate"
			agent.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "ready", Role: string(planned.SystemRole), NodeName: node, KubeletActive: true, ControlPlaneComponentsReady: true, NodeReady: true}
			agent.generation.GenerationId = agent.nodeStatus.CurrentGenerationId
		}
		return cluster.Result{}, nil
	}
	return world
}

func (w *moveWorld) Connect(ctx context.Context, node inventory.PlannedNode) (cluster.AgentConnection, error) {
	endpoint := node.ManagementEndpoint().String()
	conn, err := dialKatlcAgent(ctx, endpoint)
	if err != nil {
		return cluster.AgentConnection{}, err
	}
	return cluster.AgentConnection{Endpoint: endpoint, Client: conn.Client, Close: conn.Close}, nil
}

func (w *moveWorld) agent(host string) *fakeKatlcAgentClient { return w.answers[host+":9443"] }

// applyEdit performs an edit step of a remedy on cluster.yaml.
func (w *moveWorld) applyEdit(t *testing.T, edit addressEdit) {
	t.Helper()
	parent := "      management:"
	if edit.field == editKubernetesAddress {
		parent = "      kubernetes:"
	}
	data, err := os.ReadFile(w.configPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	in := false
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "    - name: "):
			in = line == "    - name: "+edit.node
		case in && strings.HasPrefix(line, "        address: ") && lines[i-1] == parent:
			lines[i] = "        address: " + edit.address.Host.String()
		}
	}
	if err := os.WriteFile(w.configPath, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

// reinstall replaces the node that answered at old with a fresh installation
// at new, as the installer does.
func (w *moveWorld) reinstall(old, new string, node moveNode) {
	delete(w.answers, old+":9443")
	agent := moveAgent(node)
	agent.nodeStatus.MachineId, agent.nodeStatus.EnrollmentId = "machine-new-"+node.name, "enrollment-new-"+node.name
	agent.nodeStatus.CurrentGenerationId = "0"
	agent.nodeStatus.Kubernetes = &agentapi.KubernetesStatus{State: "not-configured"}
	agent.generation.GenerationId = "0"
	w.answers[new+":9443"] = agent
}

// resolves reports whether argv names a katlctl command and only flags it has.
func resolves(t *testing.T, argv []string) {
	t.Helper()
	root := newKatlctlCommand(context.Background(), io.Discard, io.Discard)
	command, _, err := root.Find(argv)
	if err != nil || !command.Runnable() {
		t.Errorf("katlctl %s is not a command: %v", strings.Join(argv, " "), err)
		return
	}
	if err := command.ParseFlags(argv); err != nil {
		t.Errorf("katlctl %s: %v", strings.Join(argv, " "), err)
	}
}

func argAfter(argv []string, flag string) string {
	if i := slices.Index(argv, flag); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}

func wipeSubmitted(client *fakeKatlcAgentClient) bool {
	return slices.ContainsFunc(client.submitRequests, func(request *agentapi.SubmitOperationRequest) bool {
		return request.GetDestructiveReset() != nil
	}) || client.submitRequest.GetDestructiveReset() != nil
}

// TestMoveRefusalRemediesSucceed drives each move refusal from a cluster.yaml
// that already names the new address, then runs the remedy the refusal
// printed. A step that the commands refuse fails the test, whatever the text
// said.
func TestMoveRefusalRemediesSucceed(t *testing.T) {
	cp1 := moveNode{name: "cp-1", controlPlane: true, old: "10.0.0.11", moved: "10.0.0.21"}
	t.Run("single control plane", func(t *testing.T) {
		world := newMoveWorld(t, []moveNode{cp1, {name: "worker-1", old: "10.0.0.31"}}, true)
		refusal := refuseMove(t, world, "cp-1", "10.0.0.11")

		r := refusal.remedy
		for _, step := range r.commands() {
			if len(step) > 1 && (step[0] == "node" && (step[1] == "wipe" || step[1] == "join")) {
				t.Errorf("remedy for the only control plane uses katlctl %s, which refuses it", strings.Join(step[:2], " "))
			}
		}
		if len(r.commands()) == 0 || !slices.Contains(r.commands()[0], "cluster") || !slices.Contains(r.commands()[0], "--all") {
			t.Fatalf("remedy commands = %v, want a whole-cluster wipe first", r.commands())
		}
		facts := r.String()
		for _, want := range []string{"worker-1", "controlPlaneEndpoint"} {
			if !strings.Contains(facts, want) {
				t.Errorf("remedy does not mention %q:\n%s", want, facts)
			}
		}

		for _, step := range r.steps {
			switch {
			case step.edit != nil:
				world.applyEdit(t, *step.edit)
			case argAfter(step.argv, "--config") != "" && step.argv[0] == "cluster" && step.argv[1] == "wipe":
				run0(t, step.argv, world)
			default:
				resolves(t, step.argv)
			}
		}
		if !wipeSubmitted(world.agent("10.0.0.11")) || !wipeSubmitted(world.agent("10.0.0.31")) {
			t.Error("the remedy did not reset the control plane and the worker")
		}
	})

	t.Run("multi control plane", func(t *testing.T) {
		cp3 := moveNode{name: "cp-3", controlPlane: true, old: "10.0.0.13", moved: "10.0.0.23"}
		world := newMoveWorld(t, []moveNode{{name: "cp-1", controlPlane: true, old: "10.0.0.11"}, {name: "cp-2", controlPlane: true, old: "10.0.0.12"}, cp3}, false)
		world.agent("10.0.0.13").nodeStatus.ApiProxy = &agentapi.APIProxyStatus{State: "ready", Backends: []*agentapi.APIProxyBackendStatus{{Name: "cp-3", Address: "10.0.0.13:6443", Local: true}}}
		refusal := refuseMove(t, world, "cp-3", "10.0.0.13")
		replaceNodeRemedy(t, world, refusal.remedy, cp3, "10.0.0.13", "10.0.0.23")
		if request := world.agent("10.0.0.11").submitRequest; request.GetEtcdMemberRemove().GetTargetNodeName() != "cp-3" {
			t.Errorf("etcd coordinator request = %+v, want removal of cp-3", request)
		}
	})

	t.Run("pinned control plane", func(t *testing.T) {
		pinned := moveNode{name: "cp-3", controlPlane: true, old: "10.0.0.13", moved: "10.0.0.23", pinned: true}
		world := newMoveWorld(t, []moveNode{{name: "cp-1", controlPlane: true, old: "10.0.0.11"}, {name: "cp-2", controlPlane: true, old: "10.0.0.12"}, pinned}, false)
		world.agent("10.0.0.13").nodeStatus.ApiProxy = &agentapi.APIProxyStatus{State: "ready", Backends: []*agentapi.APIProxyBackendStatus{{Name: "cp-3", Address: "10.0.0.13:6443", Local: true}}}
		refusal := refuseMove(t, world, "cp-3", "10.0.0.13")
		replaceNodeRemedy(t, world, refusal.remedy, pinned, "10.0.0.13", "10.0.0.23")
	})

	t.Run("pinned worker", func(t *testing.T) {
		pinned := moveNode{name: "worker-1", old: "10.0.0.31", moved: "10.0.0.41", pinned: true}
		world := newMoveWorld(t, []moveNode{{name: "cp-1", controlPlane: true, old: "10.0.0.11"}, pinned}, false)
		refusal := refuseMove(t, world, "worker-1", "10.0.0.31")
		replaceNodeRemedy(t, world, refusal.remedy, pinned, "10.0.0.31", "10.0.0.41")
		if len(world.kubectl.calls) == 0 {
			t.Error("the worker's Kubernetes Node was not removed")
		}
	})
}

// refuseMove runs cluster apply --endpoint for node and returns its refusal.
func refuseMove(t *testing.T, world *moveWorld, node, answersAt string) *refusalError {
	t.Helper()
	err := run(t.Context(), []string{"cluster", "apply", "--config", world.configPath, "--node", node, "--endpoint", answersAt}, io.Discard, io.Discard)
	var refusal *refusalError
	if !errors.As(err, &refusal) {
		t.Fatalf("apply error = %v, want a move refusal", err)
	}
	return refusal
}

// replaceNodeRemedy runs the remedy that replaces one node and joins it back.
func replaceNodeRemedy(t *testing.T, world *moveWorld, r remedy, node moveNode, old, new string) {
	t.Helper()
	commands := r.commands()
	if len(commands) != 4 || commands[0][1] != "wipe" || commands[2][0] != "install" || commands[3][1] != "join" {
		t.Fatalf("remedy commands = %v, want wipe plan, wipe, install, join", commands)
	}
	for _, argv := range commands {
		if argv[1] == "wipe" && argAfter(argv, "--endpoint") != old {
			t.Errorf("wipe is not told where %s answers: %v", node.name, argv)
		}
	}

	// The same wipe without --endpoint reaches only the edited address.
	withoutEndpoint := slices.DeleteFunc(slices.Clone(commands[0]), func(arg string) bool { return arg == "--endpoint" || arg == old })
	if err := run(t.Context(), withoutEndpoint, io.Discard, io.Discard); err == nil {
		t.Fatal("wipe without --endpoint reached the node at its edited address; the world does not model the refusal")
	}

	for _, step := range r.steps {
		switch {
		case step.edit != nil:
			world.applyEdit(t, *step.edit)
		case step.argv[0] == "install":
			resolves(t, step.argv)
			world.reinstall(old, new, node)
		default:
			run0(t, step.argv, world)
		}
	}
	if world.agent(new) == nil {
		t.Error("the reinstalled node was not joined at its new address")
	}
	if !slices.Contains(world.joined, node.name) {
		t.Errorf("joined = %v, want %s", world.joined, node.name)
	}
	if node.pinned && world.joinedAt[node.name] != new {
		t.Errorf("%s joined with Kubernetes address %q, want %s", node.name, world.joinedAt[node.name], new)
	}
}

// run0 runs argv, which must be accepted.
func run0(t *testing.T, argv []string, world *moveWorld) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), argv, &stdout, &stderr); err != nil {
		t.Errorf("katlctl %s: %v\n%s", strings.Join(argv, " "), err, stderr.String())
	}
}

// TestNodeWipeEndpointIsChecked covers the owner of --endpoint for node wipe:
// the node must answer as itself there.
func TestNodeWipeEndpointIsChecked(t *testing.T) {
	cp1 := moveNode{name: "cp-1", controlPlane: true, old: "10.0.0.11"}
	worker := moveNode{name: "worker-1", old: "10.0.0.31", moved: "10.0.0.41"}
	world := newMoveWorld(t, []moveNode{cp1, worker}, false)
	for name, args := range map[string][]string{
		"another node answers": {"--endpoint", "10.0.0.11"},
		"nothing answers":      {"--endpoint", "10.0.0.99"},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t.Context(), append([]string{"node", "wipe", "worker-1", "--config", world.configPath, "--plan"}, args...), io.Discard, io.Discard)
			if err == nil {
				t.Fatal("wipe accepted an endpoint where the node does not answer")
			}
		})
	}
	if wipeSubmitted(world.agent("10.0.0.31")) || wipeSubmitted(world.agent("10.0.0.11")) {
		t.Fatal("a refused wipe reset a node")
	}
}

// TestLastControlPlaneWipeRefusal reports the last control plane directly and
// names a remedy that the cluster accepts, including when cluster.yaml already
// names the control plane's new address.
func TestLastControlPlaneWipeRefusal(t *testing.T) {
	for name, cp1 := range map[string]moveNode{
		"address unchanged":         {name: "cp-1", controlPlane: true, old: "10.0.0.11"},
		"cluster.yaml names new IP": {name: "cp-1", controlPlane: true, old: "10.0.0.11", moved: "10.0.0.21"},
	} {
		t.Run(name, func(t *testing.T) {
			world := newMoveWorld(t, []moveNode{cp1, {name: "worker-1", old: "10.0.0.31"}}, false)
			args := []string{"node", "wipe", "cp-1", "--config", world.configPath, "--kubeconfig", "kubeconfig", "--plan"}
			if cp1.moved != "" {
				args = append(args, "--endpoint", cp1.old)
			}
			err := run(t.Context(), args, io.Discard, io.Discard)
			var refusal *refusalError
			if !errors.As(err, &refusal) {
				t.Fatalf("error = %v, want the last-control-plane refusal", err)
			}
			if strings.Contains(err.Error(), "preflight") {
				t.Errorf("error = %v, reports a later etcd preflight", err)
			}

			for _, step := range refusal.remedy.steps {
				switch {
				case step.edit != nil:
					world.applyEdit(t, *step.edit)
				case step.argv[0] == "cluster" && step.argv[1] == "wipe":
					run0(t, step.argv, world)
				default:
					resolves(t, step.argv)
				}
			}
			if !wipeSubmitted(world.agent("10.0.0.11")) || !wipeSubmitted(world.agent("10.0.0.31")) {
				t.Error("the remedy did not reset every node")
			}
		})
	}
}

// TestLastControlPlaneWipeRefusalPrintsOnceWithEndpointNote keeps the refusal
// out of the report that precedes the returned error, and carries the note
// that a cluster apply refusal of the same topology carries.
func TestLastControlPlaneWipeRefusalPrintsOnceWithEndpointNote(t *testing.T) {
	world := newMoveWorld(t, []moveNode{{name: "cp-1", controlPlane: true, old: "10.0.0.11", moved: "10.0.0.21"}}, true)

	var stdout bytes.Buffer
	err := run(t.Context(), []string{"node", "wipe", "cp-1", "--config", world.configPath, "--kubeconfig", "kubeconfig", "--plan", "--endpoint", "10.0.0.11"}, &stdout, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "last control plane") {
		t.Fatalf("error = %v, want the last-control-plane refusal", err)
	}
	if !strings.Contains(err.Error(), "spec.controlPlaneEndpoint is unset") {
		t.Errorf("error = %v, omits the unset controlPlaneEndpoint note", err)
	}
	if strings.Contains(stdout.String(), "last control plane") {
		t.Errorf("report repeats the refusal the error carries:\n%s", stdout.String())
	}
}

// A control plane that cannot be wiped but failed activation is told how to
// keep the cluster.
func TestWipeRefusalAfterFailedActivationNamesInPlaceRepair(t *testing.T) {
	world := newMoveWorld(t, []moveNode{{name: "cp-1", controlPlane: true, old: "10.0.0.11"}}, false)
	world.agent("10.0.0.11").nodeStatus.GenerationActivationFailed = true

	err := run(t.Context(), []string{"node", "wipe", "cp-1", "--config", world.configPath, "--kubeconfig", "kubeconfig", "--plan"}, io.Discard, io.Discard)

	want := "katlctl cluster apply --config " + world.configPath + " --node cp-1 --mode next-boot"
	var refusal *refusalError
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want the refusal and %q", err, want)
	}
}

// TestPinnedWorkerRemedyEdit moves kubernetes.address only when it is the
// address the worker leaves, and only between the wipe and the reinstall.
func TestPinnedWorkerRemedyEdit(t *testing.T) {
	cp1 := moveNode{name: "cp-1", controlPlane: true, old: "10.0.0.11"}
	for name, test := range map[string]struct {
		worker moveNode
		want   string
	}{
		"pin is the address left":     {moveNode{name: "worker-1", old: "10.0.0.31", moved: "10.0.0.41", pinned: true}, "set kubernetes.address of worker-1 to 10.0.0.41 in cluster.yaml"},
		"pin is another address":      {moveNode{name: "worker-1", old: "10.0.0.31", moved: "10.0.0.41", pin: "192.0.2.31"}, ""},
		"pin and DNS name as target":  {moveNode{name: "worker-1", old: "10.0.0.31", moved: "worker-1.home.arpa", pinned: true}, "set nodes[].kubernetes.address of worker-1 to the IP address worker-1 now uses in cluster.yaml"},
		"another address, DNS target": {moveNode{name: "worker-1", old: "10.0.0.31", moved: "worker-1.home.arpa", pin: "192.0.2.31"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			world := newMoveWorld(t, []moveNode{cp1, test.worker}, false)
			r := refuseMove(t, world, "worker-1", "10.0.0.31").remedy

			edits := 0
			for i, step := range r.steps {
				if step.edit == nil {
					continue
				}
				edits++
				if i != 2 || r.steps[3].argv[0] != "install" {
					t.Errorf("edit is step %d; want it between the wipe and install apply:\n%s", i+1, r)
				}
			}
			if test.want == "" && edits != 0 || test.want != "" && (edits != 1 || !strings.Contains(r.String(), test.want)) {
				t.Errorf("remedy has %d edits, want %q:\n%s", edits, test.want, r)
			}
			if got := len(r.commands()); got != 4 {
				t.Errorf("remedy has %d commands, want wipe plan, wipe, install, join", got)
			}
		})
	}
}

// TestPinnedControlPlaneRemedyEdit moves kubernetes.address of a control plane
// under the same rule as a worker's, so that the node reinstalled at its new
// address is installed with that address as its Kubernetes host. The oracle is
// the host cluster.yaml compiles to when install apply reads it, not remedy
// text.
func TestPinnedControlPlaneRemedyEdit(t *testing.T) {
	const old, moved = "10.0.0.11", "10.0.0.21"
	worker := moveNode{name: "worker-1", old: "10.0.0.31"}
	for name, test := range map[string]struct {
		cp       moveNode
		wantEdit bool
		wantHost string
	}{
		"pin is the address left": {moveNode{name: "cp-1", controlPlane: true, old: old, moved: moved, pinned: true}, true, moved},
		"pin is another address":  {moveNode{name: "cp-1", controlPlane: true, old: old, moved: moved, pin: "192.0.2.11"}, false, "192.0.2.11"},
	} {
		t.Run("cluster apply/"+name, func(t *testing.T) {
			world := newMoveWorld(t, []moveNode{test.cp, worker}, false)
			r := refuseMove(t, world, "cp-1", old).remedy
			runWholeClusterRemedy(t, world, r, test.wantEdit, test.wantHost)
		})
		t.Run("node wipe/"+name, func(t *testing.T) {
			world := newMoveWorld(t, []moveNode{test.cp, worker}, false)
			err := run(t.Context(), []string{"node", "wipe", "cp-1", "--config", world.configPath, "--kubeconfig", "kubeconfig", "--plan", "--endpoint", old}, io.Discard, io.Discard)
			var refusal *refusalError
			if !errors.As(err, &refusal) {
				t.Fatalf("error = %v, want the last-control-plane refusal", err)
			}
			runWholeClusterRemedy(t, world, refusal.remedy, test.wantEdit, test.wantHost)
		})
	}
}

// runWholeClusterRemedy performs a whole-cluster remedy and checks that
// cluster.yaml gives cp-1 the Kubernetes host wantHost when install apply
// reads it, with a kubernetes.address edit only after the wipe.
func runWholeClusterRemedy(t *testing.T, world *moveWorld, r remedy, wantEdit bool, wantHost string) {
	t.Helper()
	wiped, edits := false, 0
	for _, step := range r.steps {
		switch {
		case step.edit != nil:
			if step.edit.field == editKubernetesAddress {
				edits++
				if !wiped {
					t.Errorf("kubernetes.address edit precedes the wipe:\n%s", r)
				}
			}
			world.applyEdit(t, *step.edit)
		case step.argv[0] == "cluster" && step.argv[1] == "wipe":
			run0(t, step.argv, world)
			wiped = wiped || !slices.Contains(step.argv, "--plan")
		case step.argv[0] == "install":
			if got := kubernetesHostOf(t, world, "cp-1"); got != wantHost {
				t.Errorf("install apply reinstalls cp-1 with Kubernetes host %s, want %s:\n%s", got, wantHost, r)
			}
		}
	}
	if wantEdit && edits != 1 || !wantEdit && edits != 0 {
		t.Errorf("remedy has %d kubernetes.address edits, want edit=%t:\n%s", edits, wantEdit, r)
	}
}

// kubernetesHostOf is the host the commands compile for node from cluster.yaml.
func kubernetesHostOf(t *testing.T, world *moveWorld, node string) string {
	t.Helper()
	inv, err := readManagementInventory(world.configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range inv.Nodes {
		if n.Name == node {
			return n.KubernetesHost().String()
		}
	}
	t.Fatalf("%s is not in %s", node, world.configPath)
	return ""
}
