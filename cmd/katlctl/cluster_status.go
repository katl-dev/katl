package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/katl/internal/katlc/transport"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"github.com/spf13/cobra"
)

type clusterStatusOptions struct {
	clusterConfig string
	contextFile   string
	contextName   string
	timeout       time.Duration
	output        string
}

type clusterNodeStatus struct {
	Node                 string                         `json:"node"`
	Role                 string                         `json:"role"`
	Endpoint             string                         `json:"endpoint"`
	Reachable            bool                           `json:"reachable"`
	Health               string                         `json:"health,omitempty"`
	KatlOSVersion        string                         `json:"katlosVersion,omitempty"`
	KatlOSFlavour        string                         `json:"katlosFlavour,omitempty"`
	Generation           string                         `json:"generation,omitempty"`
	Activity             string                         `json:"activity,omitempty"`
	Error                string                         `json:"error,omitempty"`
	Kubernetes           *kubernetesStatusReport        `json:"kubernetes,omitempty"`
	ControlPlaneEndpoint *controlPlaneEndpointReport    `json:"controlPlaneEndpoint,omitempty"`
	SystemExtensions     []clusterSystemExtensionStatus `json:"systemExtensions,omitempty"`
	Volumes              []volumeStatusReport           `json:"volumes,omitempty"`
	Management           *managementStatusReport        `json:"management,omitempty"`
}

type clusterSystemExtensionStatus struct {
	Name       string `json:"name"`
	Desired    string `json:"desired"`
	Staging    string `json:"staging"`
	Activation string `json:"activation"`
	Generation string `json:"generation"`
	Reboot     bool   `json:"rebootRequired"`
}

type clusterStatusReport struct {
	Cluster                     string              `json:"cluster"`
	ControlPlaneEndpoint        string              `json:"controlPlaneEndpoint,omitempty"`
	StableEndpointReachable     bool                `json:"stableEndpointReachable"`
	StableEndpointFailureReason string              `json:"stableEndpointFailureReason,omitempty"`
	Nodes                       []clusterNodeStatus `json:"nodes"`
}

func newClusterStatusCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := clusterStatusOptions{timeout: defaultManagementTimeout, output: "text"}
	cmd := &cobra.Command{Use: "status", Short: "Show the state of every KatlOS node", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error {
		_ = stderr
		return runClusterStatus(ctx, opts, stdout)
	}}
	cmd.Flags().StringVar(&opts.clusterConfig, "config", "", "ClusterConfig YAML or Katl config bundle")
	cmd.Flags().StringVar(&opts.contextFile, "context-file", "", "workstation context file path")
	cmd.Flags().Lookup("context-file").Hidden = true
	cmd.Flags().StringVar(&opts.contextName, "context", "", "optional saved context created by 'katlctl context save'")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "per-node management request timeout")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	return cmd
}

func resolveClusterTopology(ctx context.Context, opts clusterStatusOptions) (workstation.ResolvedTopology, error) {
	if strings.TrimSpace(opts.clusterConfig) != "" {
		if strings.TrimSpace(opts.contextFile) != "" || strings.TrimSpace(opts.contextName) != "" {
			return workstation.ResolvedTopology{}, fmt.Errorf("--config cannot be combined with --context or --context-file")
		}
		return resolveClusterConfigTopology(ctx, opts.clusterConfig)
	}
	resolved, err := workstation.ResolveTopology(workstation.ResolveRequest{ConfigPath: opts.contextFile, ContextName: opts.contextName})
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return workstation.ResolvedTopology{}, fmt.Errorf("no cluster source: use --config cluster.yaml; for shorter repeated commands, first run 'katlctl context save --config cluster.yaml'")
	}
	return resolved, err
}

func runClusterStatus(ctx context.Context, opts clusterStatusOptions, stdout io.Writer) error {
	if opts.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	topology, err := resolveClusterTopology(ctx, opts)
	if err != nil {
		return err
	}
	report := clusterStatusReport{Cluster: topology.ClusterName, ControlPlaneEndpoint: topology.ControlPlaneEndpoint.String(), Nodes: make([]clusterNodeStatus, len(topology.Nodes))}
	var wg sync.WaitGroup
	if !topology.ControlPlaneEndpoint.IsZero() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, opts.timeout)
			defer cancel()
			report.StableEndpointFailureReason = stableEndpointFailure(probeCtx, topology.ControlPlaneEndpoint.String())
			report.StableEndpointReachable = report.StableEndpointFailureReason == ""
		}()
	}
	for i, node := range topology.Nodes {
		wg.Add(1)
		go func(i int, node workstation.TopologyNode) {
			defer wg.Done()
			result := clusterNodeStatus{Node: node.Name, Role: string(node.SystemRole), Endpoint: node.ManagementEndpoint.String()}
			requestCtx, cancel := context.WithTimeout(ctx, opts.timeout)
			defer cancel()
			requestCtx, observation := transport.ObserveManagementConnection(requestCtx)
			requestCtx = withManagementDial(requestCtx, node.Name, topology.Management)
			conn, err := dialKatlcAgent(requestCtx, node.ManagementEndpoint.String())
			if err != nil {
				result.Error = err.Error()
				report.Nodes[i] = result
				return
			}
			defer conn.Close()
			source := managementTargetOptions{clusterConfigPath: opts.clusterConfig, contextName: opts.contextName}
			host, status, err := readStatusReport(requestCtx, conn.Client, node.Name, node.ManagementEndpoint, opts.clusterConfig, source.nodeFlags(node.Name), topology.Management, observation)
			if err != nil {
				result.Error = err.Error()
				report.Nodes[i] = result
				return
			}
			result.Reachable = true
			result.Health = host.Health
			result.KatlOSVersion = host.KatlOSVersion
			result.KatlOSFlavour = host.KatlOSFlavour
			result.Generation = host.Generation
			result.Activity = host.Activity
			result.Kubernetes = host.Kubernetes
			result.ControlPlaneEndpoint = host.ControlPlaneEndpoint
			result.Management = host.Management
			result.Volumes = append(result.Volumes, host.Volumes...)
			for _, extension := range status.GetSystemExtensions() {
				result.SystemExtensions = append(result.SystemExtensions, clusterSystemExtensionStatus{
					Name: extension.GetName(), Desired: extension.GetDesiredState(), Staging: extension.GetStagingState(),
					Activation: extension.GetActivationState(), Generation: extension.GetDesiredGenerationId(), Reboot: extension.GetRebootRequired(),
				})
			}
			report.Nodes[i] = result
		}(i, node)
	}
	wg.Wait()
	sort.Slice(report.Nodes, func(i, j int) bool { return report.Nodes[i].Node < report.Nodes[j].Node })
	if opts.output == "json" {
		return json.NewEncoder(stdout).Encode(report)
	}
	w := newTable(stdout)
	if report.ControlPlaneEndpoint != "" {
		w.row("CONTROL PLANE ENDPOINT", "REACHABLE")
		w.row(report.ControlPlaneEndpoint, yesNo(report.StableEndpointReachable))
		if report.StableEndpointFailureReason != "" {
			w.row("", report.StableEndpointFailureReason)
		}
		w.row()
	}
	w.row("NODE", "ROLE", "REACHABLE", "HEALTH", "KUBERNETES", "KATLOS", "GENERATION", "ACTIVITY", "MANAGEMENT")
	for _, node := range report.Nodes {
		reachable := "no"
		health, kubernetes, version, generation, activity, management := "-", "-", "-", "-", "-", "-"
		if node.Reachable {
			reachable = "yes"
			health, version, generation, activity = node.Health, node.KatlOSVersion, node.Generation, node.Activity
			management = node.Management.mode()
			if node.KatlOSFlavour == "lts" {
				version += " (lts)"
			}
			if node.Kubernetes != nil {
				kubernetes = firstNonEmpty(strings.TrimSpace(node.Kubernetes.State), "unknown")
			}
		}
		w.row(node.Node, node.Role, reachable, health, kubernetes, version, generation, activity, management)
		if detail := node.Management.detail(); detail != "" {
			w.row("", "", "", detail)
		}
		if node.Management != nil && node.Management.NextStep != "" {
			w.row("", "", "", node.Management.NextStep)
		}
		if node.Error != "" {
			w.row("", "", "", node.Error)
		}
		if node.Kubernetes != nil && node.Kubernetes.FailureReason != "" {
			w.row("", "", "", "", node.Kubernetes.FailureReason)
		}
		if node.Kubernetes != nil && node.Kubernetes.CertificateExpiry.needsAttention() {
			w.row("", "", "", "", node.Kubernetes.CertificateExpiry.summary())
		}
		if node.ControlPlaneEndpoint != nil && node.ControlPlaneEndpoint.FailureReason != "" {
			w.row("", "", "", fmt.Sprintf("control-plane endpoint: %s", node.ControlPlaneEndpoint.FailureReason))
		}
		for _, extension := range node.SystemExtensions {
			w.row("", "", "", fmt.Sprintf("extension %s: desired=%s staged=%s active=%s generation=%s reboot=%s", extension.Name, extension.Desired, extension.Staging, extension.Activation, extension.Generation, yesNo(extension.Reboot)))
		}
		for _, volume := range node.Volumes {
			w.row("", "", "", fmt.Sprintf("volume %s: target=%s mount=%s filesystem=%s state=%s", volume.Name, volume.TargetKind, volume.MountPath, volume.Filesystem, firstNonEmpty(volume.ActiveState, "unknown")))
			if volume.FailureDiagnostic != "" {
				w.row("", "", "", volume.FailureDiagnostic)
			}
		}
	}
	return w.flush()
}

func stableEndpointFailure(ctx context.Context, endpoint string) string {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return err.Error()
	}
	_ = conn.Close()
	return ""
}
