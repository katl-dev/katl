package vmtest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/nettest"
	vmtestpb "github.com/katl-dev/katl/internal/vmtest/proto"
)

func TestStartInstalledRuntimeNodeKeepsVMRunningWithNodeArtifacts(t *testing.T) {
	root := t.TempDir()
	disk := filepath.Join(root, "installed.raw")
	if err := os.WriteFile(disk, []byte("disk"), 0o644); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	esp := espFixture(t)
	nodeMetadata := filepath.Join(root, "node.json")
	if err := os.WriteFile(nodeMetadata, []byte(`{"kind":"NodeMetadata"}`), 0o644); err != nil {
		t.Fatalf("write node metadata: %v", err)
	}
	fixtureManifest := writeInstalledFixtureManifest(t, root, disk, esp, nodeMetadata)
	parent, err := NewRunner(Options{
		StateRoot: root,
		RunID:     "run-1",
	}).Plan(Scenario{Name: "two-node"})
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	_, vmConfig := vmFixture(t)
	vmConfig.Expect = runtimeBootSignal
	vmConfig.VSock = VSockConfig{Enabled: true, GuestCID: 62000}
	// The node outlives the call that starts it, so only the scenario's
	// context may end it.
	scenario, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	var nodeDeadline time.Time
	runner := VMRunner{
		Executor:     longRunningVMExec{ready: runtimeBootSignal, deadline: &nodeDeadline},
		notifyListen: agentReadyNotify(t),
		AgentConnector: func(context.Context, VSockPlan, string) (AgentHealthClient, error) {
			return fakeHealthClient{}, nil
		},
		guestConnector: settledGuest,
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			output: func(string, ...string) ([]byte, error) {
				return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
			},
		},
	}

	node, err := StartInstalledRuntimeNode(scenario, parent, InstalledRuntimeNodeConfig{
		Name: "cp-1",
		Runtime: InstalledRuntimeConfig{
			Disk:            disk,
			DiskFormat:      DiskRaw,
			ESPArtifacts:    esp,
			FixtureManifest: fixtureManifest,
			NodeMetadata:    nodeMetadata,
			VM:              vmConfig,
		},
	}, runner)
	if err != nil {
		t.Fatalf("StartInstalledRuntimeNode() error = %v", err)
	}
	if node.VSock.GuestCID != 62000 || node.VSock.Port != 10240 {
		t.Fatalf("vsock = %#v", node.VSock)
	}
	if node.Result.RunDir != filepath.Join(parent.RunDir, "nodes", "cp-1") {
		t.Fatalf("node run dir = %q", node.Result.RunDir)
	}
	if _, err := os.Stat(filepath.Join(node.Result.RunDir, "esp", "loader", "entries", filepath.Base(loaderEntry(t, esp)))); err != nil {
		t.Fatalf("ESP copy missing: %v", err)
	}
	serial, err := os.ReadFile(node.Result.Artifacts.RuntimeSerial)
	if err != nil || !strings.Contains(string(serial), runtimeBootSignal) {
		t.Fatalf("runtime serial = %q, err = %v", serial, err)
	}
	domainXML := readDomainXML(t, node.Result)
	if !strings.Contains(domainXML, `<cid auto="no" address="62000"></cid>`) || strings.Contains(domainXML, "katl-efi") || !strings.Contains(domainXML, `<source file="`+filepath.Join(node.Result.VMDir, "vda.snapshot.qcow2")+`"></source>`) {
		t.Fatalf("node domain XML = %s", domainXML)
	}
	entry, err := os.ReadFile(filepath.Join(node.Result.RunDir, "esp", "loader", "entries", filepath.Base(loaderEntry(t, esp))))
	if err != nil {
		t.Fatalf("read copied loader entry: %v", err)
	}
	if strings.Contains(string(entry), "katl.vmtest_agent=1") {
		t.Fatalf("VM support mutated the copied loader entry: %s", entry)
	}
	input := readInstalledRuntimeInput(t, node.Result.Artifacts.InstalledRuntime)
	if input.FixtureManifest != fixtureManifest || input.NodeMetadata != nodeMetadata {
		t.Fatalf("installed runtime input provenance = %#v", input)
	}
	if input.Fixture == nil || input.Fixture.NodeName != "node-1" || input.Fixture.SystemRole != "control-plane" {
		t.Fatalf("fixture metadata = %#v", input.Fixture)
	}
	result := readNodeResult(t, node.Result.Artifacts.Result)
	if result.ScenarioName != "two-node/cp-1" || result.Status != StatusPassed || result.FailureSummary != "" || len(result.Phases) != 1 || result.Phases[0].Name != "installed-runtime-node-start" {
		t.Fatalf("node result = %#v", result)
	}
	record := readRecord(t, node.Result.Artifacts.Scenario)
	if record.Scenario.Name != "two-node/cp-1" || record.Result.Status != StatusPassed || record.Result.Artifacts.Result != node.Result.Artifacts.Result {
		t.Fatalf("node scenario record = %#v", record)
	}
	if err := node.Stop(); err != context.Canceled {
		t.Fatalf("Stop() error = %v, want context.Canceled", err)
	}
	if want, _ := scenario.Deadline(); !nodeDeadline.Equal(want) {
		t.Fatalf("node VM deadline = %v, want the scenario's %v", nodeDeadline, want)
	}
}

// A reserved address is leased as the guest's network comes up, which can be
// before katlc-agent listens. The node is usable only once katlctl can reach
// its management endpoint at the leased address.
func TestStartInstalledRuntimeNodeWaitsForManagementEndpoint(t *testing.T) {
	root := t.TempDir()
	disk := filepath.Join(root, "installed.raw")
	if err := os.WriteFile(disk, []byte("disk"), 0o644); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	esp := espFixture(t)
	nodeMetadata := filepath.Join(root, "node.json")
	if err := os.WriteFile(nodeMetadata, []byte(`{"kind":"NodeMetadata"}`), 0o644); err != nil {
		t.Fatalf("write node metadata: %v", err)
	}
	fixtureManifest := writeInstalledFixtureManifest(t, root, disk, esp, nodeMetadata)
	parent, err := NewRunner(Options{
		StateRoot: root,
		RunID:     "run-1",
	}).Plan(Scenario{Name: "two-node"})
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}

	port := nettest.ReservePort(t)
	const address = "127.0.0.1"
	const mac = "52:54:00:83:41:07"
	virsh := filepath.Join(root, "virsh")
	writeExecutable(t, virsh, `#!/usr/bin/env bash
printf ' 2099-01-01 00:00:00   `+mac+`   ipv4   `+address+`/24   cp-1   -\n'
`)
	_, vmConfig := vmFixture(t)
	vmConfig.Expect = runtimeBootSignal
	vmConfig.VSock = VSockConfig{Enabled: true, GuestCID: 62002}
	vmConfig.Network.MAC = mac
	dialAttempts := 0
	connected := false
	runner := VMRunner{
		managementDial: func(ctx context.Context, network, endpoint string) (net.Conn, error) {
			if endpoint != net.JoinHostPort(address, "9443") {
				t.Errorf("management probe for %s, want the leased address and management port", endpoint)
			}
			dialAttempts++
			conn, err := (&net.Dialer{}).DialContext(ctx, network, port.Endpoint)
			if err == nil {
				connected = true
			}
			if dialAttempts == 1 {
				if err == nil {
					t.Error("management connection succeeded before the listener started")
				}
				listener, listenErr := port.Listen()
				if listenErr != nil {
					t.Fatalf("listen as the node agent: %v", listenErr)
				}
				t.Cleanup(func() { _ = listener.Close() })
			}
			return conn, err
		},
		Executor:     longRunningVMExec{ready: runtimeBootSignal},
		notifyListen: agentReadyNotify(t),
		AgentConnector: func(context.Context, VSockPlan, string) (AgentHealthClient, error) {
			return fakeHealthClient{}, nil
		},
		guestConnector: settledGuest,
		probe: probe{
			lookPath: func(string) (string, error) { return virsh, nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			output: func(string, ...string) ([]byte, error) {
				return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, err := StartInstalledRuntimeNode(ctx, parent, InstalledRuntimeNodeConfig{
		Name: "cp-1",
		Runtime: InstalledRuntimeConfig{
			Disk:            disk,
			DiskFormat:      DiskRaw,
			ESPArtifacts:    esp,
			FixtureManifest: fixtureManifest,
			NodeMetadata:    nodeMetadata,
			VM:              vmConfig,
		},
	}, runner)
	if err != nil {
		t.Fatalf("StartInstalledRuntimeNode() error = %v", err)
	}
	if err := node.Stop(); err != context.Canceled {
		t.Fatalf("Stop() error = %v, want context.Canceled", err)
	}
	if !connected {
		t.Error("node returned without accepting a management connection")
	}
	if node.Result.IPAddress != address {
		t.Fatalf("node address = %q, want %s", node.Result.IPAddress, address)
	}
}

func TestInstalledRuntimeNodeStopFailureRewritesDebugResult(t *testing.T) {
	root := t.TempDir()
	disk := filepath.Join(root, "installed.raw")
	if err := os.WriteFile(disk, []byte("disk"), 0o644); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	esp := espFixture(t)
	nodeMetadata := filepath.Join(root, "node.json")
	if err := os.WriteFile(nodeMetadata, []byte(`{"kind":"NodeMetadata"}`), 0o644); err != nil {
		t.Fatalf("write node metadata: %v", err)
	}
	fixtureManifest := writeInstalledFixtureManifest(t, root, disk, esp, nodeMetadata)
	parent, err := NewRunner(Options{
		StateRoot:      root,
		RunID:          "run-1",
		DebugOnFailure: true,
	}).Plan(Scenario{Name: "two-node"})
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	_, vmConfig := vmFixture(t)
	vmConfig.Expect = runtimeBootSignal
	vmConfig.VSock = VSockConfig{Enabled: true, GuestCID: 62002}
	runner := VMRunner{
		Executor:     longRunningVMExec{ready: runtimeBootSignal},
		notifyListen: agentReadyNotify(t),
		AgentConnector: func(context.Context, VSockPlan, string) (AgentHealthClient, error) {
			return fakeHealthClient{}, nil
		},
		guestConnector: settledGuest,
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			output: func(string, ...string) ([]byte, error) {
				return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
			},
		},
	}

	node, err := StartInstalledRuntimeNode(context.Background(), parent, InstalledRuntimeNodeConfig{
		Name: "cp-1",
		Runtime: InstalledRuntimeConfig{
			Disk:            disk,
			DiskFormat:      DiskRaw,
			ESPArtifacts:    esp,
			FixtureManifest: fixtureManifest,
			NodeMetadata:    nodeMetadata,
			VM:              vmConfig,
		},
	}, runner)
	if err != nil {
		t.Fatalf("StartInstalledRuntimeNode() error = %v", err)
	}
	if err := node.StopFailure("bootstrap failed"); err != context.Canceled {
		t.Fatalf("StopFailure() error = %v, want context.Canceled", err)
	}
	result := readNodeResult(t, node.Result.Artifacts.Result)
	if result.Status != StatusFailed || result.FailureSummary != "bootstrap failed" {
		t.Fatalf("failure result = %#v", result)
	}
	if result.Debug == nil || !result.Debug.OnFailure || len(result.Debug.Targets) != 1 {
		t.Fatalf("debug metadata = %#v", result.Debug)
	}
	if result.Debug.Targets[0].DomainName != node.Result.DomainName || result.Debug.Targets[0].CleanupCommand == "" {
		t.Fatalf("debug target = %#v", result.Debug.Targets[0])
	}
}

func TestInstalledRuntimeNodeWaitForPoweroff(t *testing.T) {
	t.Run("clean poweroff", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		node := RunningInstalledRuntimeNode{
			Name:   "cp-1",
			handle: &VMHandle{done: done},
		}
		if err := node.WaitForPoweroff(context.Background()); err != nil {
			t.Fatalf("WaitForPoweroff() error = %v", err)
		}
	})

	t.Run("context expires", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		node := RunningInstalledRuntimeNode{
			Name:   "cp-1",
			handle: &VMHandle{done: make(chan struct{})},
		}
		err := node.WaitForPoweroff(ctx)
		if err == nil || !strings.Contains(err.Error(), `wait for installed runtime node "cp-1" to power off`) {
			t.Fatalf("WaitForPoweroff() error = %v", err)
		}
	})
}

func TestStartInstalledRuntimeNodeWritesFailureResult(t *testing.T) {
	root := t.TempDir()
	disk := filepath.Join(root, "installed.raw")
	if err := os.WriteFile(disk, []byte("disk"), 0o644); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	esp := espFixture(t)
	nodeMetadata := filepath.Join(root, "node.json")
	if err := os.WriteFile(nodeMetadata, []byte(`{"kind":"NodeMetadata"}`), 0o644); err != nil {
		t.Fatalf("write node metadata: %v", err)
	}
	fixtureManifest := writeInstalledFixtureManifest(t, root, disk, esp, nodeMetadata)
	parent, err := NewRunner(Options{
		StateRoot: root,
		RunID:     "run-1",
	}).Plan(Scenario{Name: "two-node"})
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	_, vmConfig := vmFixture(t)
	vmConfig.Expect = "never-ready"
	vmConfig.VSock = VSockConfig{Enabled: true, GuestCID: 62001}
	runner := VMRunner{
		Executor:     failingVMExec{},
		notifyListen: agentReadyNotify(t),
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			output: func(string, ...string) ([]byte, error) {
				return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
			},
		},
	}

	_, err = StartInstalledRuntimeNode(context.Background(), parent, InstalledRuntimeNodeConfig{
		Name: "worker-1",
		Runtime: InstalledRuntimeConfig{
			Disk:            disk,
			DiskFormat:      DiskRaw,
			ESPArtifacts:    esp,
			FixtureManifest: fixtureManifest,
			NodeMetadata:    nodeMetadata,
			VM:              vmConfig,
		},
	}, runner)
	if err == nil {
		t.Fatal("StartInstalledRuntimeNode() error = nil")
	}
	planned, planErr := PlannedInstalledRuntimeNodeResult(parent, "worker-1")
	if planErr != nil {
		t.Fatalf("plan worker-1: %v", planErr)
	}
	result := readNodeResult(t, planned.Artifacts.Result)
	if result.ScenarioName != "two-node/worker-1" || result.Status != StatusFailed || !strings.Contains(result.FailureSummary, "libvirt domain exited before serial signal") {
		t.Fatalf("failure result = %#v", result)
	}
	if len(result.Phases) != 1 || result.Phases[0].Status != StatusFailed || result.Phases[0].Name != "installed-runtime-node-start" {
		t.Fatalf("failure phases = %#v", result.Phases)
	}
	record := readRecord(t, planned.Artifacts.Scenario)
	if record.Scenario.Name != "two-node/worker-1" || record.Result.Status != StatusFailed || record.Result.Artifacts.Result != planned.Artifacts.Result {
		t.Fatalf("failure scenario record = %#v", record)
	}
}

func TestPlannedInstalledRuntimeNodeResult(t *testing.T) {
	parent, err := NewRunner(Options{
		StateRoot: "/tmp/katl-vmtest",
		RunID:     "run-1",
	}).Plan(Scenario{Name: "two-node"})
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	result, err := PlannedInstalledRuntimeNodeResult(parent, " cp 1 ")
	if err != nil {
		t.Fatalf("PlannedInstalledRuntimeNodeResult() error = %v", err)
	}
	wantRunDir := filepath.Join(parent.RunDir, "nodes", "cp-1")
	if result.RunID != "run-1-cp-1" || result.RunDir != wantRunDir {
		t.Fatalf("planned node result runID=%q runDir=%q", result.RunID, result.RunDir)
	}
	if result.ScenarioName != "two-node/cp-1" {
		t.Fatalf("planned scenario name = %q", result.ScenarioName)
	}
	if result.Artifacts.LaunchCommand != filepath.Join(wantRunDir, "vm", "launch-command.txt") {
		t.Fatalf("planned launch command = %q", result.Artifacts.LaunchCommand)
	}
	if result.Artifacts.RuntimeSerial != filepath.Join(wantRunDir, "vm", "runtime-serial.log") {
		t.Fatalf("planned runtime serial = %q", result.Artifacts.RuntimeSerial)
	}
	if result.VSock.Enabled || result.Phases != nil {
		t.Fatalf("planned result = %#v", result)
	}
	if _, err := PlannedInstalledRuntimeNodeResult(parent, " "); err == nil {
		t.Fatal("PlannedInstalledRuntimeNodeResult() error = nil, want empty name rejection")
	}
}

type longRunningVMExec struct {
	ready    string
	deadline *time.Time
}

func (e longRunningVMExec) Run(ctx context.Context, _ string, _ []string, serial io.Writer) error {
	if e.deadline != nil {
		// Read by the test after Wait, which follows this return.
		*e.deadline, _ = ctx.Deadline()
	}
	if e.ready != "" {
		_, _ = io.WriteString(serial, e.ready)
	}
	<-ctx.Done()
	return ctx.Err()
}

type failingVMExec struct{}

func (f failingVMExec) Run(context.Context, string, []string, io.Writer) error {
	return errors.New("vm command failed")
}

func readNodeResult(t *testing.T, path string) Result {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read result %s: %v", path, err)
	}
	var result Result
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("decode result %s: %v", path, err)
	}
	return result
}

type fakeGuestConn struct{ GuestAgentClient }

func (fakeGuestConn) Close() error { return nil }

func settledGuest(context.Context, VSockPlan, string) (guestConn, error) {
	return fakeGuestConn{&firstInstallHealthClient{health: "success"}}, nil
}

// A node is returned only after the boot has settled, so tests never act on a
// guest that is still starting.
func TestStartInstalledRuntimeNodeWaitsForBootComplete(t *testing.T) {
	root := t.TempDir()
	disk := filepath.Join(root, "installed.raw")
	if err := os.WriteFile(disk, []byte("disk"), 0o644); err != nil {
		t.Fatalf("write disk: %v", err)
	}
	esp := espFixture(t)
	nodeMetadata := filepath.Join(root, "node.json")
	if err := os.WriteFile(nodeMetadata, []byte(`{"kind":"NodeMetadata"}`), 0o644); err != nil {
		t.Fatalf("write node metadata: %v", err)
	}
	fixtureManifest := writeInstalledFixtureManifest(t, root, disk, esp, nodeMetadata)
	parent, err := NewRunner(Options{StateRoot: root, RunID: "run-1"}).Plan(Scenario{Name: "two-node"})
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	_, vmConfig := vmFixture(t)
	vmConfig.Expect = runtimeBootSignal
	vmConfig.VSock = VSockConfig{Enabled: true, GuestCID: 62003}
	var settled atomic.Bool
	runner := VMRunner{
		Executor:     longRunningVMExec{ready: runtimeBootSignal},
		notifyListen: agentReadyNotify(t),
		AgentConnector: func(context.Context, VSockPlan, string) (AgentHealthClient, error) {
			return fakeHealthClient{}, nil
		},
		guestConnector: func(context.Context, VSockPlan, string) (guestConn, error) {
			client := &gatedBootClient{firstInstallHealthClient{health: "success"}, &settled}
			return fakeGuestConn{client}, nil
		},
		probe: probe{
			lookPath: func(string) (string, error) { return "/usr/bin/virsh", nil },
			stat:     os.Stat,
			access:   func(string) error { return nil },
			output: func(string, ...string) ([]byte, error) {
				return []byte("vhost-vsock-pci guest-cid=<uint32>"), nil
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	type started struct {
		node RunningInstalledRuntimeNode
		err  error
	}
	done := make(chan started, 1)
	go func() {
		node, err := StartInstalledRuntimeNode(ctx, parent, InstalledRuntimeNodeConfig{
			Name: "cp-1",
			Runtime: InstalledRuntimeConfig{
				Disk: disk, DiskFormat: DiskRaw, ESPArtifacts: esp,
				FixtureManifest: fixtureManifest, NodeMetadata: nodeMetadata, VM: vmConfig,
			},
		}, runner)
		done <- started{node, err}
	}()
	select {
	case got := <-done:
		_ = got.node.Stop()
		t.Fatalf("StartInstalledRuntimeNode() returned before the boot completed: %v", got.err)
	case <-time.After(time.Second):
	}

	settled.Store(true)
	got := <-done
	if got.err != nil {
		t.Fatalf("StartInstalledRuntimeNode() error = %v", got.err)
	}
	if err := got.node.Stop(); err != context.Canceled {
		t.Fatalf("Stop() error = %v, want context.Canceled", err)
	}
}

type gatedBootClient struct {
	firstInstallHealthClient
	settled *atomic.Bool
}

func (c *gatedBootClient) RunCommand(ctx context.Context, req *vmtestpb.RunCommandRequest) (*vmtestpb.CommandResult, error) {
	if req.Argv[1] == "is-active" && req.Argv[len(req.Argv)-1] == "katl-boot-complete.target" && !c.settled.Load() {
		return &vmtestpb.CommandResult{ExitStatus: 3}, nil
	}
	return c.firstInstallHealthClient.RunCommand(ctx, req)
}
