package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/handoff"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/spf13/cobra"
)

const (
	maxInstallResponseSize = 1 << 20
	installApplyCreator    = "katlctl install apply"
)

type installApplyOptions struct {
	endpoint                           string
	configPath                         string
	nodeName                           string
	destructiveStorageAcknowledgements []string
	noWait                             bool
	plan                               bool
	timeout                            time.Duration
	output                             string
	verbose                            bool
	katlosImageURL                     string
	katlosImageMetadata                string
	// katlosImage is the image the two flags name, or empty.
	katlosImage manifest.KatlosImage
}

type installStatusOptions struct {
	configPath string
	nodeName   string
	endpoint   string
	timeout    time.Duration
	output     string
}

type installSSHOptions struct {
	endpoint   string
	configPath string
	nodeName   string
	timeout    time.Duration
	output     string
}

type installSSHReport struct {
	APIVersion         string `json:"apiVersion"`
	Kind               string `json:"kind"`
	Endpoint           string `json:"endpoint"`
	SelectedNode       string `json:"selectedNode"`
	Account            string `json:"account"`
	AuthorizedKeyCount int    `json:"authorizedKeyCount"`
}

type installHandoffReport struct {
	ExternalWorker bool `json:"-"`
	configPath     string
	// awaitsBoot means the command goes on to wait for the node to come back.
	awaitsBoot bool
	// unchecked means the node reboots but this configuration has no
	// workstation credentials to check it with.
	unchecked    bool
	Skipped      bool                  `json:"skipped,omitempty"`
	SkipReason   string                `json:"skipReason,omitempty"`
	APIVersion   string                `json:"apiVersion"`
	Kind         string                `json:"kind"`
	Endpoint     string                `json:"endpoint"`
	SelectedNode string                `json:"selectedNode,omitempty"`
	Handoff      handoff.HandoffStatus `json:"handoff"`
}

func newInstallCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{Use: "install", Short: "KatlOS installer handoff operations"}
	cmd.AddCommand(newInstallApplyCommand(ctx, stdout, stderr))
	cmd.AddCommand(newInstallSSHCommand(ctx, stdout, stderr))
	cmd.AddCommand(newInstallStatusCommand(ctx, stdout, stderr))
	return cmd
}

func newInstallSSHCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := installSSHOptions{timeout: 30 * time.Second, output: "text"}
	cmd := &cobra.Command{
		Use:   "ssh",
		Short: "Enable key-only SSH on a waiting KatlOS installer",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runInstallSSH(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle containing the selected node's SSH keys")
	cmd.Flags().StringVar(&opts.endpoint, "endpoint", "", "installer address or HTTP(S) base URL; overrides the selected node's bootstrap address")
	cmd.Flags().StringVar(&opts.nodeName, "node", "", "configured node name or bootstrap address; required unless the config contains one node")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "SSH access handoff timeout")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	return cmd
}

func newInstallApplyCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := installApplyOptions{timeout: 30 * time.Minute, output: "text"}
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Apply a ClusterConfig YAML or config bundle to waiting KatlOS installers",
		Long: `Install nodes from their ClusterConfig. This replaces each selected system disk;
data volumes follow their configured wipe policy. The node must be running the
installer (port 8080). For an already installed node, use cluster apply to change
configuration or cluster bootstrap to start Kubernetes.

Without --node, visit every configured node and skip installers that are not
waiting for configuration or have no reachable handoff service. Only nodes that
report a waiting state receive configuration, and the command fails when no
node was waiting. Use --verbose to log each skipped node and the reason. With
multiple nodes, JSON output is an array of reports, including skipped nodes and
their reasons.
Use --node to select one node before overriding its address with --endpoint.

Before it contacts any installer, the command checks the provenance of every
bundle: selection in ClusterConfig YAML and lists the verdicts. An invalid
attestation stops it before any node is installed. --plan stops after the
verdicts.

An installer that carries no KatlOS image, such as katl-installer.efi started
from the system disk, needs one named: pass --katlos-image-url and
--katlos-image-metadata with the ClusterConfig. The installer downloads that
image instead of any it carries.

The command waits for each installation to finish, then for the node to come
back from its first reboot and report healthy on its management address.
If the node does not answer within --timeout, the command fails
and names the console and status checks to run next. Use --no-wait to return
after the installer accepts the configuration.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runInstallApply(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	cmd.Flags().StringVar(&opts.endpoint, "endpoint", "", "installer address or HTTP(S) base URL; overrides the selected node's bootstrap address")
	cmd.Flags().StringVar(&opts.nodeName, "node", "", "configured node name or bootstrap address; defaults to all configured nodes")
	cmd.Flags().StringVar(&opts.katlosImageURL, "katlos-image-url", "", "URL the installer downloads the KatlOS install image from; needs a ClusterConfig")
	cmd.Flags().StringVar(&opts.katlosImageMetadata, "katlos-image-metadata", "", "install image metadata JSON published with --katlos-image-url")
	cmd.Flags().StringArrayVar(&opts.destructiveStorageAcknowledgements, "acknowledge-storage-wipe", nil, "deprecated: wipe intent is configured by wipe: true")
	_ = cmd.Flags().MarkHidden("acknowledge-storage-wipe")
	cmd.Flags().BoolVar(&opts.plan, "plan", false, "report the provenance of the selected system extensions without contacting an installer; needs a ClusterConfig")
	cmd.Flags().BoolVar(&opts.noWait, "no-wait", false, "return after the installer accepts the bundle")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "per-node wait timeout for the install and, separately, for its first boot")
	cmd.Flags().BoolVarP(&opts.verbose, "verbose", "v", false, "log skipped nodes and the reason each was skipped")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	return cmd
}

func newInstallStatusCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := installStatusOptions{timeout: 15 * time.Second, output: "text"}
	cmd := &cobra.Command{
		Use:   "status [NODE]",
		Short: "Report a waiting or running KatlOS installer",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if err := selectHostNode(command, &opts.nodeName, args); err != nil {
				return err
			}
			return runInstallStatus(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	cmd.Flags().StringVar(&opts.nodeName, "node", "", "configured node name (alternative to NODE); optional for one node")
	cmd.Flags().StringVar(&opts.endpoint, "endpoint", "", "installer IP, host, host:port, or HTTP(S) base URL (defaults to the selected node's management address with --config)")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "status request timeout")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	return cmd
}

func runInstallApply(ctx context.Context, opts installApplyOptions, stdout, stderr io.Writer) error {
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	acknowledgements, err := normalizeDestructiveStorageAcknowledgements(opts.destructiveStorageAcknowledgements)
	if err != nil {
		return err
	}
	opts.katlosImage, err = loadKatlosImagePlanningInput(opts.katlosImageURL, opts.katlosImageMetadata)
	if err != nil {
		return err
	}
	managementIdentities, err := managementPlanningIfSource(opts.configPath, stderr)
	if err != nil {
		return fmt.Errorf("prepare management access: %w", err)
	}
	inv, err := readManagementInventory(opts.configPath)
	if err != nil {
		return err
	}
	if opts.plan && managementIdentities == nil {
		return fmt.Errorf("--plan needs ClusterConfig YAML; the extensions in a config bundle were checked by config bundle")
	}
	inventory := configbundle.BundleManifest{
		Cluster: configbundle.ClusterRecord{BootstrapInventory: inv},
	}
	for _, node := range inv.Nodes {
		inventory.Nodes = append(inventory.Nodes, configbundle.NodeRecord{Name: node.Name})
	}
	planning := configbundle.PlanningInputs{ManagementIdentities: managementIdentities}

	nodes := inventory.Nodes
	allNodes := strings.TrimSpace(opts.nodeName) == "" && strings.TrimSpace(opts.endpoint) == ""
	admitter, admissions, err := admitInstallExtensions(ctx, opts, inventory, planning, allNodes, stderr)
	if err != nil {
		return err
	}
	if opts.plan {
		return writeInstallPlan(stdout, opts.output, admissions)
	}
	if err := writeExtensionPlan(stderr, admissions); err != nil {
		return err
	}
	if !allNodes || len(nodes) == 1 {
		skippedAt, rebooting, err := applyInstallNode(ctx, opts, inventory, planning, admitter, acknowledgements, allNodes, stdout, stderr)
		if err != nil {
			return err
		}
		if skippedAt != "" {
			return fmt.Errorf("no waiting installer found at %s; boot the node from KatlOS installer media, then check the installer address or pass --endpoint with its current address%s", skippedAt, skipDetailHint(opts))
		}
		if rebooting != nil {
			return awaitInstalledNode(ctx, opts, *rebooting, stderr)
		}
		return nil
	}
	var failures []error
	installed := 0
	var rebooting []installedNode
	reports := []json.RawMessage{}
	for _, node := range nodes {
		nodeOpts := opts
		nodeOpts.nodeName = node.Name
		var output bytes.Buffer
		writer := stdout
		if opts.output == "json" {
			writer = &output
		}
		skippedAt, installedNode, err := applyInstallNode(ctx, nodeOpts, inventory, planning, admitter, acknowledgements, true, writer, stderr)
		if err != nil {
			failures = append(failures, fmt.Errorf("node %s: %w", node.Name, err))
		} else if skippedAt == "" {
			installed++
		}
		if installedNode != nil {
			rebooting = append(rebooting, *installedNode)
		}
		if output.Len() > 0 {
			reports = append(reports, json.RawMessage(output.Bytes()))
		}
	}
	// The install loop finishes first, so the nodes reboot together and their
	// waits overlap in time.
	for _, node := range rebooting {
		if err := awaitInstalledNode(ctx, opts, node, stderr); err != nil {
			failures = append(failures, fmt.Errorf("node %s: %w", node.name, err))
		}
	}
	if opts.output == "json" {
		if err := json.NewEncoder(stdout).Encode(reports); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) == 0 && installed == 0 {
		return fmt.Errorf("no waiting installer found for any configured node; boot the nodes from KatlOS installer media, then check their management addresses or select one with --node and pass --endpoint with its installer address%s", skipDetailHint(opts))
	}
	return errors.Join(failures...)
}

// admitInstallExtensions admits the bundle selections of every node this command
// may install, before it contacts any installer, so that a refused selection
// installs no node. The returned admitter makes each node's compilation fetch
// what was judged here. It is nil when there is nothing to admit: a config
// bundle was admitted when it was compiled.
func admitInstallExtensions(ctx context.Context, opts installApplyOptions, cluster configbundle.BundleManifest, planning configbundle.PlanningInputs, allNodes bool, stderr io.Writer) (configbundle.ExtensionAdmitter, []extensionPlanEntry, error) {
	selects, err := sourceHasSystemExtensions(opts.configPath)
	if err != nil || !selects {
		return nil, nil, err
	}
	if !allNodes || len(cluster.Nodes) == 1 {
		name, err := selectInstallNode(cluster, opts.nodeName)
		if err != nil {
			return nil, nil, err
		}
		planning.Nodes = []string{name}
	}
	planning.KatlosImage = opts.katlosImage

	admitter := newExtensionAdmitter(ctx, stderr, nil)
	admissionCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	planned, err := configbundle.PlanConfiguration(configbundle.BuildRequest{
		Context:           admissionCtx,
		SourcePath:        opts.configPath,
		Planning:          planning,
		ExtensionAdmitter: admitter,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("compile --config %s: %w", opts.configPath, explainAdmissionError(err))
	}
	return admitter, compiledExtensionEntries(planned.SystemExtensionReport), nil
}

func writeInstallPlan(out io.Writer, output string, admissions []extensionPlanEntry) error {
	if output == "json" {
		return json.NewEncoder(out).Encode(struct {
			Extensions []extensionPlanEntry `json:"extensions"`
		}{append([]extensionPlanEntry{}, admissions...)})
	}
	if len(admissions) == 0 {
		_, err := fmt.Fprintln(out, "no system extensions are selected; there is no provenance to check")
		return err
	}
	return writeExtensionPlan(out, admissions)
}

// reportSkippedInstall keeps skipped nodes in JSON reports but logs them in text
// mode only with --verbose, so routine bulk runs show just the nodes installed.
func reportSkippedInstall(opts installApplyOptions, report installHandoffReport, stdout, stderr io.Writer) error {
	if opts.output == "json" {
		return writeInstallReport(stdout, opts.output, report)
	}
	if !opts.verbose {
		return nil
	}
	_, err := fmt.Fprintf(stderr, "skipping node %s at %s: %s\n", report.SelectedNode, report.Endpoint, report.SkipReason)
	return err
}

func skipDetailHint(opts installApplyOptions) string {
	if opts.verbose || opts.output == "json" {
		return ""
	}
	return "; rerun with --verbose to see why each node was skipped"
}

// applyInstallNode installs the selected node. When no installer at the node's
// endpoint is waiting for configuration, it reports the node as skipped and
// returns that endpoint.
func applyInstallNode(ctx context.Context, opts installApplyOptions, cluster configbundle.BundleManifest, planning configbundle.PlanningInputs, admitter configbundle.ExtensionAdmitter, acknowledgements []string, skipUnavailable bool, stdout, stderr io.Writer) (string, *installedNode, error) {
	nodeName, err := selectInstallNode(cluster, opts.nodeName)
	if err != nil {
		return "", nil, err
	}
	endpoint, err := resolveNodeInstaller(opts.endpoint, nodeName, cluster.Cluster.BootstrapInventory)
	if err != nil {
		return "", nil, err
	}

	waitCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	client := newInstallerClient(requestTimeout(opts.timeout))
	before, err := fetchInstallStatus(waitCtx, client, endpoint)
	if err != nil {
		// Installed nodes stop serving handoff after reboot. Bulk installation
		// selects only nodes positively observed waiting for configuration.
		if skipUnavailable && ctx.Err() == nil {
			report := newInstallHandoffReport(endpoint, nodeName, before)
			report.Skipped = true
			report.SkipReason = fmt.Sprintf("handoff unavailable: %v", err)
			return endpoint, nil, reportSkippedInstall(opts, report, stdout, stderr)
		}
		return "", nil, err
	}
	if before.State != handoff.HandoffWaiting {
		report := newInstallHandoffReport(endpoint, nodeName, before)
		report.Skipped = true
		report.SkipReason = fmt.Sprintf("installer state=%s", before.State)
		return endpoint, nil, reportSkippedInstall(opts, report, stdout, stderr)
	}
	// Prepare only waiting nodes. A named image is each node's release target;
	// otherwise the installer's own is.
	extensions := configbundle.PlanningInputs{Nodes: []string{nodeName}, KatlosImage: opts.katlosImage}
	if manifest.KatlosImageEmpty(opts.katlosImage) {
		extensions, err = installExtensionPlanning(opts.configPath, nodeName, endpoint, before)
		if err != nil {
			return "", nil, err
		}
	}
	extensions.ManagementIdentities = planning.ManagementIdentities
	config, err := loadKatlConfig(waitCtx, opts.configPath, installApplyCreator, extensions, admitter, stderr)
	if err != nil {
		return "", nil, err
	}
	if !config.Source && !manifest.KatlosImageEmpty(opts.katlosImage) {
		return "", nil, fmt.Errorf("--katlos-image-url and --katlos-image-metadata need a ClusterConfig: config bundle %s already records its KatlOS image; pass the ClusterConfig it was compiled from with --config", opts.configPath)
	}
	archive := config.Archive
	selected, err := configbundle.ReadSelectedNode(bytes.NewReader(archive), configbundle.ReadOptions{
		ExpectedDigest:          config.Bundle.Digest,
		NodeName:                nodeName,
		AllowMissingKatlosImage: true,
	})
	if err != nil {
		return "", nil, fmt.Errorf("select node from compiled cluster config: %w", err)
	}
	// An installer of an earlier release does not enforce the policy.
	if err := systemextensionbundle.RequireAdmissions(selected.InstallManifest.Node, selected.Node.SystemExtensionAdmissions, selected.InstallManifest.KatlosImage.ExtensionRelease); err != nil {
		return "", nil, fmt.Errorf("node %s: %w; no node was changed. Install from the original ClusterConfig with the current katlctl", nodeName, err)
	}
	if selected.InstallManifest.Node.Identity.Management.Empty() {
		return "", nil, fmt.Errorf("selected install bundle has no management identity; rebuild it with this katlctl release before installing")
	}
	if extensions.KatlosImage.SHA256 != "" {
		current, err := fetchInstallStatus(waitCtx, client, endpoint)
		if err != nil {
			return "", nil, err
		}
		if before.Image.SHA256 != current.Image.SHA256 {
			return "", nil, fmt.Errorf("installer release changed while preparing extensions; rerun install apply")
		}
	}

	if warning := weakSystemDiskWarning(nodeName, selected.InstallManifest.Install.TargetDisk); warning != "" {
		fmt.Fprintln(stderr, warning)
	}
	newKeys, err := saveVolumeKeys(opts.configPath, selected.Node.Name, selected.InstallManifest.Install.EncryptedCreations(), stderr)
	if err != nil {
		return "", nil, err
	}
	fmt.Fprintf(stderr, "installing node %s via %s\n", nodeName, endpoint)
	var keysReference string
	if len(newKeys) > 0 {
		keysReference, err = submitRecoveryKeys(waitCtx, client, endpoint, requestKeys(newKeys))
		if err != nil {
			return "", nil, err
		}
	}
	fmt.Fprintf(stderr, "%s: sending %d MiB of configuration to the installer\n", selected.Node.Name, (len(archive)+1<<20-1)>>20)
	// The bundle carries extension images, so its transfer is bounded by
	// --timeout rather than by the timeout for one status request.
	accepted, err := submitInstallBundle(waitCtx, newInstallerClient(0), endpoint, archive, selected.BundleDigest, selected.Node.Name, keysReference, acknowledgements)
	if err != nil {
		return "", nil, withStorageNextStep(withImageNextStep(err, config.Source), opts, selected.Node.Name)
	}
	report := newInstallHandoffReport(endpoint, selected.Node.Name, accepted)
	report.configPath = opts.configPath
	report.ExternalWorker = selected.InstallManifest.Node.Kubernetes.External
	if opts.noWait {
		return "", nil, writeInstallReport(stdout, opts.output, report)
	}
	status, err := waitForInstall(waitCtx, client, endpoint, accepted, stderr)
	if err != nil {
		return "", nil, err
	}
	report.Handoff = status
	recordVolumeKeys(newKeys, status.EncryptedVolumes, stderr)
	rebooting := status.InstallStatus.Phase() == installstatus.PhaseRebooting
	var target managementTarget
	var targetErr error
	if rebooting {
		// The node is bound once, before the report says whether katlctl waits.
		resolveCtx, cancel := context.WithTimeout(ctx, opts.timeout)
		target, targetErr = resolveManagementTarget(resolveCtx, managementTargetOptions{clusterConfigPath: opts.configPath, nodeName: selected.Node.Name})
		cancel()
	}
	report.unchecked = target.identityMissing != nil
	report.awaitsBoot = rebooting && targetErr == nil && !report.unchecked
	if err := writeInstallReport(stdout, opts.output, report); err != nil {
		return "", nil, err
	}
	if targetErr != nil {
		return "", nil, fmt.Errorf("install finished, but cannot find how to reach node %s: %w", selected.Node.Name, targetErr)
	}
	if rebooting {
		return "", &installedNode{name: selected.Node.Name, generationID: status.InstallStatus.InstalledGeneration, target: target}, nil
	}
	if status.InstallStatus.Phase().Failed() {
		// Text output has already printed the failure and its remedy.
		if opts.output == "text" {
			return "", nil, fmt.Errorf("installer finished in %s", status.InstallStatus.State)
		}
		return "", nil, fmt.Errorf("installer finished in %s: %s", status.InstallStatus.State, status.InstallStatus.FailureSummaryFor(opts.configPath))
	}
	return "", nil, nil
}

// installedNode is a node whose installer has requested its first reboot.
type installedNode struct {
	name         string
	generationID string
	target       managementTarget
}

// awaitInstalledNode waits for the installed node to answer on the management
// address of its configuration from its first boot and report that boot
// healthy. waitNodeBootHealth owns the polling and the stall guidance.
func awaitInstalledNode(ctx context.Context, opts installApplyOptions, node installedNode, stderr io.Writer) error {
	if node.generationID == "" {
		return fmt.Errorf("installer did not report the installed generation of node %s; check it with 'katlctl node status %s --config %s'", node.name, node.name, opts.configPath)
	}
	target := node.target
	// A config bundle carries no workstation credentials, and a node is never
	// dialled without them: the wait ends here and the operator is told how to
	// get access.
	if target.identityMissing != nil {
		fmt.Fprintf(stderr, "node %s installed and rebooting into generation %s; a config bundle carries no workstation credentials, so katlctl cannot check its boot. After it reboots, run 'katlctl context save --config CLUSTER.yaml' with the configuration this bundle was compiled from.\n", node.name, node.generationID)
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	wait := bootWaitTarget{nodeName: node.name, endpoints: []string{target.endpoint.String()}, flags: " --config " + opts.configPath}
	fmt.Fprintf(stderr, "Waiting up to %s for node %s to come back from the install reboot at %s...\n", opts.timeout, node.name, target.endpoint)
	// A first boot has no earlier agent start to tell apart from.
	conn, _, err := waitNodeBootHealth(withManagementTarget(waitCtx, target), wait, "", node.generationID, nodeRecoveryRequirement{}, "install node="+node.name, stderr)
	if err != nil {
		return fmt.Errorf("install finished, but %w", err)
	}
	_ = conn.Close()
	fmt.Fprintf(stderr, "Node %s is back and healthy on generation %s.\n", node.name, node.generationID)
	return nil
}

func installExtensionPlanning(path, name, endpoint string, status handoff.HandoffStatus) (configbundle.PlanningInputs, error) {
	usesExtensions, err := sourceHasSystemExtensions(path)
	if err != nil || !usesExtensions {
		return configbundle.PlanningInputs{Nodes: []string{name}}, err
	}
	if status.Image.ExtensionRelease == nil {
		return configbundle.PlanningInputs{}, fmt.Errorf("installer does not advertise an exact extension target; boot installer media from the target KatlOS release, or name its image with --katlos-image-url and --katlos-image-metadata")
	}
	if err := status.Image.ExtensionRelease.Validate(); err != nil {
		return configbundle.PlanningInputs{}, err
	}
	layouts := make(map[string]string, len(status.Image.ExtensionRelease.Extensions))
	for _, ref := range status.Image.ExtensionRelease.Extensions {
		layouts[ref] = strings.TrimRight(endpoint, "/") + "/v1/extension-layout/"
	}
	return configbundle.PlanningInputs{
		Nodes:               []string{name},
		KatlosImage:         status.Image,
		ExtensionLayoutURLs: layouts,
	}, nil
}

func runInstallSSH(ctx context.Context, opts installSSHOptions, stdout, stderr io.Writer) error {
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	nodeName, endpoint, keys, err := readInstallerSSHKeys(opts.configPath, opts.nodeName, opts.endpoint)
	if err != nil {
		return fmt.Errorf("read installer SSH access: %w", err)
	}
	if len(keys) == 0 {
		return fmt.Errorf("node %s has no SSH authorized keys; add spec.nodes[%q].access.ssh.authorizedKeys before enabling installer SSH", nodeName, nodeName)
	}
	requestCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	client := newInstallerClient(requestTimeout(opts.timeout))
	before, err := fetchInstallStatus(requestCtx, client, endpoint)
	if err != nil {
		return err
	}
	if before.State != handoff.HandoffWaiting {
		return fmt.Errorf("installer is not accepting SSH access configuration: state=%s selectedNode=%s", before.State, before.SelectedNode)
	}
	status, err := submitInstallerSSHKeys(requestCtx, client, endpoint, keys)
	if err != nil {
		return err
	}
	if !status.SSHAccess.Enabled || status.SSHAccess.Account == "" {
		return fmt.Errorf("installer accepted SSH access configuration but did not report SSH enabled")
	}
	return writeInstallSSHReport(stdout, opts.output, installSSHReport{
		APIVersion:         installstatus.APIVersion,
		Kind:               "InstallerSSHAccessReport",
		Endpoint:           endpoint,
		SelectedNode:       nodeName,
		Account:            status.SSHAccess.Account,
		AuthorizedKeyCount: status.SSHAccess.AuthorizedKeyCount,
	})
}

func readInstallerSSHKeys(path, selector, explicitEndpoint string) (name, endpoint string, keys []string, err error) {
	inv, err := readManagementInventory(path)
	if err != nil {
		return "", "", nil, err
	}
	selection := configbundle.BundleManifest{
		Cluster: configbundle.ClusterRecord{BootstrapInventory: inv},
	}
	for _, node := range inv.Nodes {
		selection.Nodes = append(selection.Nodes, configbundle.NodeRecord{Name: node.Name})
	}
	name, err = selectInstallNode(selection, selector)
	if err != nil {
		return "", "", nil, err
	}
	endpoint, err = resolveNodeInstaller(explicitEndpoint, name, inv)
	if err != nil {
		return "", "", nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", nil, err
	}
	if source, sourceErr := configbundle.DecodeSource(bytes.NewReader(data)); sourceErr == nil {
		for _, node := range source.Spec.Nodes {
			if node.Name == name {
				layer, err := configbundle.ResolveNodeLayer(source.Spec.Defaults, node)
				if err != nil {
					return "", "", nil, err
				}
				return name, endpoint, layer.SSH.AuthorizedKeys, nil
			}
		}
		return "", "", nil, fmt.Errorf("node %q disappeared from configuration", name)
	}
	selected, err := configbundle.ReadSelectedNode(bytes.NewReader(data), configbundle.ReadOptions{
		NodeName:                name,
		AllowMissingKatlosImage: true,
	})
	if err != nil {
		return "", "", nil, err
	}
	return name, endpoint, selected.InstallManifest.Node.Identity.SSH.AuthorizedKeys, nil
}

func resolveNodeInstaller(explicit, name string, inv inventory.Inventory) (string, error) {
	var configured inventory.HostPort
	for _, node := range inv.Nodes {
		if node.Name == name {
			configured = node.InstallerEndpoint()
			break
		}
	}
	endpoint, err := resolveInstallEndpoint(explicit, configured)
	if err != nil || configured.IsZero() {
		return endpoint, err
	}
	if strings.TrimSpace(explicit) != "" {
		u, err := url.Parse(endpoint)
		if err != nil {
			return "", err
		}
		// A URL without a port uses the HTTP or HTTPS default port.
		override, err := inventory.DecodeHostPort(u.Host)
		if err != nil || !override.Equal(configured) {
			return endpoint, nil
		}
	}
	// Agent ports can distinguish nodes that share a management host.
	// The installer always uses InstallerPort at that host.
	for _, node := range inv.Nodes {
		if node.Name != name && node.InstallerEndpoint().Equal(configured) {
			return "", fmt.Errorf("installer address %s is shared by nodes %q and %q. Pass --node %s --endpoint ADDRESS with a distinct address or port for that node's live installer", configured, name, node.Name, name)
		}
	}
	return endpoint, nil
}

// resolveInstallEndpoint returns the installer URL: an operator's --endpoint, or
// else the selected node's configured installer endpoint.
func resolveInstallEndpoint(endpoint string, configured inventory.HostPort) (string, error) {
	if strings.TrimSpace(endpoint) != "" {
		return normalizeInstallerAddress(endpoint)
	}
	if configured.IsZero() {
		return "", fmt.Errorf("installer address is required. Pass --endpoint ADDRESS or set management.address for the selected node in --config")
	}
	endpoint, err := normalizeInstallerEndpoint("http://" + configured.String())
	if err != nil {
		return "", fmt.Errorf("installer address %s from the selected node's management.address is unusable; correct management.address in --config or pass --endpoint ADDRESS: %w", configured, err)
	}
	return endpoint, nil
}

func resolveInstallNode(archive []byte, digest, selector string) (string, error) {
	bundle, err := configbundle.ReadBundle(bytes.NewReader(archive), digest)
	if err != nil {
		return "", fmt.Errorf("read compiled cluster config: %w", err)
	}
	return selectInstallNode(bundle.Manifest, selector)
}

func selectInstallNode(manifest configbundle.BundleManifest, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		if len(manifest.Nodes) == 1 {
			return manifest.Nodes[0].Name, nil
		}
		return "", fmt.Errorf("--node is required because the cluster config contains %d nodes (%s)", len(manifest.Nodes), installNodeChoices(manifest))
	}
	for _, node := range manifest.Nodes {
		if node.Name == selector {
			return node.Name, nil
		}
	}
	// A node is addressed by its management host; the port belongs to the agent.
	// A selector naming the agent port a node is configured with matches that
	// node first, since the port is all that tells apart nodes behind one NAT
	// host. The selector is read as the bundle records hosts, so it matches any
	// host an earlier release recorded.
	selected := inventory.DecodeManagementAddress(selector)
	var matches, exact []string
	for _, node := range manifest.Cluster.BootstrapInventory.Nodes {
		if !node.Address.Host.Equal(selected.Host) {
			continue
		}
		matches = append(matches, node.Name)
		if selected.Port != 0 && node.ManagementEndpoint().Equal(selected.Endpoint()) {
			exact = append(exact, node.Name)
		}
	}
	if len(exact) > 0 {
		matches = exact
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		sort.Strings(matches)
		return "", fmt.Errorf("--node address %q matches multiple nodes (%s); use a node name", selector, strings.Join(matches, ", "))
	}
	return "", fmt.Errorf("--node %q does not match a configured node name or bootstrap address; choose %s; use --endpoint to override the selected installer's current address", selector, installNodeChoices(manifest))
}

func installNodeChoices(manifest configbundle.BundleManifest) string {
	addresses := make(map[string]string, len(manifest.Cluster.BootstrapInventory.Nodes))
	for _, node := range manifest.Cluster.BootstrapInventory.Nodes {
		addresses[node.Name] = node.Address.String()
	}
	choices := make([]string, 0, len(manifest.Nodes))
	for _, node := range manifest.Nodes {
		choice := node.Name
		if address := addresses[node.Name]; address != "" {
			choice += " (" + address + ")"
		}
		choices = append(choices, choice)
	}
	sort.Strings(choices)
	return strings.Join(choices, ", ")
}

func runInstallStatus(ctx context.Context, opts installStatusOptions, stdout, stderr io.Writer) error {
	_ = stderr
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	var inv inventory.Inventory
	if opts.configPath != "" {
		var err error
		inv, err = readManagementInventory(opts.configPath)
		if err != nil {
			return err
		}
		manifest := configbundle.BundleManifest{Cluster: configbundle.ClusterRecord{BootstrapInventory: inv}}
		for _, node := range inv.Nodes {
			manifest.Nodes = append(manifest.Nodes, configbundle.NodeRecord{Name: node.Name})
		}
		name, err := selectInstallNode(manifest, opts.nodeName)
		if err != nil {
			return err
		}
		opts.nodeName = name
	} else if opts.nodeName != "" {
		return fmt.Errorf("--config is required to select node %q; use --endpoint ADDRESS to query an installer directly", opts.nodeName)
	}
	endpoint, err := resolveNodeInstaller(opts.endpoint, opts.nodeName, inv)
	if err != nil {
		return err
	}

	requestCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	status, err := fetchInstallStatus(requestCtx, newInstallerClient(requestTimeout(opts.timeout)), endpoint)
	if err != nil {
		return err
	}
	node := status.SelectedNode
	if node == "" {
		node = opts.nodeName
	}
	report := newInstallHandoffReport(endpoint, node, status)
	report.configPath = opts.configPath
	return writeInstallReport(stdout, opts.output, report)
}

func normalizeInstallerEndpoint(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("--endpoint is required")
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("--endpoint is invalid: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("--endpoint scheme must be http or https")
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("--endpoint host is required")
	}
	if parsed.User != nil {
		return "", fmt.Errorf("--endpoint must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("--endpoint must not contain a query or fragment")
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", fmt.Errorf("--endpoint must be a base URL without a path")
	}
	parsed.Path = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

func normalizeInstallerAddress(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("address is required")
	}
	if strings.Contains(value, "://") {
		return normalizeInstallerEndpoint(value)
	}
	// An operator's host:port names the installer itself; a bare host gets the
	// installer port.
	address, err := inventory.ParseManagementAddress(value)
	if err != nil {
		return "", fmt.Errorf("address %q must be an IP, hostname, host:port, or HTTP base URL", value)
	}
	if address.Port != 0 {
		return normalizeInstallerEndpoint("http://" + address.String())
	}
	return normalizeInstallerEndpoint("http://" + address.InstallerEndpoint().String())
}

func fetchInstallStatus(ctx context.Context, client *http.Client, endpoint string) (handoff.HandoffStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/v1/status", nil)
	if err != nil {
		return handoff.HandoffStatus{}, fmt.Errorf("create installer status request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	return doInstallRequest(client, req, "read installer status")
}

// submitRecoveryKeys posts the keys an install is to encrypt with and returns
// the reference the install request names them by. The keys travel only in the
// request body, which no error quotes.
func submitRecoveryKeys(ctx context.Context, client *http.Client, endpoint string, keys map[string]string) (string, error) {
	data, err := json.Marshal(handoff.RecoveryKeysRequest{Keys: keys})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v1/recovery-keys", bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("create installer recovery key request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	const action = "submit recovery keys to the installer"
	body, err := sendInstallRequest(client, req, action)
	var rejection *installerRejection
	if errors.As(err, &rejection) && rejection.status == http.StatusNotFound {
		return "", fmt.Errorf("%w; this installer cannot encrypt storage: %s", err, matchingInstallerNextStep)
	}
	if err != nil {
		return "", err
	}
	var response handoff.RecoveryKeysResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return "", fmt.Errorf("%s response is invalid: %w", action, err)
	}
	if response.Reference == "" {
		return "", fmt.Errorf("%s response names no reference", action)
	}
	return response.Reference, nil
}

func submitInstallBundle(ctx context.Context, client *http.Client, endpoint string, archive []byte, digest, node, keysReference string, acknowledgements []string) (handoff.HandoffStatus, error) {
	requestURL, err := url.Parse(endpoint + "/v1/config-bundle")
	if err != nil {
		return handoff.HandoffStatus{}, fmt.Errorf("create installer handoff URL: %w", err)
	}
	query := requestURL.Query()
	query.Set("node", node)
	query.Set("digest", digest)
	if keysReference != "" {
		query.Set(handoff.RecoveryKeysQuery, keysReference)
	}
	for _, acknowledgement := range acknowledgements {
		query.Add("acknowledgeStorageWipe", acknowledgement)
	}
	requestURL.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL.String(), bytes.NewReader(archive))
	if err != nil {
		return handoff.HandoffStatus{}, fmt.Errorf("create installer handoff request: %w", err)
	}
	req.ContentLength = int64(len(archive))
	req.Header.Set("Content-Type", "application/vnd.katl.config.bundle.v1")
	// Lets the installer refuse a bundle it cannot hold before it is sent.
	req.Header.Set("Expect", "100-continue")
	req.Header.Set("Accept", "application/json")
	status, err := doInstallRequest(client, req, "submit installer config bundle")
	var rejection *installerRejection
	if errors.As(err, &rejection) && rejection.status == http.StatusBadRequest && installerPredatesBundle(rejection.message) {
		return status, fmt.Errorf("%w; this installer is older than this katlctl: %s", err, matchingInstallerNextStep)
	}
	// Earlier installers read at most 64 MiB and say only that the read failed.
	if errors.As(err, &rejection) && rejection.message == "read config bundle" && len(archive) > 64<<20 {
		return status, fmt.Errorf("%w; this installer accepts at most 64 MiB of configuration and this one, with its extensions, is larger: %s", err, matchingInstallerNextStep)
	}
	return status, err
}

const matchingInstallerNextStep = "boot installer media from the KatlOS release matching this katlctl, then retry 'katlctl install apply'"

// installerPredatesBundle reports whether an installer's rejection of a config
// bundle means it does not know something this katlctl compiled into it. An
// installer checks the required features before the source, and a source that
// merely says state is not encrypted requires no feature.
func installerPredatesBundle(rejection string) bool {
	reason, ok := strings.CutPrefix(rejection, "invalid config bundle: ")
	if !ok {
		return false
	}
	for _, feature := range []string{kubeadmconfig.SharedKubeletBaseFeature, manifest.EncryptionFeature} {
		if reason == fmt.Sprintf("config bundle requires unsupported installer feature %q", feature) {
			return true
		}
	}
	// katlctl validated the source before compiling it, so a field the
	// installer does not support is one added after its release.
	return strings.HasPrefix(reason, "decode normalized source config: ") && strings.Contains(reason, ": field is not supported")
}

func submitInstallerSSHKeys(ctx context.Context, client *http.Client, endpoint string, keys []string) (handoff.HandoffStatus, error) {
	requestURL, err := url.Parse(endpoint + "/v1/ssh-access")
	if err != nil {
		return handoff.HandoffStatus{}, fmt.Errorf("create installer SSH handoff URL: %w", err)
	}
	data, err := json.Marshal(handoff.SSHAccessRequest{AuthorizedKeys: keys})
	if err != nil {
		return handoff.HandoffStatus{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL.String(), bytes.NewReader(data))
	if err != nil {
		return handoff.HandoffStatus{}, fmt.Errorf("create installer SSH handoff request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	return doInstallRequest(client, req, "configure installer SSH access")
}

// installerRejection is an installer handoff response outside 2xx.
type installerRejection struct {
	action  string
	status  int
	message string
}

func (e *installerRejection) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %s", e.action, e.status, e.message)
}

// withStorageNextStep tells the operator which selector to edit, in which
// file, and how to rerun when the installer rejects a node's storage selection.
func withStorageNextStep(err error, opts installApplyOptions, node string) error {
	var rejection *installerRejection
	if !errors.As(err, &rejection) || rejection.status != http.StatusBadRequest {
		return err
	}
	field, ok := handoff.StorageSelectorField(rejection.message)
	if !ok {
		return err
	}
	rerun := "katlctl install apply --config " + shellQuote(opts.configPath) + " --node " + shellQuote(node)
	if endpoint := strings.TrimSpace(opts.endpoint); endpoint != "" {
		rerun += " --endpoint " + shellQuote(endpoint)
	}
	if !manifest.KatlosImageEmpty(opts.katlosImage) {
		rerun += " --katlos-image-url " + shellQuote(opts.katlosImageURL) + " --katlos-image-metadata " + shellQuote(opts.katlosImageMetadata)
	}
	device := "disk"
	if strings.HasSuffix(field, ".partition") {
		device = "partition"
	}
	return fmt.Errorf("%w; edit spec.nodes[%q].%s in %s so it selects exactly one suitable %s, then rerun: %s", err, node, field, opts.configPath, device, rerun)
}

// withImageNextStep explains a rejection from an installer that carries no
// KatlOS image, for a configuration that names none either.
func withImageNextStep(err error, source bool) error {
	var rejection *installerRejection
	if !errors.As(err, &rejection) || rejection.status != http.StatusBadRequest || !handoff.MissingImageRejection(rejection.message) {
		return err
	}
	next := "rerun with --katlos-image-url and --katlos-image-metadata"
	if !source {
		next = "compile the bundle with --katlos-image-url and --katlos-image-metadata"
	}
	return fmt.Errorf("%w; this installer carries no KatlOS image, so %s", err, next)
}

// sendInstallRequest returns the body of a successful installer response.
func sendInstallRequest(client *http.Client, req *http.Request, action string) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxInstallResponseSize+1))
	if err != nil {
		return nil, fmt.Errorf("%s response: %w", action, err)
	}
	if len(data) > maxInstallResponseSize {
		return nil, fmt.Errorf("%s response exceeds %d bytes", action, maxInstallResponseSize)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := strings.TrimSpace(string(data))
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		return nil, &installerRejection{action: action, status: resp.StatusCode, message: message}
	}
	return data, nil
}

func doInstallRequest(client *http.Client, req *http.Request, action string) (handoff.HandoffStatus, error) {
	data, err := sendInstallRequest(client, req, action)
	if err != nil {
		return handoff.HandoffStatus{}, err
	}
	var status handoff.HandoffStatus
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&status); err != nil {
		return handoff.HandoffStatus{}, fmt.Errorf("%s response is invalid: %w", action, err)
	}
	if strings.TrimSpace(string(status.State)) == "" || strings.TrimSpace(status.InstallStatus.State) == "" {
		return handoff.HandoffStatus{}, fmt.Errorf("%s response is missing installer state", action)
	}
	return status, nil
}

func waitForInstall(ctx context.Context, client *http.Client, endpoint string, initial handoff.HandoffStatus, stderr io.Writer) (handoff.HandoffStatus, error) {
	last := initial
	lastProgress := ""
	lastProgressAt := time.Time{}
	printedWarnings := 0
	printedRuntimes := false
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		progress := last.InstallStatus.State + "/" + last.InstallStatus.CurrentStep
		if p := last.InstallStatus.Progress; p != nil {
			progress += "/" + p.Operation + "/" + p.Target
		}
		if progress != lastProgress || last.InstallStatus.Progress != nil && time.Since(lastProgressAt) >= 10*time.Second {
			step := firstNonEmpty(last.InstallStatus.CurrentStep, last.InstallStatus.State)
			if p := last.InstallStatus.Progress; p != nil {
				step = p.Summary(time.Now())
			}
			if last.InstallStatus.Phase().Ended() {
				step = last.InstallStatus.State
			}
			fmt.Fprintf(stderr, "Install: %s\n", step)
			lastProgress = progress
			lastProgressAt = time.Now()
		}
		// The installer only adds warnings, so the ones already printed lead.
		for ; printedWarnings < len(last.Warnings); printedWarnings++ {
			fmt.Fprintf(stderr, "warning: %s\n", last.Warnings[printedWarnings])
		}
		if !printedRuntimes && len(last.ContainerdRuntimes) > 0 {
			for _, line := range containerdRuntimeLines(last.ContainerdRuntimes) {
				fmt.Fprintln(stderr, line)
			}
			printedRuntimes = true
		}
		if last.InstallStatus.Phase().Ended() {
			return last, nil
		}
		select {
		case <-ctx.Done():
			return handoff.HandoffStatus{}, fmt.Errorf("wait for installer after state=%s step=%s: %w", last.InstallStatus.State, last.InstallStatus.CurrentStep, ctx.Err())
		case <-ticker.C:
			status, err := fetchInstallStatus(ctx, client, endpoint)
			if err != nil {
				return handoff.HandoffStatus{}, fmt.Errorf("installer status became unavailable after state=%s step=%s: %w", last.InstallStatus.State, last.InstallStatus.CurrentStep, err)
			}
			last = status
		}
	}
}

func requestTimeout(overall time.Duration) time.Duration {
	const maximum = 15 * time.Second
	if overall < maximum {
		return overall
	}
	return maximum
}

func newInstallHandoffReport(endpoint, node string, status handoff.HandoffStatus) installHandoffReport {
	return installHandoffReport{
		APIVersion:   installstatus.APIVersion,
		Kind:         "InstallHandoffReport",
		Endpoint:     endpoint,
		SelectedNode: node,
		Handoff:      status,
	}
}

func writeInstallReport(stdout io.Writer, output string, report installHandoffReport) error {
	report.Handoff.InstallStatus.BundleDigest = ""
	report.Handoff.InstallStatus.SourceDigest = ""
	report.Handoff.InstallStatus.NodeMaterialDigest = ""
	report.Handoff.InstallStatus.InstallMaterialDigest = ""
	if output == "text" {
		step := strings.TrimSpace(report.Handoff.InstallStatus.CurrentStep)
		if step == "" {
			step = "-"
		}
		node := report.SelectedNode
		if node == "" {
			node = "-"
		}
		w := newTable(stdout)
		w.row("NODE", "ENDPOINT", "STATE", "STEP")
		state := string(report.Handoff.InstallStatus.State)
		if state == "" {
			state = string(report.Handoff.State)
		}
		w.row(node, report.Endpoint, state, step)
		if err := w.flush(); err != nil {
			return err
		}
		if report.Handoff.State == handoff.HandoffWaiting && len(report.Handoff.Disks) > 0 {
			if err := writeInstallerDisks(stdout, report.Handoff.Disks); err != nil {
				return err
			}
		}
		if report.Handoff.State == handoff.HandoffWaiting && report.Handoff.DiskInventoryError != "" {
			if _, err := fmt.Fprintf(stdout, "Disks: discovery failed: %s; run 'katlctl install status' again.\n", report.Handoff.DiskInventoryError); err != nil {
				return err
			}
		}
		if report.Handoff.InstallStatus.Phase().Failed() {
			if _, err := fmt.Fprintf(stdout, "Failure: %s\n", report.Handoff.InstallStatus.FailureSummaryFor(report.configPath)); err != nil {
				return err
			}
		}
		if report.Handoff.InstallStatus.Phase() == installstatus.PhaseRebooting {
			rebootNext := "the node is rebooting. Check 'katlctl node status' with the same config, then"
			if report.awaitsBoot {
				rebootNext = "the node is rebooting and katlctl is waiting for it to come back. Once it is healthy,"
			}
			if report.unchecked {
				rebootNext = "the node is rebooting and katlctl cannot check its boot with this bundle. After the context-save step below and once it is healthy,"
			}
			if report.ExternalWorker {
				_, err := fmt.Fprintf(stdout, "Installation finished; %s run 'katlctl node join %s --config <cluster.yaml> --bootstrap-kubeconfig <worker-bootstrap.conf>'.\n", rebootNext, report.SelectedNode)
				return err
			}
			_, err := fmt.Fprintf(stdout, "Installation finished; %s run 'katlctl cluster bootstrap' for a new cluster or 'katlctl node join %s --config <cluster.yaml>' to add it to a running one.\n", rebootNext, report.SelectedNode)
			return err
		}
		return nil
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal installer handoff report: %w", err)
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

func writeInstallSSHReport(stdout io.Writer, output string, report installSSHReport) error {
	if output == "text" {
		parsed, err := url.Parse(report.Endpoint)
		if err != nil {
			return fmt.Errorf("parse installer endpoint for SSH report: %w", err)
		}
		fmt.Fprintf(stdout, "installer SSH enabled for %s with %d authorized key(s)\n", report.SelectedNode, report.AuthorizedKeyCount)
		fmt.Fprintf(stdout, "Next: ssh %s@%s\n", report.Account, parsed.Hostname())
		return nil
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal installer SSH access report: %w", err)
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

// installerDialContext opens connections to installers; tests replace it to
// reach fake installers.
var installerDialContext = (&net.Dialer{}).DialContext

func newInstallerClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = installerDialContext
	return &http.Client{Timeout: timeout, Transport: transport}
}
