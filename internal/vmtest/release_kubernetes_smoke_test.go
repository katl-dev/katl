package vmtest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/installer/katlosimage"
)

// TestReleaseKubernetesUpgradeRollback bootstraps Kubernetes on the previous
// release, which merges the payload, upgrades the node to the candidate, which
// mounts it, and selects the previous generation again. The generation record
// and the bundle are the previous release's throughout.
func TestReleaseKubernetesUpgradeRollback(t *testing.T) {
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	candidate := os.Getenv("KATL_VMTEST_RELEASE_DIR")
	previous := os.Getenv("KATL_VMTEST_PREVIOUS_RELEASE_DIR")
	if candidate == "" || previous == "" {
		t.Skip("set KATL_VMTEST_RELEASE_DIR and KATL_VMTEST_PREVIOUS_RELEASE_DIR")
	}
	_, metadata := releaseImage(t, previous, katlosimage.RoleInstall, "install")
	target, targetMetadata := releaseImage(t, candidate, katlosimage.RoleUpgrade, "upgrade")

	runReleaseJourney(t, "release-kubernetes-upgrade", previous, releaseKatlctl(t, candidate), func(j *releaseJourney) error {
		config := filepath.Join(j.result.RunDir, "katlctl", "kubernetes-cluster.yaml")
		if err := writeBootstrapConfig(j.installed, j.address, config); err != nil {
			return err
		}
		j.cli("bootstrap", "cluster", "bootstrap", "--config", config, "--init-node", "cp-1",
			"--kubeconfig-out", filepath.Join(j.result.RunDir, "katlctl", "kubeconfig"))

		// The API server answers and the kubelet runs from the payload the way
		// this release provides it.
		kubernetesRuns := func(stage string, mounted bool) error {
			text, err := j.observe("for i in $(seq 12); do systemctl is-active --quiet kubelet.service && kubectl --kubeconfig /etc/kubernetes/admin.conf get --raw=/readyz 2>/dev/null && break; sleep 1; done; echo; readlink -f /proc/$(systemctl show kubelet.service -p MainPID --value)/exe")
			if err != nil {
				return fmt.Errorf("%s: Kubernetes does not run: %w", stage, err)
			}
			ready, binary, _ := strings.Cut(text, "\n")
			want := "/usr/bin/kubelet"
			if mounted {
				want = "/run/katl/extensions/kubernetes/"
			}
			if ready != "ok" || !strings.HasPrefix(binary, want) {
				return fmt.Errorf("%s: API server = %q, kubelet runs from %q, want %s", stage, ready, binary, want)
			}
			if !mounted {
				return nil
			}
			options, err := j.observe("findmnt --noheadings --output OPTIONS --mountpoint \"$(readlink /run/katl/kubernetes)\"; test ! -e /run/extensions/kubernetes.raw && test ! -e /run/extensions/katl-kubernetes.raw")
			if err != nil {
				return fmt.Errorf("%s: payload mount: %w", stage, err)
			}
			for _, option := range []string{"ro", "nodev", "nosuid"} {
				if !strings.Contains(","+options+",", ","+option+",") {
					return fmt.Errorf("%s: payload mount options = %q, want %s", stage, options, option)
				}
			}
			return nil
		}
		enrollment := filepath.Join(j.result.RunDir, "katlctl", "enrollment", "cluster.yaml")
		// Bootstrap promotes its generation without booting it, so boot it
		// once to make it the one to return to.
		j.cli("bootstrap-reboot", "node", "reboot", "cp-1", "--config", enrollment, "--timeout", "5m")
		if err := j.healthy(metadata); err != nil {
			return err
		}
		if err := kubernetesRuns("bootstrapped", false); err != nil {
			return err
		}
		original, err := j.selection()
		if err != nil {
			return err
		}

		j.cli("upgrade", "node", "upgrade", "cp-1", "--config", enrollment, "--artifact", target,
			"--flavour", first(targetMetadata.Flavour, "standard"), "--timeout", "10m")
		if err := j.healthy(targetMetadata); err != nil {
			return err
		}
		if err := kubernetesRuns("upgraded", true); err != nil {
			return err
		}

		j.cli("rollback-select", "node", "generations", "select", original.BootedGenerationID, "cp-1")
		j.cli("rollback-reboot", "node", "reboot", "cp-1", "--timeout", "5m")
		if err := j.healthy(metadata); err != nil {
			return err
		}
		return kubernetesRuns("rolled back", false)
	})
}

// writeBootstrapConfig writes the installed config with the node's address as
// its management address and as the control-plane endpoint, which the test
// network does not resolve by name.
func writeBootstrapConfig(installed, address, out string) error {
	data, err := os.ReadFile(installed)
	if err != nil {
		return err
	}
	var config map[string]any
	if err := yaml.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("installed config: %w", err)
	}
	spec, _ := config["spec"].(map[string]any)
	nodes, _ := spec["nodes"].([]any)
	if spec == nil || len(nodes) != 1 {
		return fmt.Errorf("installed config %s does not describe one node", installed)
	}
	node, _ := nodes[0].(map[string]any)
	node["management"] = map[string]any{"address": address}
	spec["controlPlaneEndpoint"] = map[string]any{"host": address, "port": 6443}
	desired, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(out, desired, 0o600)
}
