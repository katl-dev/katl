package scenarios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/vmtest"
)

// runWorkerActivationRecovery damages the joined worker's only trusted
// configuration and repairs it with the commands its diagnostic names. The
// worker has to come back as the Kubernetes node it was, without rejoining.
func runWorkerActivationRecovery(t *testing.T, ctx context.Context, smoke operationBackedSmokeRun, contextPath string, worker vmtest.RunningInstalledRuntimeNode, address, kubeconfig string, bundle threeControlPlaneKubernetesPayloadBundle, cniFixture nodeCNIFixture) error {
	t.Helper()
	dir := filepath.Join(smoke.Result.RunDir, "worker-activation-recovery")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	configPath, err := writeWorkerReaddressConfig(smoke, dir, bundle, func(node *configbundle.SourceNode) {
		node.HostConfiguration.FileSets = configbundle.Some(map[string]configbundle.SourceHostConfigurationFileSet{
			"recovery": {Files: []manifest.HostConfigurationFile{{Path: "/etc/sysctl.d/80-katl-vmtest-recovery.conf", Content: new("net.ipv4.ip_forward = 1\n")}}},
		})
	})
	if err != nil {
		return err
	}
	nodeUID := func() (string, error) {
		output, err := kubectlOutput(ctx, kubeconfig, "get", "node", "worker-1", "-o", "jsonpath={.metadata.uid}")
		return strings.TrimSpace(string(output)), err
	}
	joined, err := nodeUID()
	if err != nil || joined == "" {
		return fmt.Errorf("read joined worker UID %q: %w", joined, err)
	}
	status, err := readAgentNodeStatus(ctx, "worker-1", address)
	if err != nil {
		return err
	}
	failed := status.GetCurrentGenerationId()
	hostname := "/var/lib/katl/generations/" + failed + "/confext/etc/hostname"
	original, err := readNodeFile(ctx, worker, hostname, 4<<10)
	if err != nil {
		return fmt.Errorf("read %s: %w", hostname, err)
	}
	if err := writeNodeFile(ctx, worker, hostname, append(original, "tampered\n"...), 0o644, false); err != nil {
		return fmt.Errorf("damage %s: %w", hostname, err)
	}
	if err := rebootIntoGeneration(ctx, worker, failed); err != nil {
		return err
	}

	katlctl := buildKatlctlCommand(t, ctx, katlRepoRoot(t), contextPath)
	type nodeStatus struct {
		Health               string `json:"health"`
		BootHealthDiagnostic string `json:"bootHealthDiagnostic"`
	}
	awaitHealth := func(name, want string) (nodeStatus, error) {
		return vmtest.AwaitState(ctx, 5*time.Minute, 2*time.Second, func(ctx context.Context) (nodeStatus, bool, error) {
			var got nodeStatus
			stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, name, "node", "status", "worker-1", "--output", "json")
			if err != nil {
				return got, false, fmt.Errorf("%w: %s", err, stderr)
			}
			err = json.Unmarshal(stdout, &got)
			return got, err == nil && got.Health == want, err
		})
	}
	broken, err := awaitHealth("status-failed", "failed")
	if err != nil {
		return fmt.Errorf("worker did not report failed activation: %+v: %w", broken, err)
	}
	if !strings.Contains(broken.BootHealthDiagnostic, "--mode next-boot") {
		return errors.New("failed activation diagnostic names no in-place repair: " + broken.BootHealthDiagnostic)
	}

	for _, step := range []struct {
		name string
		args []string
	}{
		{"apply", []string{"cluster", "apply", "--config", configPath, "--node", "worker-1", "--mode", "next-boot"}},
		{"reboot", []string{"node", "reboot", "worker-1", "--config", configPath}},
	} {
		if _, stderr, err := runProofKatlctl(ctx, katlctl, dir, step.name, step.args...); err != nil {
			return fmt.Errorf("%s: %w: %s", step.name, err, stderr)
		}
	}
	if repaired, err := awaitHealth("status-repaired", "OK"); err != nil {
		return fmt.Errorf("worker did not recover: %+v: %w", repaired, err)
	}
	if err := activateNodeCNIFixture(ctx, worker, cniFixture); err != nil {
		return err
	}
	if _, err := waitForKubectlNodes(ctx, kubeconfig, filepath.Join(dir, "kubectl-nodes.txt"), 5*time.Minute, "node/cp-1", "node/worker-1"); err != nil {
		return err
	}
	if got, err := nodeUID(); err != nil || got != joined {
		return fmt.Errorf("worker UID = %q, want %q from before the repair: %w", got, joined, err)
	}
	return nil
}
