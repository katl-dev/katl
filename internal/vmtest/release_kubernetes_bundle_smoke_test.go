package vmtest

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
)

// TestReleaseKubernetesBundle runs published Kubernetes bundles on a release
// with that release's own katlctl: it upgrades a control plane from the source
// version, by default the one `config init` writes, to the target. A bundle
// reference names a candidate that no version selects yet; it is also
// bootstrapped directly.
func TestReleaseKubernetesBundle(t *testing.T) {
	if !DefaultOptions().Enabled {
		t.Skip("run with scripts/vmtest-run")
	}
	release := os.Getenv("KATL_VMTEST_BUNDLE_RELEASE_DIR")
	target := os.Getenv("KATL_VMTEST_BUNDLE_VERSION")
	if release == "" || target == "" {
		t.Skip("set KATL_VMTEST_BUNDLE_RELEASE_DIR and KATL_VMTEST_BUNDLE_VERSION")
	}
	source := cmp.Or(os.Getenv("KATL_VMTEST_BUNDLE_SOURCE_VERSION"), configbundle.DefaultKubernetesVersion)
	bundle := os.Getenv("KATL_VMTEST_BUNDLE_REF")

	if bundle != "" || source == target {
		t.Run("bootstrap", func(t *testing.T) {
			runReleaseKubernetes(t, "release-kubernetes-bootstrap", release, func(k *releaseCluster) error {
				return k.bootstrap(target, bundle)
			})
		})
	}
	if source == target {
		return
	}
	t.Run("upgrade", func(t *testing.T) {
		runReleaseKubernetes(t, "release-kubernetes-bundle-upgrade", release, func(k *releaseCluster) error {
			if err := k.bootstrap(source, ""); err != nil {
				return err
			}
			return k.upgrade(target, bundle)
		})
	})
}

// releaseCluster is the single control plane of a release journey.
type releaseCluster struct {
	*releaseJourney
}

func runReleaseKubernetes(t *testing.T, name, release string, journey func(*releaseCluster) error) {
	t.Helper()
	runReleaseJourney(t, name, release, releaseKatlctl(t, release), func(j *releaseJourney) error {
		_, metadata := releaseImage(t, release, katlosimage.RoleInstall, "install")
		if err := j.healthy(metadata); err != nil {
			return err
		}
		return journey(&releaseCluster{j})
	})
}

// config writes the installed config selecting version.
func (k *releaseCluster) config(version string) (string, error) {
	path := filepath.Join(k.result.RunDir, "katlctl", "kubernetes-"+version+".yaml")
	if err := writeBootstrapConfig(k.installed, k.address, path); err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var config map[string]any
	if err := yaml.Unmarshal(data, &config); err != nil {
		return "", err
	}
	spec, _ := config["spec"].(map[string]any)
	kubernetes, ok := spec["kubernetes"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("installed config %s selects no Kubernetes version", k.installed)
	}
	kubernetes["version"] = version
	desired, err := yaml.Marshal(config)
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, desired, 0o600)
}

func (k *releaseCluster) bootstrap(version, bundle string) error {
	config, err := k.config(version)
	if err != nil {
		return err
	}
	args := []string{"cluster", "bootstrap", "--config", config, "--init-node", "cp-1",
		"--kubeconfig-out", filepath.Join(k.result.RunDir, "katlctl", "kubeconfig")}
	if bundle != "" {
		args = append(args, "--kubernetes-bundle", bundle)
	}
	k.cli("bootstrap", args...)

	// Katl installs no CNI, and a node without one never becomes Ready.
	const cni = `{"cniVersion":"1.0.0","name":"vmtest","plugins":[{"type":"bridge","bridge":"cni0","isGateway":true,"ipam":{"type":"host-local","ranges":[[{"subnet":"10.244.0.0/24"}]]}}]}`
	if _, err := releaseSSHInput(k.ctx, time.Minute, k.key, k.address, "cat > /var/lib/katl/kubernetes/cni/net.d/10-vmtest.conflist", strings.NewReader(cni)); err != nil {
		return fmt.Errorf("write CNI configuration: %w", err)
	}
	return k.runs("bootstrapped", version, bundle)
}

func (k *releaseCluster) upgrade(version, bundle string) error {
	config, err := k.config(version)
	if err != nil {
		return err
	}
	args := []string{"kubernetes", "upgrade", "--config", config}
	if bundle != "" {
		args = append(args, "--bundle", bundle)
	}
	k.cli("kubernetes-upgrade", args...)
	return k.runs("upgraded", version, bundle)
}

// runs requires the API server and the Ready node to report version, and the
// node to have recorded the bundle.
func (k *releaseCluster) runs(stage, version, bundle string) error {
	const kubectl = "kubectl --kubeconfig /etc/kubernetes/admin.conf "
	if _, err := releaseSSHInput(k.ctx, 5*time.Minute, k.key, k.address, kubectl+"wait --for=condition=Ready node/cp-1 --timeout=4m", nil); err != nil {
		return fmt.Errorf("%s: node is not Ready: %w", stage, err)
	}
	server, err := k.observe(kubectl + "version -o jsonpath={.serverVersion.gitVersion}")
	if err != nil || server != version {
		return fmt.Errorf("%s: API server version = %q, want %s: %v", stage, server, version, err)
	}
	kubelet, err := k.observe(kubectl + "get node cp-1 -o jsonpath={.status.nodeInfo.kubeletVersion}")
	if err != nil || kubelet != version {
		return fmt.Errorf("%s: kubelet version = %q, want %s: %v", stage, kubelet, version, err)
	}
	if bundle == "" {
		return nil
	}
	_, digest, ok := strings.Cut(bundle, "@")
	if !ok {
		return fmt.Errorf("bundle %q names no digest", bundle)
	}
	records, err := k.observe("grep -rl " + digest + " /var/lib/katl || true")
	if err != nil || records == "" {
		return fmt.Errorf("%s: no generation records bundle %s: %v", stage, digest, err)
	}
	k.t.Logf("%s: bundle recorded in %s", stage, records)
	return nil
}
