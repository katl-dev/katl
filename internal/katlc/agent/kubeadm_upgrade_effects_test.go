package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/apivip"
	"github.com/katl-dev/katl/internal/installer/operation"
)

// fakeUpgradeNode is what systemd would report for the units an upgrade touches.
type fakeUpgradeNode struct {
	kubelet, endpoint, endpointWatcher bool
}

// apply models the effect of one command. A restart is skipped while the gate
// waits for a token that does not exist, as systemd skips a unit whose
// condition fails.
func (n *fakeUpgradeNode) apply(root, command string) {
	switch command {
	case "systemctl stop kubelet.service":
		n.kubelet = false
	case "systemctl restart kubelet.service":
		token, _, _ := readUpgradeGate(rootedRuntimePath(root, "/run/systemd/system/"+upgradeGateUnit))
		_, handoffErr := os.Stat(rootedRuntimePath(root, upgradeHandoffDropIn))
		_, tokenErr := os.Stat(rootedRuntimePath(root, token))
		n.kubelet = token == "" || tokenErr == nil || handoffErr == nil
	case "systemctl stop " + endpointAdvertiserPathUnit:
		n.endpointWatcher = false
	case "systemctl stop " + endpointAdvertiserUnit:
		n.endpoint = false
	case "systemctl start " + endpointAdvertiserPathUnit:
		n.endpointWatcher = true
	case "systemctl start " + endpointAdvertiserUnit:
		n.endpoint = true
	}
}

// An upgrade that fails or is stopped leaves kubelet running, the endpoint
// advertised and none of its temporary files, without a reboot. Once the target
// payload is active, a reboot releases its candidate for removal.
func TestUnfinishedUpgradeReleasesRuntime(t *testing.T) {
	healthy := fakeUpgradeNode{kubelet: true, endpoint: true, endpointWatcher: true}
	points := map[string]func(command string, kubeletStopped bool) bool{
		"kubeadm apply": func(command string, _ bool) bool { return strings.Contains(command, "kubeadm upgrade apply") },
		"kubelet stop":  func(command string, _ bool) bool { return command == "systemctl stop kubelet.service" },
		"activation": func(command string, kubeletStopped bool) bool {
			return kubeletStopped && command == "systemctl daemon-reload"
		},
	}
	type unfinished struct {
		point                 string
		stopped, restartFails bool
		// gate replaces the gate drop-in with one that names no token.
		gate func(path string) error
	}
	cases := map[string]unfinished{}
	for point := range points {
		cases[point+"/failed"] = unfinished{point: point}
		cases[point+"/agent stopped"] = unfinished{point: point, stopped: true}
		cases[point+"/failed/kubelet cannot restart"] = unfinished{point: point, restartFails: true}
		cases[point+"/agent stopped/kubelet cannot restart"] = unfinished{point: point, stopped: true, restartFails: true}
	}
	gates := map[string]func(string) error{
		"gate is a directory": func(path string) error {
			return errors.Join(os.Remove(path), os.Mkdir(path, 0o755))
		},
		"gate names no token": func(path string) error { return os.WriteFile(path, []byte("[Unit]\n"), 0o644) },
	}
	for name, gate := range gates {
		cases["kubelet stop/failed/"+name] = unfinished{point: "kubelet stop", gate: gate}
		cases["kubelet stop/agent stopped/"+name] = unfinished{point: "kubelet stop", stopped: true, gate: gate}
	}
	for caseName, tc := range cases {
		name, reached := tc.point, points[tc.point]
		stopped, restartFails := tc.stopped, tc.restartFails
		t.Run(caseName, func(t *testing.T) {
			root, store, record, now := kubeadmUpgradeFixture(t, "apply")
			writeTestFile(t, filepath.Join(root, apivip.OwnershipEnabledPath), "enabled\n")
			executor := newUpgradeExecutor(root, store)
			executor.Async = false
			executor.Now = func() time.Time { return now.Add(time.Minute) }
			executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }

			node := healthy
			var commands, snapshot []string
			stoppedRoot := t.TempDir()
			var atStop fakeUpgradeNode
			hit, kubeletStopped := false, false
			successful := successfulUpgradeTool(new([][]string))
			executor.RunTool = mountingTool(func(ctx context.Context, argv []string, started func(int)) ToolResult {
				command := strings.Join(argv, " ")
				if restartFails && hit && command == "systemctl restart kubelet.service" {
					return ToolResult{Err: errors.New("kubelet broken"), ExitStatus: 1}
				}
				node.apply(root, command)
				commands = append(commands, command)
				kubeletStopped = kubeletStopped || command == "systemctl stop kubelet.service"
				if !hit && reached(command, kubeletStopped) {
					hit = true
					if tc.gate != nil {
						if err := tc.gate(rootedRuntimePath(root, "/run/systemd/system/"+upgradeGateUnit)); err != nil {
							t.Fatal(err)
						}
					}
					if !stopped {
						return ToolResult{Err: errors.New("injected failure"), ExitStatus: 1}
					}
					// The disk and units as a stopped agent leaves them.
					if err := os.CopyFS(stoppedRoot, os.DirFS(root)); err != nil {
						t.Fatal(err)
					}
					atStop, snapshot = node, slices.Clone(commands)
					return ToolResult{Err: errors.New("stopped"), ExitStatus: 1}
				}
				return successful(ctx, argv, started)
			})
			if err := executor.Execute(context.Background(), record); err == nil {
				t.Fatal("Execute() error = nil")
			}
			if !hit {
				t.Fatalf("upgrade never reached %s: %v", name, commands)
			}

			if stopped {
				root, node = stoppedRoot, atStop
				commands = snapshot
				if _, err := os.Stat(rootedRuntimePath(root, "/run/systemd/system/"+upgradeGateUnit)); err != nil {
					t.Fatalf("stopped upgrade holds no gate: %v", err)
				}
				var err error
				store, err = operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
				if err != nil {
					t.Fatal(err)
				}
				restarted := newUpgradeExecutor(root, store)
				restarted.Now = executor.Now
				restarted.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
					command := strings.Join(argv, " ")
					if restartFails && command == "systemctl restart kubelet.service" {
						return ToolResult{Err: errors.New("kubelet broken"), ExitStatus: 1}
					}
					node.apply(root, command)
					return ToolResult{}
				}
				runStartupRepairs(root)
				restarted.releaseStoppedUpgrade(context.Background())
				if _, err := AuditStartup(store, executor.Now()); err != nil {
					t.Fatal(err)
				}
				mover, _ := newBootMover(t, root, "boot-1", "gen0")
				if err := recoverInterruptedOperations(mover, store, executor.Now(), nil); err != nil {
					t.Fatal(err)
				}
			}

			ended, err := store.Read(record.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			if !ended.Terminal {
				t.Fatalf("operation is not ended: %+v", ended)
			}
			wantReboot := restartFails || name == "activation"
			if reboot := strings.Contains(ended.NextAction, "katlctl node reboot"); reboot != wantReboot {
				t.Fatalf("next action = %q, want reboot guidance %v", ended.NextAction, wantReboot)
			}
			for _, name := range []string{kubeadmPeerConfigName, kubeletPeerConfigName} {
				if _, err := os.Stat(rootedRuntimePath(root, filepath.Join("/var/lib/katl/operations", record.OperationID, name))); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s remains: %v", name, err)
				}
			}
			if _, err := os.Stat(rootedRuntimePath(root, upgradeHandoffDropIn)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("API handoff remains: %v", err)
			}
			if !node.endpoint || !node.endpointWatcher {
				t.Fatalf("managed endpoint is not resumed: %+v", node)
			}
			if restartFails {
				return
			}
			if node != healthy {
				t.Fatalf("node = %+v, want kubelet running", node)
			}
			if _, err := os.Stat(rootedRuntimePath(root, "/run/systemd/system/"+upgradeGateUnit)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("kubelet gate remains: %v", err)
			}
		})
	}
}
