package scenarios

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/vmtest"
)

// runPreCNIKubernetesUpgradeProof upgrades a bootstrapped cluster that has no
// CNI: both nodes reach the target version, stay NotReady only for the missing
// network plugin, and do not reboot.
func runPreCNIKubernetesUpgradeProof(t *testing.T, ctx context.Context, smoke operationBackedSmokeRun, cpNode, workerNode vmtest.RunningInstalledRuntimeNode, cpAddress, workerAddress, kubeconfigPath, evidenceDir string, bootIDs map[string]string) error {
	repoRoot := katlRepoRoot(t)
	input, err := writeTwoNodeUpgradeInput(ctx, repoRoot, strings.TrimSpace(os.Getenv("KATL_VMTEST_KUBERNETES_UPGRADE_BUNDLE")), evidenceDir, cpAddress, workerAddress)
	if err != nil {
		return err
	}
	if err := assertNodesLackOnlyCNI(ctx, kubeconfigPath); err != nil {
		return fmt.Errorf("before the upgrade: %w", err)
	}

	katlctl := buildKatlctlCommand(t, ctx, repoRoot, input.contextPath)
	args := append([]string{"kubernetes", "upgrade", "--config", input.configPath, "--context-file", input.contextPath, "--timeout", "25m", "--output", "json"}, input.artifactArgs...)
	stdout, stderr, err := runProofKatlctl(ctx, katlctl, evidenceDir, "pre-cni-upgrade", args...)
	if err != nil {
		return fmt.Errorf("katlctl Kubernetes upgrade before CNI: %w: %s", err, stderr)
	}
	var report struct {
		Nodes []struct {
			Name   string `json:"name"`
			Result string `json:"result"`
			Phase  string `json:"phase"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(stdout, &report); err != nil {
		return fmt.Errorf("decode katlctl Kubernetes upgrade report: %w", err)
	}
	if len(report.Nodes) != 2 {
		return fmt.Errorf("upgrade report covers %d nodes, want 2: %s", len(report.Nodes), stdout)
	}
	for _, node := range report.Nodes {
		if node.Result != operation.ResultSucceeded || node.Phase != "healthy" {
			return fmt.Errorf("upgrade of %s = %s at %s", node.Name, node.Result, node.Phase)
		}
	}

	if err := verifyKubernetesVersions(ctx, kubeconfigPath, evidenceDir, input.targetVersion); err != nil {
		return err
	}
	if err := assertNodesLackOnlyCNI(ctx, kubeconfigPath); err != nil {
		return fmt.Errorf("after the upgrade: %w", err)
	}
	return assertNodeBootIDsUnchanged(ctx, bootIDs, cpNode, workerNode)
}

func assertNodesLackOnlyCNI(ctx context.Context, kubeconfigPath string) error {
	for _, name := range []string{"cp-1", "worker-1"} {
		output, err := kubectlOutput(ctx, kubeconfigPath, "get", "node", name, "-o", `jsonpath={.status.conditions[?(@.type=="Ready")].message}`)
		if err != nil {
			return err
		}
		if message := strings.TrimSpace(string(output)); !strings.Contains(message, "cni plugin not initialized") {
			return fmt.Errorf("%s Ready message = %q, want only the missing CNI", name, message)
		}
	}
	return nil
}
