package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

const (
	flannelRelease   = "v0.28.10"
	flannelManifest  = "https://github.com/flannel-io/flannel/releases/download/" + flannelRelease + "/kube-flannel.yml"
	flannelNamespace = "kube-flannel"
	flannelConfigMap = "kube-flannel-cfg"
	flannelDaemonSet = "daemonset/kube-flannel-ds"
)

func newWorldBootstrapCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	var noCNI bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Bootstrap installed world nodes and wait for Kubernetes networking",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if timeout <= 0 {
				return fmt.Errorf("--cni-timeout must be positive")
			}
			manager, err := loadInstallerManager(stdout, stderr)
			if err != nil {
				return err
			}
			if _, err := manager.requireWorld(); err != nil {
				return err
			}
			return manager.bootstrapWorld(ctx, noCNI, timeout)
		},
	}
	cmd.Flags().BoolVar(&noCNI, "no-cni", false, "bootstrap without installing Flannel or waiting for nodes to become Ready")
	cmd.Flags().DurationVar(&timeout, "cni-timeout", 5*time.Minute, "timeout per stage for Flannel setup and the node readiness wait")
	return cmd
}

func (manager installerManager) bootstrapWorld(ctx context.Context, noCNI bool, timeout time.Duration) error {
	kubeconfig := filepath.Join(manager.worldDir(), "kubeconfig")
	if err := manager.runKatlctl(ctx, io.Discard, "cluster", "bootstrap", "--config", manager.clusterConfigPath(), "--kubeconfig-out", kubeconfig, "--output", "json"); err != nil {
		return fmt.Errorf("bootstrap world: %w", err)
	}
	fmt.Fprintf(manager.stdout, "World kubeconfig: %s\n", kubeconfig)
	if noCNI {
		return nil
	}

	installCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := manager.installFlannel(installCtx, kubeconfig); err != nil {
		return fmt.Errorf("%w; resolve the Flannel setup error, then rerun katldev world bootstrap", err)
	}
	cancel()

	// Let kubectl's own deadline report which node is still waiting.
	waitCtx, cancelWait := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancelWait()
	fmt.Fprintln(manager.stderr, "Waiting for all Kubernetes nodes to become Ready.")
	if err := manager.worldKubectl(waitCtx, kubeconfig, manager.stdout, "wait", "--for=condition=Ready", "nodes", "--all", "--timeout="+timeout.String()); err != nil {
		return fmt.Errorf("wait for world nodes: %w; run kubectl --kubeconfig %q get nodes and inspect Flannel pods in namespace %s, then rerun katldev world bootstrap", err, kubeconfig, flannelNamespace)
	}
	return nil
}

func (manager installerManager) installFlannel(ctx context.Context, kubeconfig string) error {
	var config bytes.Buffer
	if err := manager.worldKubectl(ctx, kubeconfig, &config, "-n", "kube-system", "get", "configmap", "kubeadm-config", "-o", "jsonpath={.data.ClusterConfiguration}"); err != nil {
		return fmt.Errorf("read live kubeadm ClusterConfiguration: %w", err)
	}
	var kubeadm struct {
		Networking struct {
			PodSubnet string `yaml:"podSubnet"`
		}
	}
	if err := yaml.Unmarshal(config.Bytes(), &kubeadm); err != nil {
		return fmt.Errorf("decode live kubeadm ClusterConfiguration: %w", err)
	}
	subnet, err := netip.ParsePrefix(kubeadm.Networking.PodSubnet)
	if err != nil || !subnet.Addr().Is4() {
		return fmt.Errorf("kubeadm podSubnet %q must be a single IPv4 CIDR for the default Flannel setup; use --no-cni to configure networking yourself", kubeadm.Networking.PodSubnet)
	}
	subnet = subnet.Masked()

	fmt.Fprintf(manager.stderr, "Installing Flannel %s for pod network %s.\n", flannelRelease, subnet)
	if err := manager.worldKubectl(ctx, kubeconfig, manager.stdout, "apply", "-f", flannelManifest); err != nil {
		return fmt.Errorf("apply Flannel release manifest %s: %w", flannelManifest, err)
	}
	config.Reset()
	if err := manager.worldKubectl(ctx, kubeconfig, &config, "-n", flannelNamespace, "get", "configmap", flannelConfigMap, "-o", `jsonpath={.data.net-conf\.json}`); err != nil {
		return fmt.Errorf("read Flannel network configuration: %w", err)
	}
	var network map[string]json.RawMessage
	if err := json.Unmarshal(config.Bytes(), &network); err != nil {
		return fmt.Errorf("decode Flannel network configuration: %w", err)
	}
	var configured string
	if err := json.Unmarshal(network["Network"], &configured); err != nil {
		return fmt.Errorf("decode Flannel Network: %w", err)
	}
	if configured == subnet.String() {
		return nil
	}

	// Flannel reads its Network at startup, so recycle the pods once the
	// ConfigMap agrees with kubeadm.
	network["Network"], _ = json.Marshal(subnet.String())
	settings, err := json.Marshal(network)
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]string{"net-conf.json": string(settings)}})
	if err != nil {
		return err
	}
	if err := manager.worldKubectl(ctx, kubeconfig, manager.stdout, "-n", flannelNamespace, "patch", "configmap", flannelConfigMap, "--type=merge", "-p", string(patch)); err != nil {
		return fmt.Errorf("set Flannel pod network to %s: %w", subnet, err)
	}
	if err := manager.worldKubectl(ctx, kubeconfig, manager.stdout, "-n", flannelNamespace, "rollout", "restart", flannelDaemonSet); err != nil {
		return fmt.Errorf("restart Flannel after setting pod network %s: %w", subnet, err)
	}
	if err := manager.worldKubectl(ctx, kubeconfig, manager.stdout, "-n", flannelNamespace, "rollout", "status", flannelDaemonSet); err != nil {
		return fmt.Errorf("wait for Flannel to load pod network %s: %w; inspect nodes and pods with kubectl --kubeconfig %q -n %s get pods -o wide", subnet, err, kubeconfig, flannelNamespace)
	}
	return nil
}

func (manager installerManager) worldKubectl(ctx context.Context, kubeconfig string, stdout io.Writer, args ...string) error {
	var stderr bytes.Buffer
	err := manager.run(ctx, manager.repoRoot, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...), nil, stdout, &stderr)
	if message := strings.TrimSpace(stderr.String()); message != "" {
		message = inventory.Redact(message)
		if err != nil {
			return fmt.Errorf("%s: %w", message, err)
		}
		fmt.Fprintln(manager.stderr, message)
	}
	return err
}
