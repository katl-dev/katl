package agent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
)

// A Kubernetes upgrade is supported before a CNI is installed, and must not
// leave a node that had pod networking without it.
func TestKubeadmUpgradeNodeHealth(t *testing.T) {
	const ignored = "--ignore-preflight-errors=CreateJob,ControlPlaneNodesReady"
	nodes := func(message string) string {
		ready := `{"status":{"conditions":[{"type":"Ready","status":"True","reason":"KubeletReady"}]}}`
		pending := `{"status":{"conditions":[{"type":"Ready","status":"False","reason":"KubeletNotReady","message":"` + message + `"}]}}`
		return `{"items":[` + ready + `,` + pending + `]}`
	}
	for _, tc := range []struct {
		name          string
		role          string
		before, after bool // whether the node has a CNI
		controlPlanes string
		wantIgnored   bool
		wantFailure   bool
	}{
		{name: "no CNI", role: "apply", controlPlanes: nodes(missingCNINodeMessage), wantIgnored: true},
		{name: "CNI installed during upgrade", role: "apply", after: true, controlPlanes: nodes(missingCNINodeMessage), wantIgnored: true},
		{name: "CNI lost", role: "apply", before: true, controlPlanes: `{"items":[]}`, wantFailure: true},
		{name: "another control plane broken", role: "apply", before: true, after: true, controlPlanes: nodes("PLEG is not healthy")},
		{name: "worker without CNI", role: "worker"},
		{name: "external worker without CNI", role: "external-worker"},
		{name: "external worker loses CNI", role: "external-worker", before: true, wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root, store, record, now := kubeadmUpgradeFixture(t, tc.role)
				executor := newUpgradeExecutor(root, store)
				executor.Async = false
				executor.Now = func() time.Time { return now.Add(time.Minute) }
				executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
				executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
				var commands [][]string
				successful := successfulUpgradeTool(&commands)
				restarted := false
				executor.RunTool = mountingTool(func(ctx context.Context, argv []string, started func(int)) ToolResult {
					restarted = restarted || strings.Join(argv, " ") == "systemctl restart kubelet.service"
					cni := tc.before
					if restarted {
						cni = tc.after
					}
					node, cri := configPendingNode, configPendingCRI
					if cni {
						node, cri = configReadyNode, configReadyCRI
					}
					if argv[0] == "/usr/bin/crictl" {
						return ToolResult{Stdout: []byte(cri)}
					}
					if slices.Contains(argv, "nodes") {
						return ToolResult{Stdout: []byte(tc.controlPlanes)}
					}
					if index := slices.Index(argv, "node"); index >= 0 && argv[len(argv)-1] == "json" {
						return ToolResult{Stdout: []byte(strings.ReplaceAll(node, "worker-1", argv[index+1]))}
					}
					if slices.Contains(argv, "--raw=/version") {
						return ToolResult{Stdout: []byte(`{"gitVersion":"v1.36.2"}`)}
					}
					return successful(ctx, argv, started)
				})

				err := executor.Execute(context.Background(), record)

				completed, readErr := store.Read(record.OperationID)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if tc.wantFailure {
					if completed.Result != operation.ResultFailedNeedsRepair || !strings.Contains(completed.FailureReason, "cni plugin not initialized") {
						t.Fatalf("operation = %s %q (%v), want failure naming the missing CNI", completed.Result, completed.FailureReason, err)
					}
					return
				}
				if err != nil || completed.Result != operation.ResultSucceeded {
					t.Fatalf("operation = %s %q (%v), want success", completed.Result, completed.FailureReason, err)
				}
				if tc.role != "apply" {
					return
				}
				planned := false
				for _, argv := range commands {
					if !slices.Contains(argv, "upgrade") {
						continue
					}
					planned = true
					if slices.Contains(argv, ignored) != tc.wantIgnored {
						t.Errorf("kubeadm upgrade arguments = %v, want %s present: %v", argv, ignored, tc.wantIgnored)
					}
				}
				if !planned {
					t.Fatalf("kubeadm upgrade never ran: %v", commands)
				}
			})
		})
	}
}
