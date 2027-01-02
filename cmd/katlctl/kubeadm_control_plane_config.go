package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/spf13/cobra"
)

type kubeadmControlPlaneConfigOptions struct {
	plan                                                             bool
	output, mode                                                     string
	timeout                                                          time.Duration
	configPath, inventoryPath, coordinator, generationID, configName string
	rolloutID, component                                             string
	selectedNodes                                                    []string
	progress                                                         io.Writer
	destructiveStorageAcknowledgements                               []string
	volumeRebinds                                                    []string
	// endpoint is where the single selected node answers before its
	// configuration moves it to management.address.
	endpoint      string
	addressChange *clusterApplyAddressChange
	// recoveryEndpoint is the --endpoint of a node that failed generation
	// activation and answers away from its management.address.
	recoveryEndpoint string
}

var kubeadmConfigNow = func() time.Time { return time.Now().UTC() }

func newClusterApplyCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := kubeadmControlPlaneConfigOptions{output: "text", mode: generation.ApplyModeAuto, timeout: 30 * time.Minute}
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Apply configuration to running cluster nodes",
		Long: `Apply the desired ClusterConfig to running nodes. By default, apply to every
node in the config; use --node NAME to select a node, repeating it for more nodes.
Keep the complete ClusterConfig when selecting nodes.

Validates selected nodes before applying supported host and Kubernetes changes.
Unchanged host configuration reuses its generation; Kubernetes reconciliation
still runs so an interrupted or failed apply can be retried. Changes that require a reboot are staged for
the next boot and reported. Use 'katlctl node join NODE --config cluster.yaml'
to join an installed node to an existing cluster. Apply never joins nodes.
Kubernetes settings shared by the cluster can still affect the whole cluster.

Use --plan to validate the selected nodes and preview host changes without
accepting operations. Kubernetes component readiness is checked during apply.
--mode live refuses changes that need reboot; --mode next-boot stages host changes.

To move a worker to a new address, change its networkd files and
management.address together, then select it with --node and pass its current
address with --endpoint. Apply stages the change for the next boot.

Apply does not remove nodes omitted from the config or change an enrolled node's
name or role. See docs/operations/configure-nodes.md for configuration workflows.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return runClusterApply(ctx, opts, stdout, stderr)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	f.StringArrayVar(&opts.selectedNodes, "node", nil, "apply to this config node only (repeatable; default: all nodes)")
	f.StringVar(&opts.inventoryPath, "inventory", "", "advanced cluster inventory")
	f.StringVar(&opts.coordinator, "coordinator", "", "selected control-plane coordinator changed last")
	f.BoolVar(&opts.plan, "plan", false, "validate and preview changes without accepting operations")
	f.StringVar(&opts.mode, "mode", opts.mode, "apply mode: auto, live, or next-boot")
	f.DurationVar(&opts.timeout, "timeout", opts.timeout, "overall validation and apply timeout")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	f.StringVar(&opts.generationID, "generation", "", "active desired generation ID")
	f.StringVar(&opts.configName, "config-name", "", "selected KubeadmConfig name")
	f.StringVar(&opts.rolloutID, "rollout-id", "", "rollout identity")
	f.StringArrayVar(&opts.destructiveStorageAcknowledgements, "acknowledge-storage-wipe", nil, "deprecated: wipe intent is configured by wipe: true")
	_ = f.MarkHidden("acknowledge-storage-wipe")
	f.StringVar(&opts.endpoint, "endpoint", "", "address where the selected node answers now, when cluster.yaml moves it to a new management.address (requires one --node)")
	f.StringArrayVar(&opts.volumeRebinds, "rebind-volume", nil, "authorize replacing or erasing one bound volume as NODE/VOLUME (repeatable)")
	for _, name := range []string{"inventory", "generation", "config-name", "rollout-id"} {
		cmd.Flags().Lookup(name).Hidden = true
	}
	return cmd
}

func runClusterApply(ctx context.Context, opts kubeadmControlPlaneConfigOptions, stdout, stderr io.Writer) error {
	if opts.mode == "" {
		opts.mode = generation.ApplyModeAuto
	}
	if opts.mode != generation.ApplyModeAuto && opts.mode != generation.ApplyModeLive && opts.mode != generation.ApplyModeNextBoot {
		return fmt.Errorf("--mode must be auto, live, or next-boot")
	}
	if opts.output == "" {
		opts.output = "text"
	}
	if err := validateHostOutput(opts.output); err != nil {
		return err
	}
	if opts.timeout == 0 {
		opts.timeout = 30 * time.Minute
	}
	if opts.timeout < 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	if opts.plan && strings.TrimSpace(opts.configPath) == "" {
		return fmt.Errorf("--config is required for --plan")
	}
	opts.coordinator = strings.TrimSpace(opts.coordinator)
	if len(opts.selectedNodes) > 0 && opts.coordinator != "" && !slices.Contains(opts.selectedNodes, opts.coordinator) {
		return fmt.Errorf("coordinator %q is not selected; include it with --node or omit --coordinator", opts.coordinator)
	}
	var endpoints map[string]inventory.HostPort
	if strings.TrimSpace(opts.endpoint) != "" {
		current, err := nodeEndpointFlag(opts.configPath, opts.endpoint, opts.selectedNodes)
		if err != nil {
			return err
		}
		endpoints = map[string]inventory.HostPort{opts.selectedNodes[0]: current}
	}
	refreshed, checked, err := refreshConfiguredManagementAt(ctx, opts.configPath, "", "", endpoints, stderr, opts.selectedNodes...)
	if err != nil {
		return err
	}
	ctx = refreshed
	for name := range endpoints {
		node, ok := checked[name]
		if !ok {
			return fmt.Errorf("internal error: %s was not checked at %s", name, endpoints[name])
		}
		m, moved := node.move()
		switch {
		case moved && m.temporary():
			opts.recoveryEndpoint = strings.TrimSpace(opts.endpoint)
		case moved:
			change, err := clusterApplyMove(m, opts)
			if err != nil {
				if node.status.GetGenerationActivationFailed() && node.candidate.saved.configured.IsZero() {
					err = fmt.Errorf("%w. %s failed generation activation, but the saved context does not record its configured address, so %s cannot be treated as a temporary address", err, name, strings.TrimSpace(opts.endpoint))
				}
				return err
			}
			// A worker moves only through a staged generation and reboot, so
			// the management session is never cut by a live network reload.
			opts.addressChange = change
			opts.mode = generation.ApplyModeNextBoot
		}
	}
	warnPendingReaddress(ctx, opts.configPath, endpoints, opts.selectedNodes, stderr)
	opts.progress = stderr
	acknowledgements, err := normalizeDestructiveStorageAcknowledgements(opts.destructiveStorageAcknowledgements)
	if err != nil {
		return err
	}
	opts.destructiveStorageAcknowledgements = acknowledgements
	rebinds, err := normalizeVolumeRebinds(opts.volumeRebinds)
	if err != nil {
		return err
	}
	opts.volumeRebinds = rebinds
	inv, err := kubeadmConfigInventory(ctx, opts)
	if err != nil {
		return err
	}
	if inv.ExternalControlPlane && opts.coordinator != "" {
		return fmt.Errorf("external workers do not use a Katl coordinator; omit --coordinator")
	}
	selected, err := selectConfigNodes(inv.Nodes, opts.selectedNodes)
	if err != nil {
		return err
	}
	if err := clusterApplyProgress(opts.progress, "phase=configuration status=started nodes=%d", len(selected)); err != nil {
		return err
	}
	if strings.TrimSpace(opts.rolloutID) == "" {
		opts.rolloutID = "cluster-config-" + strconv.FormatInt(kubeadmConfigNow().UnixNano(), 10)
	}
	generations := map[string]string{}
	components := map[string]bool{
		"control-plane": true,
		"kubelet":       true,
	}
	preBootstrap := false
	var stagedNodes []string
	var nodePlans []clusterConfigNodePlan
	var extensions []extensionPlanEntry
	if strings.TrimSpace(opts.configPath) != "" {
		activated, err := activateClusterConfig(ctx, opts, inv.Nodes)
		if err != nil {
			return err
		}
		generations = activated.generations
		components = activated.components
		preBootstrap = activated.preBootstrap
		stagedNodes = activated.stagedNodes
		nodePlans = activated.nodePlans
		extensions = activated.extensions
	} else if strings.TrimSpace(opts.generationID) == "" {
		return fmt.Errorf("--generation is required with --inventory")
	}

	results := map[string]any{}
	if inv.ExternalControlPlane {
		components = map[string]bool{"kubelet": true}
	}
	if opts.plan {
		return writeClusterApplyReport(stdout, opts.output, clusterApplyReport{Nodes: len(selected), NodePlans: nodePlans, Extensions: extensions, Result: "planned", RebootRequired: len(stagedNodes) > 0, NextBootNodes: stagedNodes, AddressChange: opts.addressChange, configPath: opts.configPath, selectedNodes: opts.selectedNodes})
	}
	for _, component := range []string{"control-plane", "kubelet", "kube-proxy"} {
		if !components[component] {
			continue
		}
		if len(stagedNodes) > 0 {
			if err := clusterApplyProgress(opts.progress, "component=%s status=skipped reason=node-config-reboot-required", component); err != nil {
				return err
			}
			results[component] = map[string]string{
				"component": component,
				"reason":    "node-config-reboot-required",
				"result":    "skipped",
			}
			continue
		}
		if preBootstrap {
			if err := clusterApplyProgress(opts.progress, "component=%s status=skipped reason=kubernetes-not-configured", component); err != nil {
				return err
			}
			results[component] = map[string]string{
				"component": component,
				"reason":    "kubernetes-not-configured",
				"result":    "skipped",
			}
			continue
		}
		componentOpts := opts
		componentOpts.component = component
		componentOpts.rolloutID = opts.rolloutID + "-" + component
		if err := clusterApplyProgress(opts.progress, "component=%s status=started", component); err != nil {
			return err
		}
		summary, err := runKubeadmConfigComponent(ctx, componentOpts, inv, generations)
		if err != nil {
			_ = clusterApplyProgress(opts.progress, "component=%s status=failed", component)
			results[component] = map[string]string{"result": "failed", "reason": err.Error()}
			const recovery = "Host configuration is retained. Resolve the reported Kubernetes failure, then rerun katlctl cluster apply with the same configuration; unchanged host configuration reuses its generation."
			reportErr := writeClusterApplyReport(stdout, opts.output, clusterApplyReport{Nodes: len(selected), NodePlans: nodePlans, Extensions: extensions, Kubernetes: results, Result: "partial", NextAction: recovery})
			return errors.Join(fmt.Errorf("%w; %s", err, recovery), reportErr)
		}
		results[component] = summary
		if err := clusterApplyProgress(opts.progress, "component=%s status=succeeded", component); err != nil {
			return err
		}
	}
	return writeClusterApplyReport(stdout, opts.output, clusterApplyReport{Nodes: len(selected), NodePlans: nodePlans, Extensions: extensions, Kubernetes: results, Result: "succeeded", RebootRequired: len(stagedNodes) > 0, StagedNodes: stagedNodes, AddressChange: opts.addressChange, configPath: opts.configPath, selectedNodes: opts.selectedNodes, recoveryEndpoint: opts.recoveryEndpoint})
}

type clusterConfigNodePlan struct {
	Node           string   `json:"node"`
	ApplyMode      string   `json:"applyMode"`
	NoChanges      bool     `json:"noChanges"`
	ChangedDomains []string `json:"changedDomains,omitempty"`
	Diagnostics    []string `json:"diagnostics,omitempty"`
	// Changes lists every planned change by domain group.
	Changes []configPlanChange `json:"changes,omitempty"`
	// ContainerdRuntimes is the effective configuration of the handlers that
	// the node's extensions define.
	ContainerdRuntimes []configapply.RuntimeField `json:"containerdRuntimes,omitempty"`
}

type clusterApplyReport struct {
	Nodes          int                     `json:"nodes"`
	NodePlans      []clusterConfigNodePlan `json:"nodePlans"`
	Extensions     []extensionPlanEntry    `json:"extensions,omitempty"`
	Kubernetes     map[string]any          `json:"kubernetes,omitempty"`
	Result         string                  `json:"result"`
	RebootRequired bool                    `json:"rebootRequired,omitempty"`
	// StagedNodes is set only after an apply staged them; a plan lists the
	// nodes it would stage in NextBootNodes.
	StagedNodes   []string                   `json:"stagedNodes,omitempty"`
	NextBootNodes []string                   `json:"nextBootNodes,omitempty"`
	NextAction    string                     `json:"nextAction,omitempty"`
	AddressChange *clusterApplyAddressChange `json:"addressChange,omitempty"`
	configPath    string
	// selectedNodes are the --node values the operator gave, repeated in the
	// commands the output suggests.
	selectedNodes []string
	// recoveryEndpoint is where the one staged node has to be rebooted.
	recoveryEndpoint string
}

func writeClusterApplyReport(stdout io.Writer, format string, report clusterApplyReport) error {
	if format == "json" {
		return json.NewEncoder(stdout).Encode(report)
	}
	w := newTable(stdout)
	w.row("NODE", "CHANGE", "DOMAINS")
	for _, node := range report.NodePlans {
		change := node.ApplyMode
		if node.NoChanges {
			change = "unchanged"
		}
		if node.ApplyMode == generation.ApplyModeNextBoot {
			change = "next boot (reboot required)"
		}
		w.row(node.Node, change, strings.Join(node.ChangedDomains, ", "))
	}
	if err := w.flush(); err != nil {
		return err
	}
	for _, node := range report.NodePlans {
		if node.NoChanges {
			if _, err := fmt.Fprintf(stdout, "%s: no changes\n", node.Node); err != nil {
				return err
			}
			continue
		}
		for _, line := range containerdRuntimeLines(node.ContainerdRuntimes) {
			if _, err := fmt.Fprintf(stdout, "%s: %s\n", node.Node, line); err != nil {
				return err
			}
		}
		if len(node.Changes) == 0 {
			continue
		}
		if _, err := fmt.Fprintf(stdout, "%s: %s\n", node.Node, node.ApplyMode); err != nil {
			return err
		}
		if err := writeConfigPlanChanges(stdout, node.Changes); err != nil {
			return err
		}
	}
	if err := writeExtensionPlan(stdout, report.Extensions); err != nil {
		return err
	}
	if report.Result == "planned" {
		if pendingKubernetes(report.NodePlans) {
			if _, err := fmt.Fprintf(stdout, "Applying stages step 1 for the next boot. After 'katlctl node reboot NODE --config %s', rerunning 'katlctl cluster apply --config %s%s' applies step 2.\n", report.configPath, report.configPath, nodeFlags(report.selectedNodes)); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintln(stdout, "Plan complete; no operations accepted. Run without --plan to apply.")
		return err
	}
	if report.Result == "partial" {
		_, err := fmt.Fprintln(stdout, "Kubernetes configuration is incomplete. "+report.NextAction)
		return err
	}
	if change := report.AddressChange; change != nil {
		verb := "needs no new node configuration"
		if report.RebootRequired {
			verb = "is staged"
		}
		_, err := fmt.Fprintf(stdout, "The address change for %s %s; it still answers at %s. Reboot it with 'katlctl node reboot %s --config %s --endpoint %s', which waits for it at %s, then rerun 'katlctl cluster apply --config %s' without --endpoint.\n", change.Node, verb, change.Current, change.Node, report.configPath, change.Current, change.Desired, report.configPath)
		return err
	}
	if report.RebootRequired {
		return writeStagedGuidance(stdout, report)
	}
	_, err := fmt.Fprintf(stdout, "Configuration applied to %d node(s).\n", report.Nodes)
	return err
}

func nodeFlags(nodes []string) string {
	var flags strings.Builder
	for _, node := range nodes {
		flags.WriteString(" --node " + node)
	}
	return flags.String()
}

// writeStagedGuidance names the commands that finish a staged apply. Nothing
// reboots until the operator runs them.
func writeStagedGuidance(stdout io.Writer, report clusterApplyReport) error {
	if pendingKubernetes(report.NodePlans) {
		if _, err := fmt.Fprintf(stdout, "Host configuration is staged for the next boot on %s. Kubernetes configuration changes are pending and run after the reboot.\nNext:\n", strings.Join(report.StagedNodes, ", ")); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(stdout, "Configuration is staged for the next boot on %s.\nNext:\n", strings.Join(report.StagedNodes, ", ")); err != nil {
		return err
	}
	for _, node := range report.StagedNodes {
		endpoint := ""
		if report.recoveryEndpoint != "" {
			endpoint = " --endpoint " + report.recoveryEndpoint
		}
		if _, err := fmt.Fprintf(stdout, "  katlctl node reboot %s --config %s%s\n", node, report.configPath, endpoint); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(stdout, "  katlctl cluster apply --config %s%s\n", report.configPath, nodeFlags(report.selectedNodes))
	return err
}

func runKubeadmControlPlaneConfig(ctx context.Context, opts kubeadmControlPlaneConfigOptions, stdout io.Writer) error {
	if strings.TrimSpace(opts.component) == "" {
		opts.component = "control-plane"
	}
	if opts.component != "control-plane" && opts.component != "kubelet" && opts.component != "kube-proxy" {
		return fmt.Errorf("internal component = %q, want control-plane, kubelet, or kube-proxy", opts.component)
	}
	inv, err := kubeadmConfigInventory(ctx, opts)
	if err != nil {
		return err
	}
	generations := map[string]string{}
	if strings.TrimSpace(opts.configPath) != "" {
		activated, err := activateClusterConfig(ctx, opts, inv.Nodes)
		if err != nil {
			return err
		}
		generations = activated.generations
		if len(activated.stagedNodes) > 0 {
			return fmt.Errorf("node configuration staged for next boot on %s; reboot and wait for healthy promotion before applying Kubernetes configuration", strings.Join(activated.stagedNodes, ", "))
		}
	}
	summary, err := runKubeadmConfigComponent(ctx, opts, inv, generations)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(summary)
}

func runKubeadmConfigComponent(ctx context.Context, opts kubeadmControlPlaneConfigOptions, inv inventory.Inventory, generations map[string]string) (map[string]any, error) {
	var controlPlanes []inventory.Node
	for _, node := range inv.Nodes {
		if node.SystemRole == inventory.RoleControlPlane {
			controlPlanes = append(controlPlanes, node)
		}
	}
	if len(controlPlanes) == 0 && !inv.ExternalControlPlane {
		return nil, fmt.Errorf("at least one control-plane node is required")
	}
	if inv.ExternalControlPlane && (opts.component != "kubelet" || opts.coordinator != "") {
		return nil, fmt.Errorf("external workers apply their local kubelet configuration; control-plane and addon configuration belongs to the external cluster")
	}
	if opts.coordinator != "" && !slices.ContainsFunc(controlPlanes, func(node inventory.Node) bool { return node.Name == opts.coordinator }) {
		return nil, fmt.Errorf("coordinator %q is not a control-plane node", opts.coordinator)
	}
	if strings.TrimSpace(opts.coordinator) == "" && !inv.ExternalControlPlane {
		sort.Slice(controlPlanes, func(i, j int) bool { return controlPlanes[i].Name < controlPlanes[j].Name })
		opts.coordinator = controlPlanes[len(controlPlanes)-1].Name
		for _, node := range controlPlanes {
			if len(opts.selectedNodes) == 0 || slices.Contains(opts.selectedNodes, node.Name) {
				opts.coordinator = node.Name
			}
		}
	}
	if strings.TrimSpace(opts.rolloutID) == "" {
		opts.rolloutID = "kubeadm-config-" + strconv.FormatInt(kubeadmConfigNow().UnixNano(), 10)
	}
	var nodes []inventory.Node
	var err error
	if inv.ExternalControlPlane {
		nodes = slices.Clone(inv.Nodes)
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	} else if opts.component == "kube-proxy" {
		ordered, orderErr := orderControlPlanes(controlPlanes, opts.coordinator)
		if orderErr != nil {
			return nil, orderErr
		}
		nodes = []inventory.Node{ordered[len(ordered)-1]}
	} else if opts.component == "kubelet" {
		nodes, err = orderKubeletNodes(inv.Nodes, controlPlanes, opts.coordinator)
	} else {
		nodes, err = orderControlPlanes(controlPlanes, opts.coordinator)
	}
	if err != nil {
		return nil, err
	}
	if len(opts.selectedNodes) > 0 {
		nodes = slices.DeleteFunc(nodes, func(node inventory.Node) bool {
			return !slices.Contains(opts.selectedNodes, node.Name)
		})
	}
	type target struct {
		node           inventory.Node
		conn           katlcAgentConnection
		machine        string
		payloadVersion string
		generation     string
	}
	targets := make([]target, 0, len(nodes))
	defer func() {
		for _, t := range targets {
			_ = t.conn.Close()
		}
	}()
	for _, node := range nodes {
		nodeCtx, err := managementContextForNode(ctx, opts.configPath, node.Name)
		if err != nil {
			return nil, err
		}
		conn, err := dialKatlcAgent(nodeCtx, node.ManagementEndpoint().String())
		if err != nil {
			return nil, fmt.Errorf("connect %s: %w", node.Name, err)
		}
		status, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			return nil, fmt.Errorf("status %s: %w", node.Name, err)
		}
		if err := verifyPlannedStatus(managementTarget{nodeName: node.Name, endpoint: node.ManagementEndpoint(), enrollmentID: node.EnrollmentID, machineID: node.MachineID}, status); err != nil {
			return nil, err
		}
		generationID := strings.TrimSpace(opts.generationID)
		if value := strings.TrimSpace(generations[node.Name]); value != "" {
			generationID = value
		}
		gen, err := conn.Client.GetGeneration(ctx, &agentapi.GetGenerationRequest{GenerationId: generationID, IncludeConfigApply: true})
		if err != nil {
			return nil, fmt.Errorf("generation %s on %s: %w", generationID, node.Name, err)
		}
		if gen.CommitState != "committed" || gen.HealthState != "healthy" {
			return nil, fmt.Errorf("node %s generation %s is not committed and healthy", node.Name, generationID)
		}
		configName := strings.TrimSpace(opts.configName)
		if configName == "" {
			configName = strings.TrimSpace(node.KubeadmConfig.Ref)
		}
		if configName == "" && gen.ConfigApply != nil {
			configName = gen.ConfigApply.SelectedKubeadmConfigName
		}
		if gen.ConfigApply != nil && strings.TrimSpace(gen.ConfigApply.SelectedKubeadmConfigName) != "" && gen.ConfigApply.SelectedKubeadmConfigName != configName {
			return nil, fmt.Errorf("node %s generation %s selects kubeadm config %q instead of %q", node.Name, generationID, gen.ConfigApply.SelectedKubeadmConfigName, configName)
		}
		node.KubeadmConfig.Ref = configName
		payloadVersion := ""
		for _, ref := range gen.Sysexts {
			if ref.Name == "kubernetes" && ref.PayloadVersion != "" && ref.Sha256 != "" {
				payloadVersion = ref.PayloadVersion
				break
			}
		}
		if payloadVersion == "" {
			return nil, fmt.Errorf("node %s generation %s has no active Kubernetes payload", node.Name, generationID)
		}
		if len(targets) > 0 && payloadVersion != targets[0].payloadVersion {
			return nil, fmt.Errorf("node %s active Kubernetes payload version does not match %s", node.Name, targets[0].node.Name)
		}
		targets = append(targets, target{node: node, conn: conn, machine: status.MachineId, payloadVersion: payloadVersion, generation: generationID})
	}
	var summary []map[string]string
	for i, t := range targets {
		body := kubeadmControlPlaneConfigBody(opts, t.node, t.generation, uint32(i+1), uint32(len(targets)))
		accepted, err := t.conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{ApiVersion: operation.APIVersion, Kind: "SubmitOperationRequest", ClientRequestId: opts.rolloutID + "-dry-run-" + t.node.Name, OperationKind: "kubeadm-control-plane-config", Actor: "katlctl cluster apply", ExpectedEnrollmentId: t.node.EnrollmentID, ExpectedInventoryNodeName: t.node.Name, ExpectedMachineId: t.machine, ExpectedCurrentGenerationId: t.generation, DryRun: true, KubeadmControlPlaneConfig: body})
		if err != nil {
			return nil, fmt.Errorf("dry-run %s: %w", t.node.Name, err)
		}
		if accepted.InitialStatus == nil || accepted.InitialStatus.Phase != "dry-run" {
			return nil, fmt.Errorf("node %s did not confirm kubeadm rollout dry-run", t.node.Name)
		}
	}
	if err := clusterApplyProgress(opts.progress, "component=%s phase=preflight status=succeeded nodes=%d", opts.component, len(targets)); err != nil {
		return nil, err
	}
	for i, t := range targets {
		body := kubeadmControlPlaneConfigBody(opts, t.node, t.generation, uint32(i+1), uint32(len(targets)))
		if err := clusterApplyProgress(opts.progress, "component=%s node=%s phase=apply status=started", opts.component, t.node.Name); err != nil {
			return nil, err
		}
		accepted, err := t.conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{ApiVersion: operation.APIVersion, Kind: "SubmitOperationRequest", ClientRequestId: opts.rolloutID + "-" + t.node.Name, OperationKind: "kubeadm-control-plane-config", Actor: "katlctl cluster apply", ExpectedEnrollmentId: t.node.EnrollmentID, ExpectedInventoryNodeName: t.node.Name, ExpectedMachineId: t.machine, ExpectedCurrentGenerationId: t.generation, KubeadmControlPlaneConfig: body})
		if err != nil {
			return nil, fmt.Errorf("submit %s: %w", t.node.Name, err)
		}
		terminal, err := waitKubeadmControlPlaneConfig(ctx, t.conn.Client, accepted.OperationId, opts.component, t.node.Name, opts.progress)
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", t.node.Name, err)
		}
		if terminal.Result != operation.ResultSucceeded {
			return nil, fmt.Errorf("node %s stopped rollout: %s: %s; %s", t.node.Name, terminal.Phase, terminal.FailureReason, terminal.NextAction)
		}
		if err := clusterApplyProgress(opts.progress, "component=%s node=%s phase=%s status=succeeded", opts.component, t.node.Name, firstNonEmpty(terminal.Phase, "complete")); err != nil {
			return nil, err
		}
		summary = append(summary, map[string]string{"node": t.node.Name, "result": terminal.Result})
	}
	return map[string]any{"component": opts.component, "coordinator": opts.coordinator, "nodes": summary, "automaticRollback": false}, nil
}

func kubeadmControlPlaneConfigBody(opts kubeadmControlPlaneConfigOptions, node inventory.Node, generationID string, position, count uint32) *agentapi.KubeadmControlPlaneConfigOperationRequest {
	component := kubeadmConfigComponentControlPlane
	if opts.component == "kube-proxy" {
		component = kubeadmConfigComponentKubeProxy
	} else if opts.component == "kubelet" {
		component = kubeadmConfigComponentKubelet
	}
	localKubelet := component == kubeadmConfigComponentKubelet && node.KubeadmConfig.NodeLocalKubelet
	return &agentapi.KubeadmControlPlaneConfigOperationRequest{RolloutId: opts.rolloutID, NodePosition: position, NodeCount: count, NodeName: node.Name, CoordinatorNode: opts.coordinator, CoordinatorUpload: node.Name == opts.coordinator, NodeLocalKubelet: localKubelet, DesiredGenerationId: generationID, ConfigName: node.KubeadmConfig.Ref, SupportedFieldDelta: []string{component}}
}

const (
	kubeadmConfigComponentControlPlane = "component/control-plane"
	kubeadmConfigComponentKubelet      = "component/kubelet"
	kubeadmConfigComponentKubeProxy    = "component/kube-proxy"
)

func kubeadmConfigInventory(ctx context.Context, opts kubeadmControlPlaneConfigOptions) (inventory.Inventory, error) {
	configPath := strings.TrimSpace(opts.configPath)
	inventoryPath := strings.TrimSpace(opts.inventoryPath)
	if (configPath == "") == (inventoryPath == "") {
		if configPath == "" {
			return inventory.Inventory{}, fmt.Errorf("--config is required; use --config ./cluster.yaml")
		}
		return inventory.Inventory{}, fmt.Errorf("exactly one of --config or --inventory is required")
	}
	if inventoryPath != "" {
		inv, err := loadInventory(inventoryPath)
		if err != nil {
			return inventory.Inventory{}, err
		}
		return overlayWipeContext(ctx, inv, "", "", configPath)
	}
	inv, err := loadWipeInventory(ctx, configPath, "", opts.progress)
	if err != nil {
		return inventory.Inventory{}, err
	}
	return overlayWipeContext(ctx, inv, "", "", configPath)
}

func selectConfigNodes(nodes []inventory.Node, names []string) ([]inventory.Node, error) {
	if len(names) == 0 {
		return nodes, nil
	}
	for _, name := range names {
		if !slices.ContainsFunc(nodes, func(node inventory.Node) bool { return node.Name == name }) {
			return nil, fmt.Errorf("node %q is not in the config; use a node name from the complete ClusterConfig", name)
		}
	}
	var selected []inventory.Node
	for _, node := range nodes {
		if slices.Contains(names, node.Name) {
			selected = append(selected, node)
		}
	}
	return selected, nil
}

type activatedClusterConfig struct {
	extensions   []extensionPlanEntry
	nodePlans    []clusterConfigNodePlan
	generations  map[string]string
	components   map[string]bool
	preBootstrap bool
	stagedNodes  []string
}

func activateClusterConfig(ctx context.Context, opts kubeadmControlPlaneConfigOptions, nodes []inventory.Node) (activatedClusterConfig, error) {
	if opts.mode == "" {
		opts.mode = generation.ApplyModeAuto
	}
	if opts.mode != generation.ApplyModeAuto && opts.mode != generation.ApplyModeLive && opts.mode != generation.ApplyModeNextBoot {
		return activatedClusterConfig{}, fmt.Errorf("--mode = %q, want auto, live, or next-boot", opts.mode)
	}
	admitter := newExtensionAdmitter(ctx, opts.progress, clusterNodeAdmissions(opts.configPath, nodes))
	loaded, err := loadNodeConfiguration(ctx, opts.configPath, configbundle.PlanningInputs{Nodes: opts.selectedNodes}, admitter)
	if err != nil {
		return activatedClusterConfig{}, err
	}
	if change := opts.addressChange; change != nil {
		// Kubeadm keeps a pinned kubelet node IP in kubelet flags written at join.
		pinned, err := inventory.ParseKubernetesAddress(loaded.Nodes[change.Node].Manifest.Node.Kubernetes.Address)
		if err != nil {
			return activatedClusterConfig{}, fmt.Errorf("node %s: kubernetes.address %w", change.Node, err)
		}
		if pinned.IsValid() {
			return activatedClusterConfig{}, change.move.refuse(refusePinnedKubelet, moveContext{configPath: opts.configPath, shape: clusterShapeOf(loaded.Inventory), pinned: pinned})
		}
	}
	for index := range nodes {
		for _, compiled := range loaded.Inventory.Nodes {
			if compiled.Name == nodes[index].Name {
				nodes[index].KubeadmConfig = compiled.KubeadmConfig
				nodes[index].KubernetesVersion = compiled.KubernetesVersion
				break
			}
		}
		target, ok := enrolledTarget(ctx, "", "", loaded.ClusterName, nodes[index].Name)
		if !ok {
			continue
		}
		nodes[index].Address = target.endpoint.ManagementAddress()
		nodes[index].EnrollmentID = target.enrollmentID
		nodes[index].MachineID = target.machineID
	}
	now := kubeadmConfigNow()
	generationID := strings.TrimSpace(opts.generationID)
	if generationID == "" {
		generationID = "cluster-config-" + strconv.FormatInt(now.UnixNano(), 10)
	}
	desiredVersion := strconv.FormatInt(now.UnixNano(), 10)
	type preparedInput struct {
		node               inventory.Node
		render             configapply.RenderNodeRequest
		configYAML         []byte
		machineID          string
		currentGeneration  string
		kubernetesState    string
		noChanges          bool
		acceptedApplyMode  string
		changedDomains     []string
		diagnostics        []string
		components         []string
		changes            []configPlanChange
		containerdRuntimes []configapply.RuntimeField
		volumeKeys         []newVolumeKey
	}
	progress := opts.progress
	if progress == nil {
		progress = io.Discard
	}
	selected, err := selectConfigNodes(nodes, opts.selectedNodes)
	if err != nil {
		return activatedClusterConfig{}, err
	}
	prepared := make([]preparedInput, 0, len(selected))
	components := map[string]bool{}
	var extensions []extensionPlanEntry
	for _, node := range selected {
		if err := clusterApplyProgress(opts.progress, "phase=config-validation node=%s status=started", node.Name); err != nil {
			return activatedClusterConfig{}, err
		}
		render, ok := loaded.Nodes[node.Name]
		if !ok {
			return activatedClusterConfig{}, fmt.Errorf("node %q is not in the selected configuration", node.Name)
		}
		plan, ok := render.Kubeadm.Plan(), !render.Kubeadm.IsZero() && render.Kubeadm.Name() == render.Manifest.Node.Kubernetes.Kubeadm.ConfigRef
		if !ok {
			return activatedClusterConfig{}, fmt.Errorf("selected kubeadm input %q for %s is missing", node.KubeadmConfig.Ref, node.Name)
		}
		var nodeComponents []string
		for _, document := range plan.Documents {
			switch document.Kind {
			case "ClusterConfiguration":
				nodeComponents = append(nodeComponents, "control-plane")
			case "KubeletConfiguration":
				nodeComponents = append(nodeComponents, "kubelet")
			case "KubeProxyConfiguration":
				nodeComponents = append(nodeComponents, "kube-proxy")
			}
		}
		render.DesiredVersion = desiredVersion
		render.ApplyMode = opts.mode
		// Check that every node's configuration renders before contacting any
		// node; each node's request is rendered for its agent once its status
		// says which operation kinds it advertises.
		check := render
		check.ForThisRelease()
		if _, err := configapply.RenderNodeConfigurationChange(check); err != nil {
			return activatedClusterConfig{}, fmt.Errorf("render cluster config for %s: %w", node.Name, err)
		}
		prepared = append(prepared, preparedInput{node: node, render: render, components: nodeComponents})
	}
	result := make(map[string]string, len(nodes))
	for i := range prepared {
		input := &prepared[i]
		node := input.node
		nodeCtx, err := managementContextForNode(ctx, opts.configPath, node.Name)
		if err != nil {
			return activatedClusterConfig{}, err
		}
		conn, err := dialKatlcAgent(nodeCtx, node.ManagementEndpoint().String())
		if err != nil {
			return activatedClusterConfig{}, fmt.Errorf("connect %s to apply cluster config: %w", node.Name, err)
		}
		status, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			_ = conn.Close()
			step := configuredCredentialsStep(opts.configPath, "the same command", 0)
			explained := managementReadError(resolveCandidate(savedContextOnDisk(), loaded.ClusterName, node, inventory.HostPort{}, 0).managementCheck(step), err)
			if change := opts.addressChange; change != nil && change.Node == node.Name && addressHintApplies(err, addressUnverified) {
				return activatedClusterConfig{}, fmt.Errorf("status %s before cluster config apply: %w; %s", node.Name, explained, movedHint(node.Name, change.desiredEndpoint, opts.configPath))
			}
			return activatedClusterConfig{}, fmt.Errorf("status %s before cluster config apply: %w", node.Name, explained)
		}
		if err := verifyPlannedStatus(managementTarget{nodeName: node.Name, endpoint: node.ManagementEndpoint(), enrollmentID: node.EnrollmentID, machineID: node.MachineID}, status); err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, err
		}
		if err := validateClusterNodeLifecycle(node, status); err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, err
		}
		if isClusterJoinCandidate(status.GetCurrentGenerationId()) {
			candidate, generationErr := conn.Client.GetGeneration(ctx, &agentapi.GetGenerationRequest{GenerationId: status.GetCurrentGenerationId()})
			if generationErr != nil {
				_ = conn.Close()
				return activatedClusterConfig{}, fmt.Errorf("inspect replacement generation on %s: %w", node.Name, generationErr)
			}
			if candidate.GetCommitState() != generation.CommitStateCommitted || candidate.GetHealthState() != generation.HealthStateHealthy {
				_ = conn.Close()
				return activatedClusterConfig{}, fmt.Errorf("node %s has an unfinished join; run 'katlctl node join %s --config %s' before applying configuration", node.Name, node.Name, opts.configPath)
			}
		}
		input.render.ForAgent(status.GetSupportedOperationKinds())
		extensions = append(extensions, extensionPlanEntries(loaded.Extensions, node.Name, input.render.ExtensionAdmission)...)
		input.configYAML, err = configapply.RenderNodeConfigurationChange(input.render)
		if err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, fmt.Errorf("render cluster config for %s: %w", node.Name, err)
		}
		validation, err := conn.Client.ValidateConfig(ctx, &agentapi.ValidateConfigRequest{
			ApiVersion: operation.APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: opts.rolloutID + "-stage-" + node.Name,
			Actor: "katlctl cluster apply", ExpectedEnrollmentId: status.EnrollmentId, ExpectedInventoryNodeName: status.InventoryNodeName,
			ExpectedMachineId: status.MachineId, ExpectedCurrentGenerationId: status.CurrentGenerationId, ApplyMode: opts.mode,
			CandidateGenerationId: generationID, NodeName: node.Name, ConfigYaml: string(input.configYAML),
			DestructiveStorageAcknowledgements: slices.Clone(opts.destructiveStorageAcknowledgements),
			VolumeRebinds:                      slices.Clone(opts.volumeRebinds),
		})
		if err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, fmt.Errorf("validate cluster config on %s: %w", node.Name, configCompatibilityError(err))
		}
		if !validation.Accepted {
			_ = conn.Close()
			return activatedClusterConfig{}, fmt.Errorf("node %s rejected cluster config: %s", node.Name, clusterConfigRejection(node.Name, validation))
		}
		if err := clusterApplyProgress(opts.progress, "phase=config-validation node=%s status=succeeded", node.Name); err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, err
		}
		input.machineID = status.MachineId
		input.currentGeneration = status.CurrentGenerationId
		input.kubernetesState = strings.TrimSpace(status.GetKubernetes().GetState())
		input.noChanges = validation.NoChanges
		input.acceptedApplyMode = validation.AcceptedApplyMode
		input.changedDomains = slices.Clone(validation.ChangedDomains)
		// Keys are saved while every node is still unchanged, so a key file
		// that cannot be written stops the rollout before it starts.
		if !opts.plan {
			input.volumeKeys, err = saveVolumeKeys(opts.configPath, node.Name, validation.GetEncryptedVolumeCreations(), progress)
			if err != nil {
				_ = conn.Close()
				return activatedClusterConfig{}, err
			}
		}
		for _, warning := range validation.GetWarnings() {
			if err := clusterApplyProgress(opts.progress, "node=%s warning=%s", node.Name, warning); err != nil {
				_ = conn.Close()
				return activatedClusterConfig{}, err
			}
		}
		input.diagnostics = slices.Clone(validation.Diagnostics)
		if warning := stateEncryptionWarning(input.render.Manifest, status); warning != "" {
			input.diagnostics = append(input.diagnostics, warning)
		}
		input.changes = configPlanChanges(validation)
		input.containerdRuntimes = containerdRuntimeReport(validation.GetContainerdRuntimes())
		for _, diagnostic := range input.diagnostics {
			if err := clusterApplyProgress(opts.progress, "node=%s warning=%s", node.Name, diagnostic); err != nil {
				_ = conn.Close()
				return activatedClusterConfig{}, err
			}
		}
		_ = conn.Close()
		// Host files can already match after a failed Kubernetes rollout.
		// Each component owns convergence against its observed state.
		for _, component := range input.components {
			components[component] = true
		}
		if validation.NoChanges {
			if len(validation.Diagnostics) > 0 {
				return activatedClusterConfig{}, fmt.Errorf("node %s configuration files match, but runtime state is not current: %s", node.Name, strings.Join(validation.Diagnostics, "; "))
			}
			result[node.Name] = status.CurrentGenerationId
			if err := clusterApplyProgress(opts.progress, "phase=node-config node=%s status=unchanged", node.Name); err != nil {
				return activatedClusterConfig{}, err
			}
			continue
		}
		if validation.AcceptedApplyMode != generation.ApplyModeLive && validation.AcceptedApplyMode != generation.ApplyModeNextBoot {
			return activatedClusterConfig{}, fmt.Errorf("node %s returned unsupported apply mode %s", node.Name, validation.AcceptedApplyMode)
		}
	}

	notConfigured := 0
	for _, input := range prepared {
		if input.kubernetesState == "not-configured" {
			notConfigured++
		}
	}
	preBootstrap := len(prepared) > 0 && notConfigured == len(prepared)
	if notConfigured > 0 && !preBootstrap {
		for _, input := range prepared {
			if input.kubernetesState == "not-configured" {
				return activatedClusterConfig{}, fmt.Errorf("node %s has not joined Kubernetes; run 'katlctl node join %s --config %s', or use --node to configure nodes separately", input.node.Name, input.node.Name, opts.configPath)
			}
		}
	}
	for _, input := range prepared {
		node := input.node
		if input.noChanges || opts.plan {
			continue
		}
		nodeCtx, err := managementContextForNode(ctx, opts.configPath, node.Name)
		if err != nil {
			return activatedClusterConfig{}, err
		}
		conn, err := dialKatlcAgent(nodeCtx, node.ManagementEndpoint().String())
		if err != nil {
			return activatedClusterConfig{}, fmt.Errorf("connect %s to apply cluster config: %w", node.Name, err)
		}
		if err := clusterApplyProgress(opts.progress, "phase=node-config node=%s status=started", node.Name); err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, err
		}
		operationKind, err := configApplyOperationKind(input.acceptedApplyMode)
		if err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, fmt.Errorf("apply cluster config on %s: %w", node.Name, err)
		}
		keysReference, err := stageVolumeKeys(nodeCtx, conn.Client, &agentapi.StageRecoveryKeysRequest{
			ExpectedEnrollmentId: node.EnrollmentID, ExpectedInventoryNodeName: node.Name,
			ExpectedMachineId: input.machineID, ExpectedCurrentGenerationId: input.currentGeneration,
		}, input.volumeKeys, progress)
		if err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, fmt.Errorf("apply cluster config on %s: %w", node.Name, err)
		}
		accepted, err := conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{
			ApiVersion: operation.APIVersion, Kind: "SubmitOperationRequest", ClientRequestId: opts.rolloutID + "-stage-" + node.Name,
			OperationKind: operationKind, Actor: "katlctl cluster apply", ExpectedEnrollmentId: node.EnrollmentID, ExpectedInventoryNodeName: node.Name,
			ExpectedMachineId: input.machineID, ExpectedCurrentGenerationId: input.currentGeneration,
			ConfigApply: &agentapi.ConfigApplyOperationRequest{CandidateGenerationId: generationID, ApplyMode: opts.mode, NodeName: node.Name, ConfigYaml: string(input.configYAML), DestructiveStorageAcknowledgements: slices.Clone(opts.destructiveStorageAcknowledgements), VolumeRebinds: slices.Clone(opts.volumeRebinds), RecoveryKeysReference: keysReference},
		})
		if err != nil {
			_ = conn.Close()
			return activatedClusterConfig{}, fmt.Errorf("apply cluster config on %s: %w", node.Name, err)
		}
		terminal, err := waitClusterApplyNodeConfig(ctx, conn.Client, accepted, node.Name, opts.progress)
		recordVolumeKeys(input.volumeKeys, appliedVolumes(terminal.GetEncryptedVolumes()), progress)
		if err == nil {
			err = operationResultError(terminal)
		}
		_ = conn.Close()
		if err != nil {
			return activatedClusterConfig{}, fmt.Errorf("apply cluster config on %s: %w", node.Name, err)
		}
		nodeStatus := "succeeded"
		if input.acceptedApplyMode == generation.ApplyModeNextBoot {
			nodeStatus = "staged-next-boot reboot-required"
		}
		if err := clusterApplyProgress(opts.progress, "phase=node-config node=%s status=%s", node.Name, nodeStatus); err != nil {
			return activatedClusterConfig{}, err
		}
		activatedGeneration := strings.TrimSpace(terminal.GetCandidateGenerationId())
		if activatedGeneration == "" {
			activatedGeneration = generationID
			if terminal.GetGenerationCommitState() == operation.GenerationCommitAbandoned {
				activatedGeneration = input.currentGeneration
			}
		}
		result[node.Name] = activatedGeneration
	}
	var stagedNodes []string
	var nodePlans []clusterConfigNodePlan
	for _, input := range prepared {
		nodePlans = append(nodePlans, clusterConfigNodePlan{Node: input.node.Name, ApplyMode: input.acceptedApplyMode, NoChanges: input.noChanges, ChangedDomains: input.changedDomains, Diagnostics: input.diagnostics, Changes: input.changes, ContainerdRuntimes: input.containerdRuntimes})
		if input.acceptedApplyMode == generation.ApplyModeNextBoot {
			stagedNodes = append(stagedNodes, input.node.Name)
		}
	}
	sort.Strings(stagedNodes)
	return activatedClusterConfig{
		extensions:   extensions,
		nodePlans:    nodePlans,
		generations:  result,
		components:   components,
		preBootstrap: preBootstrap,
		stagedNodes:  stagedNodes,
	}, nil
}

// clusterNodeAdmissions reads what one of nodes already holds.
func clusterNodeAdmissions(configPath string, nodes []inventory.Node) nodeAdmissionReader {
	return func(ctx context.Context, name string) (nodeAdmissions, error) {
		index := slices.IndexFunc(nodes, func(node inventory.Node) bool { return node.Name == name })
		if index < 0 {
			return nodeAdmissions{}, nil
		}
		nodeCtx, err := managementContextForNode(ctx, configPath, name)
		if err != nil {
			return nodeAdmissions{}, err
		}
		conn, err := dialKatlcAgent(nodeCtx, nodes[index].ManagementEndpoint().String())
		if err != nil {
			return nodeAdmissions{}, err
		}
		defer conn.Close()
		status, err := conn.Client.GetNodeStatus(nodeCtx, &agentapi.GetNodeStatusRequest{})
		if err != nil {
			return nodeAdmissions{}, err
		}
		records, _, err := fetchExtensionAdmissions(nodeCtx, conn.Client, name, "")
		if err != nil {
			return nodeAdmissions{}, err
		}
		held := nodeAdmissions{records: records.Records}
		if slices.Contains(status.GetSupportedOperationKinds(), configapply.OperationKindExtensionAdmission) {
			held.running = status.GetSystemExtensions()
		}
		return held, nil
	}
}

// stateEncryptionWarning says that a configuration asks for other state
// encryption than the node has, which an apply leaves as it is.
func stateEncryptionWarning(desired manifest.Manifest, status *agentapi.NodeStatus) string {
	want := desired.Install.State.EncryptionType()
	actual := status.GetStateEncryption().GetActualType()
	if want == actual || actual == "" && want == manifest.EncryptionNone {
		return ""
	}
	has := "not encrypted"
	if actual == manifest.EncryptionLUKS2 {
		has = "encrypted"
	}
	return fmt.Sprintf("storage.state.encryption is set only at install: the configuration asks for %s and the node's state is %s; this apply does not change it, reinstall the node to change it", want, has)
}

func validateClusterNodeLifecycle(node inventory.Node, status *agentapi.NodeStatus) error {
	kubernetes := status.GetKubernetes()
	if kubernetes == nil || strings.TrimSpace(kubernetes.GetState()) == "" || strings.TrimSpace(kubernetes.GetState()) == "not-configured" {
		return nil
	}
	observedName := strings.TrimSpace(kubernetes.GetNodeName())
	// The agent withholds the name when it cannot vouch for it, and then the
	// role is no basis for a change either.
	if observedName == "" {
		reason := firstNonEmpty(status.GetBootHealthDiagnostic(), kubernetes.GetFailureReason(), "the node did not report its Kubernetes node name")
		return fmt.Errorf("refusing operation for node %q at %s: its Kubernetes node name cannot be confirmed: %s", node.Name, node.Address, reason)
	}
	if observedName != node.Name {
		return fmt.Errorf(
			"refusing operation for node %q at %s: the host is enrolled in Kubernetes as %q; enrolled node rename is unsupported; restore spec.nodes[].name to %q, or plan 'katlctl node wipe %s --config <previous-config> --plan' before reinstalling it with the new name; no node was wiped",
			node.Name, node.Address, observedName, observedName, observedName,
		)
	}
	observedRole := strings.TrimSpace(kubernetes.GetRole())
	if observedRole != "" && observedRole != string(node.SystemRole) {
		return fmt.Errorf(
			"refusing operation for node %q: desired role is %q but the enrolled Kubernetes role is %q; role changes require 'katlctl node wipe %s --config <current-config> --plan', reinstall with the desired role, then node join; no node was wiped",
			node.Name, node.SystemRole, observedRole, node.Name,
		)
	}
	return nil
}

func clusterConfigRejection(node string, validation *agentapi.ConfigValidationResult) string {
	if validation == nil {
		return "node returned an empty validation result"
	}
	diagnostics := strings.TrimSpace(strings.Join(validation.Diagnostics, "; "))
	if strings.Contains(diagnostics, configapply.DomainSystemRole+":") {
		diagnostics += fmt.Sprintf(
			"; keep the node in its current config and plan 'katlctl node wipe %s --config <current-config> --plan', then reinstall it with the desired role and retry; no node was wiped",
			node,
		)
	}
	failure := strings.TrimSpace(validation.FailureReason)
	if diagnostics == "" {
		return configCompatibilityDiagnostic(firstNonEmpty(failure, "configuration was rejected without a diagnostic"))
	}
	if failure == "" || failure == diagnostics || (strings.HasPrefix(failure, "config apply ") && strings.Contains(failure, " request rejected for ")) {
		return configCompatibilityDiagnostic(diagnostics)
	}
	return configCompatibilityDiagnostic(failure + "; " + diagnostics)
}

func clusterApplyProgress(w io.Writer, format string, args ...any) error {
	if w == nil {
		return nil
	}
	_, err := fmt.Fprintf(w, "cluster apply "+format+"\n", args...)
	return err
}

func waitClusterApplyNodeConfig(ctx context.Context, client agentapi.KatlcAgentClient, accepted *agentapi.OperationAccepted, node string, progress io.Writer) (*agentapi.OperationStatus, error) {
	if accepted == nil || strings.TrimSpace(accepted.OperationId) == "" {
		return nil, fmt.Errorf("agent returned an empty operation acceptance")
	}
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	status := accepted.InitialStatus
	lastPhase := ""
	for {
		if status == nil {
			var err error
			status, err = client.GetOperation(waitCtx, &agentapi.GetOperationRequest{OperationId: accepted.OperationId, IncludeDiagnostics: "normal"})
			if err != nil {
				return nil, err
			}
		}
		phase := firstNonEmpty(status.Phase, "pending")
		if phase != lastPhase {
			if err := clusterApplyProgress(progress, "phase=node-config node=%s step=%s status=running", node, phase); err != nil {
				return nil, err
			}
			lastPhase = phase
		}
		if status.Terminal {
			return status, nil
		}
		if err := agentapi.Unrecovered(status); err != nil {
			return nil, err
		}
		status = nil
		select {
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func orderControlPlanes(nodes []inventory.Node, coordinator string) ([]inventory.Node, error) {
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	ordered := make([]inventory.Node, 0, len(nodes))
	var coordinatorNode *inventory.Node
	for i := range nodes {
		if nodes[i].Name == coordinator {
			copy := nodes[i]
			coordinatorNode = &copy
		} else {
			ordered = append(ordered, nodes[i])
		}
	}
	if coordinatorNode == nil {
		return nil, fmt.Errorf("coordinator %q is not a control-plane node", coordinator)
	}
	return append(ordered, *coordinatorNode), nil
}

func orderKubeletNodes(nodes, controlPlanes []inventory.Node, coordinator string) ([]inventory.Node, error) {
	orderedControlPlanes, err := orderControlPlanes(controlPlanes, coordinator)
	if err != nil {
		return nil, err
	}
	coordinatorNode := orderedControlPlanes[len(orderedControlPlanes)-1]
	remaining := make([]inventory.Node, 0, len(nodes)-1)
	for _, node := range nodes {
		if node.Name != coordinatorNode.Name {
			remaining = append(remaining, node)
		}
	}
	sort.Slice(remaining, func(i, j int) bool { return remaining[i].Name < remaining[j].Name })
	return append([]inventory.Node{coordinatorNode}, remaining...), nil
}

func waitKubeadmControlPlaneConfig(ctx context.Context, client agentapi.KatlcAgentClient, id, component, node string, progress io.Writer) (*agentapi.OperationStatus, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	lastPhase := ""
	for {
		status, err := client.GetOperation(ctx, &agentapi.GetOperationRequest{OperationId: id, IncludeDiagnostics: "normal"})
		if err != nil {
			return nil, err
		}
		phase := firstNonEmpty(status.Phase, "pending")
		if phase != lastPhase {
			if err := clusterApplyProgress(progress, "component=%s node=%s phase=%s status=running", component, node, phase); err != nil {
				return nil, err
			}
			lastPhase = phase
		}
		if status.Terminal {
			return status, nil
		}
		if err := agentapi.Unrecovered(status); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// clusterApplyAddressChange records a worker that answers at Current and whose
// configuration places it at Desired after its next boot.
type clusterApplyAddressChange struct {
	Node    string `json:"node"`
	Current string `json:"current"`
	Desired string `json:"desired"`

	desiredEndpoint inventory.HostPort
	// move is the verified move the change stages, for the refusals that need it.
	move move
}

// nodeEndpointFlag validates an --endpoint that names where one selected node
// answers now, and returns the endpoint to check it at. Every command that
// accepts the flag for a node whose management.address may already name a new
// address resolves it here.
func nodeEndpointFlag(configPath, endpoint string, selectedNodes []string) (inventory.HostPort, error) {
	if strings.TrimSpace(configPath) == "" {
		return inventory.HostPort{}, fmt.Errorf("--endpoint requires --config")
	}
	selected := slices.Compact(slices.Sorted(slices.Values(selectedNodes)))
	if len(selected) != 1 {
		return inventory.HostPort{}, fmt.Errorf("--endpoint names one node's current address; select that node with exactly one --node NAME")
	}
	name := selected[0]
	current, err := parseEndpointFlag(endpoint)
	if err != nil {
		return inventory.HostPort{}, err
	}
	inv, err := readManagementInventory(configPath)
	if err != nil {
		return inventory.HostPort{}, err
	}
	index := slices.IndexFunc(inv.Nodes, func(node inventory.Node) bool { return node.Name == name })
	if index < 0 {
		return inventory.HostPort{}, fmt.Errorf("node %q is not in the config; use a node name from the complete ClusterConfig", name)
	}
	if inv.Nodes[index].ManagementEndpoint().IsZero() {
		return inventory.HostPort{}, fmt.Errorf("node %s has no management.address in %s; set it to the node's new address", name, configPath)
	}
	return current, nil
}

// clusterApplyMove applies the role policies to a node that answered at
// --endpoint on a host other than its management.address.
func clusterApplyMove(m move, opts kubeadmControlPlaneConfigOptions) (*clusterApplyAddressChange, error) {
	switch {
	case m.from.candidate.role == inventory.RoleControlPlane:
		ctx, err := clusterApplyMoveContext(opts.configPath, m.from.candidate.node)
		if err != nil {
			return nil, err
		}
		return nil, m.refuse(refuseControlPlane, ctx)
	case opts.mode == generation.ApplyModeLive:
		return nil, m.refuse(refuseLiveMove, moveContext{})
	}
	return &clusterApplyAddressChange{Node: m.from.candidate.node, Current: m.from.candidate.endpoint.Host.String(), Desired: m.to.Host.String(), desiredEndpoint: m.to, move: m}, nil
}

// clusterApplyMoveContext reads the topology and the moved node's
// kubernetes.address pin that a move refusal's remedy depends on.
func clusterApplyMoveContext(configPath, node string) (moveContext, error) {
	inv, err := readManagementInventory(configPath)
	if err != nil {
		return moveContext{}, err
	}
	return moveContext{configPath: configPath, shape: clusterShapeOf(inv), pinned: kubernetesPin(inv, node)}, nil
}
