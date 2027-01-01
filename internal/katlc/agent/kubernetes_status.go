package agent

import (
	"context"
	"errors"
	"fmt"
	"github.com/katl-dev/katl/internal/installer"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

const kubernetesStatusProbeTimeout = 5 * time.Second

// nodeKubernetesStatus reports the node's Kubernetes enrollment. A non-empty
// activationFailure is boot health's reason that the selected generation is not
// active. The hostname comes from that generation's configuration, so the node
// name then comes from the kubelet's client certificate, or is omitted if that
// cannot be read, and no probe that needs the configuration runs.
func nodeKubernetesStatus(ctx context.Context, root string, run ToolRunner, activationFailure string) (report *agentapi.KubernetesStatus, err error) {
	defer func() {
		if report != nil {
			if intent, _, readErr := installer.ReadClusterIntent(root); readErr == nil && intent.Kubernetes.External {
				report.ExternalEndpoint = intent.Inventory.ControlPlaneEndpoint
			}
		}
	}()
	kubeletConfig := rootedRuntimePath(root, "/etc/kubernetes/kubelet.conf")
	if _, err := os.Stat(kubeletConfig); errors.Is(err, os.ErrNotExist) {
		return &agentapi.KubernetesStatus{State: "not-configured"}, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect kubelet configuration: %w", err)
	}

	var nodeName string
	if activationFailure == "" {
		if nodeName, err = kubernetesNodeName(root); err != nil {
			return nil, err
		}
	} else {
		nodeName = certifiedNodeName(root)
	}
	report = &agentapi.KubernetesStatus{
		State:    "waiting-for-kubelet",
		Role:     "worker",
		NodeName: nodeName,
	}
	adminConfig := rootedRuntimePath(root, "/etc/kubernetes/admin.conf")
	if info, statErr := os.Stat(adminConfig); statErr == nil && !info.IsDir() {
		report.Role = "control-plane"
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect control-plane configuration: %w", statErr)
	}
	certificate, hasCertificate := soonestKubeadmCertificate(root)
	if hasCertificate {
		report.CertificateExpiry = certificate.report()
	}
	// The node clock is the one TLS peers on this node validate against.
	kubectlFailure := func(reason string) string {
		if hasCertificate && !time.Now().Before(certificate.notAfter) {
			return fmt.Sprintf("certificate %s expired at %s; %s", certificate.name, certificate.notAfter.UTC().Format(time.RFC3339), certificateRenewalHint)
		}
		return reason
	}

	if run == nil {
		return nil, fmt.Errorf("Kubernetes status runner is not configured")
	}
	_, report.KubeletActive = kubernetesStatusCommand(ctx, run, []string{"/usr/bin/systemctl", "is-active", "--quiet", "kubelet.service"}, false)
	if activationFailure != "" {
		report.FailureReason = activationFailure
		return report, nil
	}
	if !report.KubeletActive {
		report.FailureReason = "kubelet is not active"
		return report, nil
	}

	if report.Role == "control-plane" {
		commands, err := localControlPlaneHealthCommands(root, nodeName, kubernetesStatusProbeTimeout)
		if err != nil {
			report.State = "waiting-for-control-plane"
			report.FailureReason = err.Error()
			return report, nil
		}
		for _, command := range commands {
			if _, ok := kubernetesStatusCommand(ctx, run, command, false); !ok {
				report.State = "waiting-for-control-plane"
				report.FailureReason = kubectlFailure("local Kubernetes API or control-plane pods are not ready")
				return report, nil
			}
		}
		report.ControlPlaneComponentsReady = true
	}

	readConfig := kubeletConfig
	if report.Role == "control-plane" {
		readConfig = adminConfig
	}
	readyState, ok := kubernetesStatusCommand(ctx, run, []string{
		"/usr/bin/kubectl", "--kubeconfig", readConfig,
		"get", "node", nodeName,
		"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`,
	}, true)
	if !ok || !strings.EqualFold(strings.TrimSpace(readyState), "true") {
		report.State = "waiting-for-node"
		report.FailureReason = "Kubernetes node " + nodeName + " is not Ready"
		if !ok {
			report.FailureReason = kubectlFailure(report.FailureReason)
		}
		return report, nil
	}
	report.NodeReady = true
	report.State = "ready"
	return report, nil
}

// certifiedNodeName is the Node the kubelet authenticates as, which the cluster
// issued at join and which lives on the state volume, outside any generation.
// It is empty when the certificate cannot be read.
func certifiedNodeName(root string) string {
	certificate, err := readKubeadmCertificate(rootedRuntimePath(root, "/var/lib/kubelet/pki/kubelet-client-current.pem"), false)
	if err != nil {
		return ""
	}
	name, ok := strings.CutPrefix(certificate.Subject.CommonName, "system:node:")
	if !ok {
		return ""
	}
	return name
}

func kubernetesNodeName(root string) (string, error) {
	data, err := os.ReadFile(rootedRuntimePath(root, "/etc/hostname"))
	if err == nil {
		if name := strings.TrimSpace(string(data)); name != "" {
			return name, nil
		}
	}
	if strings.TrimSpace(root) != "" && filepath.Clean(root) != "/" {
		if err != nil {
			return "", fmt.Errorf("read Kubernetes node name: %w", err)
		}
		return "", fmt.Errorf("read Kubernetes node name: /etc/hostname is empty")
	}
	name, hostnameErr := os.Hostname()
	if hostnameErr != nil {
		return "", fmt.Errorf("read Kubernetes node name: %w", errors.Join(err, hostnameErr))
	}
	if name = strings.TrimSpace(name); name == "" {
		return "", fmt.Errorf("read Kubernetes node name: hostname is empty")
	}
	return name, nil
}

func kubernetesStatusCommand(ctx context.Context, run ToolRunner, argv []string, requireOutput bool) (string, bool) {
	result := boundedHealthRunner(run)(ctx, argv, func(int) {})
	if result.Err != nil || result.ExitStatus != 0 {
		return "", false
	}
	output := strings.TrimSpace(string(result.Stdout))
	return output, !requireOutput || output != ""
}
