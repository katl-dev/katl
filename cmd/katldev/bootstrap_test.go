package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWorldBootstrapNetworking(t *testing.T) {
	for _, tc := range []struct {
		name      string
		subnet    string
		noCNI     bool
		waitError bool
	}{
		{name: "default subnet", subnet: "10.244.0.0/16"},
		{name: "custom subnet", subnet: "172.20.0.0/16"},
		{name: "skip CNI", noCNI: true},
		{name: "node stays unready", subnet: "10.244.0.0/16", waitError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var progress bytes.Buffer
			manager := installerManager{repoRoot: t.TempDir(), stdout: io.Discard, stderr: &progress}
			kubeconfig := filepath.Join(manager.repoRoot, "_build", "katldev", "world", "kubeconfig")
			var bootstrapped, applied, patched, restarted, rolledOut, waited bool
			manager.run = func(_ context.Context, dir, name string, args, env []string, stdout, stderr io.Writer) error {
				if dir != manager.repoRoot {
					t.Fatalf("command outside world checkout: %s", dir)
				}
				if name == "go" {
					want := []string{"run", "./cmd/katlctl", "cluster", "bootstrap", "--config", manager.clusterConfigPath(), "--kubeconfig-out", kubeconfig, "--output", "json"}
					if !reflect.DeepEqual(args, want) || !slices.Contains(env, "KATLCTL_CONFIG="+manager.katlctlConfigPath()) {
						t.Fatalf("bootstrap command: %v with env %v", args, env)
					}
					bootstrapped = true
					return nil
				}
				if tc.noCNI || !bootstrapped || name != "kubectl" || len(args) < 3 || args[0] != "--kubeconfig" || args[1] != kubeconfig {
					t.Fatalf("unexpected command after bootstrap: %s %v", name, args)
				}
				args = args[2:]
				switch {
				case slices.Contains(args, "kubeadm-config"):
					fmt.Fprintf(stdout, "networking:\n  podSubnet: %s\n", tc.subnet)
				case args[0] == "apply":
					want := []string{"apply", "-f", "https://github.com/flannel-io/flannel/releases/download/" + flannelRelease + "/kube-flannel.yml"}
					if !reflect.DeepEqual(args, want) {
						t.Fatalf("apply command = %v, want %v", args, want)
					}
					applied = true
				case slices.Contains(args, "patch"):
					var patch struct{ Data map[string]string }
					if err := json.Unmarshal([]byte(args[len(args)-1]), &patch); err != nil {
						t.Fatal(err)
					}
					var network struct {
						Network string
						Backend struct{ Type string }
					}
					if err := json.Unmarshal([]byte(patch.Data["net-conf.json"]), &network); err != nil {
						t.Fatal(err)
					}
					if network.Network != tc.subnet || network.Backend.Type != "vxlan" {
						t.Fatalf("Flannel network patch = %+v", network)
					}
					patched = true
				case slices.Contains(args, "restart"):
					if !patched {
						t.Fatal("Flannel restarted before its network was patched")
					}
					restarted = true
				case slices.Contains(args, "rollout") && slices.Contains(args, "status"):
					if !restarted {
						t.Fatal("Flannel rollout checked before restart")
					}
					rolledOut = true
				case slices.Contains(args, "kube-flannel-cfg"):
					fmt.Fprint(stdout, `{"Network":"10.244.0.0/16","Backend":{"Type":"vxlan"}}`)
				case args[0] == "wait":
					if !applied || restarted != rolledOut || !slices.Contains(args, "--for=condition=Ready") || !slices.Contains(args, "--all") {
						t.Fatalf("readiness wait = %v (Flannel applied: %t)", args, applied)
					}
					waited = true
					if tc.waitError {
						fmt.Fprintln(stderr, "error: timed out waiting for the condition on nodes/worker-1")
						return errors.New("exit status 1")
					}
				default:
					t.Fatalf("unexpected kubectl arguments: %v", args)
				}
				return nil
			}

			err := manager.bootstrapWorld(t.Context(), tc.noCNI, time.Minute)
			if tc.waitError {
				if err == nil || !strings.Contains(err.Error(), "nodes/worker-1") || !strings.Contains(err.Error(), "rerun katldev world bootstrap") {
					t.Fatalf("readiness error = %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			custom := tc.subnet == "172.20.0.0/16"
			if !bootstrapped || (!tc.noCNI && !waited) || patched != custom || rolledOut != custom {
				t.Fatalf("bootstrapped=%t waited=%t patched=%t rolledOut=%t", bootstrapped, waited, patched, rolledOut)
			}
		})
	}
}
