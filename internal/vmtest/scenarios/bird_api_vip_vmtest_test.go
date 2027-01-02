package scenarios

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/vmtest"
	"gopkg.in/yaml.v3"
)

// birdBundle is the published BIRD system extension the routing proof runs.
const birdBundle = "ghcr.io/katl-dev/katl/extensions/bird:v3.4.0-katl.9@sha256:d8275987fc71a7faaf9e69e4c6795e9e1069cecae796de31a1d5955a7caaa32a"

const (
	birdNodeASN = 64512
	birdPeerASN = 64500
)

// TestBIRDAPIVIPRouting proves that a node running the published BIRD bundle
// routes its API VIP to a fabric peer only while the API server is ready.
func TestBIRDAPIVIPRouting(t *testing.T) {
	if strings.TrimSpace(os.Getenv(vmtest.WorldManifestEnv)) == "" {
		t.Skip("run through scripts/vmtest-run to prove API VIP routing through BIRD")
	}
	const name = "bird-api-vip"
	world := vmtest.RequireWorld(t)
	// The installed configuration is this test's own, so its fixtures are too.
	world.ScenarioDir = filepath.Join(world.ScenarioDir, name)
	world.CacheDir = filepath.Join(world.RunDir, name+"-fixtures")
	repo := katlRepoRoot(t)
	kvm := vmtest.DefaultOptions().KVM
	version := operationBackedKubernetesVersion(t, repo, false)

	scenario := world.NewScenario(t, name)
	segment, err := netip.ParsePrefix(scenario.World.Network.CIDR)
	if err != nil {
		t.Fatal(err)
	}
	// Outside every node segment, so only a route reaches it, and distinct for
	// each segment, so concurrent runs do not claim one host route twice.
	octets := segment.Addr().As4()
	vip := netip.AddrFrom4([4]byte{10, octets[1] - 136, octets[2], 10})

	spec := vmtest.NodeSpec{Name: "cp-1", Role: vmtest.ControlPlane}
	configPath, err := installBIRDFixture(world, repo, spec, segment, vip, version, kvm)
	if err != nil {
		failWorldFixtureSetup(t, world, name, err)
	}

	options := vmtest.Options{Enabled: true, StateRoot: filepath.Join(scenario.Dir, "vm-runs"), Keep: vmtest.KeepFailed, KVM: kvm, Missing: vmtest.MissingFails}
	runner := vmtest.NewRunner(options)
	vmScenario := vmtest.Scenario{Name: name}
	result := planStartedVMResult(t, runner, vmScenario)
	requireVMHost(t, runner, vmScenario, result, vmtest.HostRequirements{Libvirt: true, OVMF: true, KVM: kvm})
	requireScenarioHostTools(t, runner, vmScenario, result, "BIRD routing prerequisites missing")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()

	var node vmtest.RunningInstalledRuntimeNode
	var started bool
	kubeconfig := filepath.Join(result.RunDir, "operator-kubeconfig.yaml")
	defer func() {
		status, failure := vmtest.StatusPassed, ""
		if t.Failed() {
			status, failure = vmtest.StatusFailed, "API VIP routing proof failed; inspect command transcripts and node diagnostics"
			collectKubectlDiagnosticsIfKubeconfigExists(kubeconfig, result.RunDir)
			if started {
				collectTwoNodeDiagnostics("", node)
			}
		}
		if started {
			stopNode(t, node)
		}
		finishTwoNodeResult(t, runner, vmScenario, result, status, failure)
	}()

	fixture, err := vmtest.AddPublishedInstalledRuntimeNodeFromBuildRoots(scenario, publishedRuntimeBuildRoots(world, repo), spec)
	if err != nil {
		t.Fatal(err)
	}
	vipRoute := netip.PrefixFrom(vip, 32)
	if err := scenario.RouteVia(ctx, vipRoute, fixture.Node); err != nil {
		t.Fatal(err)
	}
	fixture.Config.VM = operationBackedVMConfigForRun(operationBackedSmokeRun{Options: options, LibvirtURI: world.Libvirt.URI, Network: scenario.World.Network.Name}, fixture.Node.VMNetwork(), 0)
	node, err = vmtest.StartInstalledRuntimeNode(ctx, result, vmtest.InstalledRuntimeNodeConfig{Name: spec.Name, Runtime: fixture.Config}, vmtest.VMRunner{})
	if err != nil {
		t.Fatalf("start %s: %v", spec.Name, err)
	}
	started = true
	address, err := liveNodeIPv4Address(ctx, node, "")
	if err != nil {
		t.Fatal(err)
	}
	if address != fixture.Node.Address {
		t.Fatalf("node address %s is not the routed gateway %s", address, fixture.Node.Address)
	}
	nextHop, err := netip.ParseAddr(address)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitForKatlcAgentTCP(ctx, spec.Name, address, 2*time.Minute); err != nil {
		t.Fatal(err)
	}

	bundle, server, err := stageOperationBackedKubernetesPayloadBundle(repo, result, scenario.World.Network.Gateway, version, false)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := installKubernetesBundleCA(ctx, node, bundle); err != nil {
		t.Fatal(err)
	}
	if err := waitForKatlcAgentTCP(ctx, spec.Name, address, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	enrollment, err := readAgentNodeStatus(ctx, spec.Name, address)
	if err != nil {
		t.Fatal(err)
	}
	contextPath := filepath.Join(result.RunDir, "katlctl.yaml")
	if err := writeTwoNodeWorkstationContext(contextPath, map[string]string{spec.Name: address}, map[string]*agentapi.NodeStatus{spec.Name: enrollment}); err != nil {
		t.Fatal(err)
	}
	if _, err := stageKubernetesImageFixtures(ctx, repo, version, node); err != nil {
		t.Fatal(err)
	}

	peer := awaitBGPPeer(t, ctx, netip.AddrPortFrom(nextHop, 179))
	defer peer.Close()
	// The VIP is released until the API server is ready.
	if routes := peer.table(); len(routes) != 0 {
		t.Fatalf("peer learned routes before bootstrap: %v", routes)
	}

	operatorConfig := filepath.Join(result.RunDir, name+".katlcfg")
	management, err := vmtest.VMTestManagementPlanning(vmtest.VMTestManagementClusterName, []string{spec.Name})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeBIRDOperatorBundle(operatorConfig, configPath, address, configbundle.PlanningInputs{KubernetesBundle: bundle.Ref, ManagementIdentities: management}); err != nil {
		t.Fatal(err)
	}
	katlctl := buildKatlctlCommand(t, ctx, repo, contextPath)
	command := func(step string, args ...string) {
		t.Helper()
		output, stderr, err := runProofKatlctl(ctx, katlctl, result.RunDir, step, args...)
		if err != nil {
			t.Fatalf("%s: %v\n%s\n%s", step, err, output, stderr)
		}
	}
	command("configure-control-plane", "cluster", "apply", "--config", operatorConfig)
	command("bootstrap-control-plane", "cluster", "bootstrap", "--config", operatorConfig, "--init-node", spec.Name, "--kubeconfig-out", kubeconfig)

	server6443 := "https://" + net.JoinHostPort(vip.String(), "6443")
	used, err := kubectlOutput(ctx, kubeconfig, "config", "view", "--minify", "-o", "jsonpath={.clusters[0].cluster.server}")
	if err != nil || string(used) != server6443 {
		t.Fatalf("operator kubeconfig uses %q, want the VIP %s: %v", used, server6443, err)
	}
	awaitRoutedAPI(t, ctx, peer, vipRoute, nextHop, kubeconfig)

	const manifestPath = "/etc/kubernetes/manifests/kube-apiserver.yaml"
	const parkedPath = "/var/lib/katl/test-artifacts/kube-apiserver.yaml"
	if err := runNodeScript(ctx, node, "mkdir -p "+filepath.Dir(parkedPath)+" && mv "+manifestPath+" "+parkedPath); err != nil {
		t.Fatalf("stop the API server: %v", err)
	}
	if _, err := vmtest.AwaitState(ctx, 2*time.Minute, time.Second, func(context.Context) (struct{}, bool, error) {
		_, advertised, err := peer.route(vipRoute)
		if err != nil {
			return struct{}{}, false, err
		}
		return struct{}{}, !advertised, nil
	}); err != nil {
		t.Fatalf("peer did not receive a withdrawal of %s: %v", vipRoute, err)
	}

	if err := runNodeScript(ctx, node, "mv "+parkedPath+" "+manifestPath); err != nil {
		t.Fatalf("restore the API server: %v", err)
	}
	awaitRoutedAPI(t, ctx, peer, vipRoute, nextHop, kubeconfig)
}

// awaitBGPPeer dials BIRD until the node has started it.
func awaitBGPPeer(t *testing.T, ctx context.Context, address netip.AddrPort) *bgpPeer {
	t.Helper()
	peer, err := vmtest.AwaitState(ctx, 2*time.Minute, time.Second, func(ctx context.Context) (*bgpPeer, bool, error) {
		peer, err := dialBGPPeer(ctx, address, birdPeerASN)
		return peer, err == nil, err
	})
	if err != nil {
		t.Fatalf("no BGP session with %s: %v", address, err)
	}
	return peer
}

// awaitRoutedAPI waits for the peer to hold the VIP route through the node and
// for the API to answer at the VIP.
func awaitRoutedAPI(t *testing.T, ctx context.Context, peer *bgpPeer, vip netip.Prefix, nextHop netip.Addr, kubeconfig string) {
	t.Helper()
	if _, err := vmtest.AwaitState(ctx, 5*time.Minute, time.Second, func(ctx context.Context) (struct{}, bool, error) {
		via, advertised, err := peer.route(vip)
		if err != nil {
			return struct{}{}, false, err
		}
		if !advertised {
			return struct{}{}, false, nil
		}
		if via != nextHop {
			return struct{}{}, false, fmt.Errorf("%s advertised via %s, want %s", vip, via, nextHop)
		}
		_, err = kubectlOutput(ctx, kubeconfig, "--request-timeout=5s", "get", "--raw", "/readyz")
		return struct{}{}, err == nil, err
	}); err != nil {
		t.Fatalf("API is not routed through %s: %v", vip, err)
	}
}

// installBIRDFixture installs a control plane whose cluster configuration
// selects the published BIRD bundle, peering with segment's router, and returns
// that cluster configuration.
func installBIRDFixture(world vmtest.World, repo string, spec vmtest.NodeSpec, segment netip.Prefix, vip netip.Addr, version string, kvm vmtest.KVMPolicy) (string, error) {
	return installConfiguredFixture(world, repo, spec, version, kvm, "bird-api-vip-inputs", func(source *configbundle.SourceConfig, dir string) error {
		source.Spec.ControlPlaneEndpoint = &controlplaneendpoint.Config{Host: vip.String(), Advertisement: &controlplaneendpoint.Advertisement{VIP: vip.String()}}
		// The direct protocol exports the VIP only while Katl holds it on katl-api.
		bird := fmt.Sprintf(`router id 192.0.2.1;
log stderr all;

protocol device {
  scan time 2;
}

protocol direct vip {
  interface "katl-api";
  ipv4;
}

protocol bgp fabric {
  local as %d;
  neighbor range %s as %d;
  ipv4 {
    import none;
    export where source = RTS_DEVICE;
    next hop self;
  };
}
`, birdNodeASN, segment, birdPeerASN)
		if err := os.WriteFile(filepath.Join(dir, "bird.conf"), []byte(bird), 0o600); err != nil {
			return err
		}
		extensions := `- bundle: ` + birdBundle + `
  configuration:
    files:
      - path: /etc/bird.conf
        source: ./bird.conf
  units:
    - name: bird.service
      enable: true
      requiredForBootHealth: true
      dropIns:
        - name: 10-site.conf
          content: |
            [Service]
            ExecStartPre=/usr/bin/bird -p -c /etc/bird.conf
            AmbientCapabilities=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_NET_RAW
            CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_NET_RAW
`
		return yaml.Unmarshal([]byte(extensions), &source.Spec.Defaults.SystemExtensions)
	})
}

// writeBIRDOperatorBundle compiles the installed cluster configuration for the
// node's observed address.
func writeBIRDOperatorBundle(path, sourcePath, address string, planning configbundle.PlanningInputs) error {
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	source, err := configbundle.DecodeSource(bytes.NewReader(data))
	if err != nil {
		return err
	}
	source.Metadata.Name = "two-node"
	source.Spec.Nodes[0].Management.Address = address
	data, err = yaml.Marshal(source)
	if err != nil {
		return err
	}
	if err := os.WriteFile(sourcePath, data, 0o600); err != nil {
		return err
	}
	_, err = configbundle.WriteArchive(path, configbundle.BuildRequest{SourcePath: sourcePath, Planning: planning})
	return err
}
