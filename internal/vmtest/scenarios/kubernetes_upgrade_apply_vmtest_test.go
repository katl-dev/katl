package scenarios

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// verifyApplyAfterKubernetesUpgrade proves that an upgraded cluster accepts
// its next configuration change. The configuration at configPath names the
// version the upgrade installed but need not match the installed host
// configuration, so the plan may carry host changes. It must not carry a
// Kubernetes one. The two-node journey installs from manifests, so its upgrade
// ClusterConfig selects different kubeadm inputs and cannot make this check. A generation that kept the source version in
// its stored kubeadm input would plan a kubeadm-config change nobody made, and
// the first apply would refuse to stage a host change as next-boot beside it.
func verifyApplyAfterKubernetesUpgrade(ctx context.Context, katlctl katlctlRunner, dir, configPath string, nodes int) error {
	planned, err := applyAfterKubernetesUpgrade(ctx, katlctl, dir, "post-upgrade-plan", configPath, "--plan")
	if err != nil {
		return err
	}
	if len(planned.NodePlans) != nodes {
		return fmt.Errorf("post-upgrade plan covers %d nodes, want %d", len(planned.NodePlans), nodes)
	}
	for _, plan := range planned.NodePlans {
		if slices.Contains(plan.ChangedDomains, "kubeadm-config") {
			return fmt.Errorf("post-upgrade plan changes the kubeadm config of %s (domains %v)", plan.Node, plan.ChangedDomains)
		}
	}

	source, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	const hostFile = "  defaults:\n    hostConfiguration:\n      fileSets:\n        post-upgrade:\n          files:\n            - path: /etc/katl-vmtest-post-upgrade.conf\n              content: |\n                post-upgrade\n"
	changed := strings.Replace(string(source), "  defaults:\n", hostFile, 1)
	if changed == string(source) {
		return fmt.Errorf("upgrade ClusterConfig has no defaults to extend")
	}
	changedPath := filepath.Join(dir, "cluster-post-upgrade.yaml")
	if err := os.WriteFile(changedPath, []byte(changed), 0o600); err != nil {
		return err
	}
	applied, err := applyAfterKubernetesUpgrade(ctx, katlctl, dir, "post-upgrade-apply", changedPath, "--mode", "next-boot")
	if err != nil {
		return err
	}
	if applied.Result != "succeeded" || len(applied.StagedNodes) != nodes {
		return fmt.Errorf("post-upgrade next-boot apply result %q staged %v, want succeeded on %d nodes", applied.Result, applied.StagedNodes, nodes)
	}
	for _, plan := range applied.NodePlans {
		if plan.ApplyMode != "next-boot" || !slices.Contains(plan.ChangedDomains, "host-configuration") {
			return fmt.Errorf("post-upgrade apply plans %s as %s with domains %v, want next-boot host-configuration only", plan.Node, plan.ApplyMode, plan.ChangedDomains)
		}
	}
	return nil
}

type postUpgradeApplyReport struct {
	Result      string   `json:"result"`
	StagedNodes []string `json:"stagedNodes"`
	NodePlans   []struct {
		Node           string   `json:"node"`
		ApplyMode      string   `json:"applyMode"`
		NoChanges      bool     `json:"noChanges"`
		ChangedDomains []string `json:"changedDomains"`
	} `json:"nodePlans"`
}

func applyAfterKubernetesUpgrade(ctx context.Context, katlctl katlctlRunner, dir, name, configPath string, flags ...string) (postUpgradeApplyReport, error) {
	args := append([]string{"cluster", "apply", "--config", configPath, "--output", "json"}, flags...)
	stdout, stderr, err := runProofKatlctl(ctx, katlctl, dir, name, args...)
	if err != nil {
		return postUpgradeApplyReport{}, fmt.Errorf("%s: %w: %s", name, err, stderr)
	}
	var report postUpgradeApplyReport
	if err := json.Unmarshal(stdout, &report); err != nil {
		return postUpgradeApplyReport{}, fmt.Errorf("%s: decode report: %w: %s", name, err, stdout)
	}
	return report, nil
}
