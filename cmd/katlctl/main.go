package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/katl-dev/katl/internal/bootstrap/cluster"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/bootstrap/kubeconfig"
	"github.com/katl-dev/katl/internal/bootstrap/readiness"
	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/kubernetescompat"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/katlc/transport"
	"github.com/katl-dev/katl/internal/katlctl/workstation"
	"github.com/katl-dev/katl/internal/kubernetesidentity"
	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/releaseversion"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

var (
	runAgentBootstrap                                    = cluster.RunAgentBootstrap
	runAgentWorkerJoin                                   = cluster.RunAgentWorkerJoin
	runAgentNodeJoin                                     = cluster.RunAgentNodeJoin
	dialKatlcAgent                                       = dialKatlcAgentTCP
	operatorKubectlRunner   cluster.KubectlCommandRunner = execWipeNodeKubectlRunner{}
	newWipeClusterConnector                              = func() cluster.AgentConnector {
		return managementAgentConnector("")
	}
)

// defaultManagementTimeout is the default request timeout of commands that read
// a node: the wait for a restarting agent to listen plus a request.
const defaultManagementTimeout = transport.ManagementReadyWait + 15*time.Second

const (
	configBundleCreator      = "katlctl config bundle"
	clusterBootstrapCreator  = "katlctl cluster bootstrap"
	wipeClusterOperationKind = "destructive-reset"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "katlctl: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	output := &commandOutput{writer: stdout}
	cmd := newKatlctlCommand(ctx, output, stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	if err != nil {
		return err
	}
	return output.err
}

func newKatlctlCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	ctx = transport.WithManagementProgress(ctx, stderr)
	cmd := &cobra.Command{
		Use:   "katlctl",
		Short: "Install and manage KatlOS clusters",
		Long: `katlctl installs and manages KatlOS nodes and their Kubernetes cluster.

Use config init with known node addresses to prepare configuration, install apply
to install each node, then cluster bootstrap to start Kubernetes.
Use cluster status to inspect the cluster, cluster apply to change configuration,
node join to add an installed node, node upgrade to upgrade KatlOS, and
kubernetes upgrade to apply the Kubernetes version in your configuration.

Pass --config ./cluster.yaml to select your cluster. A saved context is an optional
shortcut for management commands, not a requirement. New clusters use mTLS
management; trusted-network is opt-in. Run any command with --help for examples and flags.`,
		SilenceUsage:      true,
		SilenceErrors:     true,
		PersistentPreRunE: preRun,
		RunE: func(command *cobra.Command, _ []string) error {
			return command.Help()
		},
	}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.Version = fmt.Sprintf("version=%s commit=%s date=%s", version, commit, date)
	cmd.Flags().Bool("version", false, "print katlctl version")
	cmd.SetVersionTemplate("katlctl {{.Version}}\n")
	cmd.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print katlctl version",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			fmt.Fprintf(stdout, "katlctl version=%s commit=%s date=%s\n", version, commit, date)
			return nil
		},
	})

	clusterCmd := &cobra.Command{Use: "cluster", Short: "Cluster lifecycle operations"}
	clusterCmd.AddCommand(newClusterStatusCommand(ctx, stdout, stderr))
	clusterCmd.AddCommand(newClusterKubeconfigCommand(ctx, stdout))
	clusterCmd.AddCommand(newClusterBootstrapCommand(ctx, stdout, stderr))
	clusterCmd.AddCommand(newClusterApplyCommand(ctx, stdout, stderr))
	clusterCmd.AddCommand(newEtcdCommand(ctx, stdout, stderr))
	clusterCmd.AddCommand(newWipeClusterCommand(ctx, stdout, stderr, "katlctl cluster wipe"))
	cmd.AddCommand(clusterCmd)

	kubernetesCmd := &cobra.Command{Use: "kubernetes", Short: "Kubernetes lifecycle operations"}
	kubernetesCmd.AddCommand(newKubernetesIdentityCommand(stdout, stderr))
	kubernetesCmd.AddCommand(newKubernetesUpgradeCommand(ctx, stdout, stderr))
	cmd.AddCommand(kubernetesCmd)

	managementCmd := &cobra.Command{Use: "management", Short: "Manage mTLS credentials and move clusters to mTLS", Example: "katlctl management identity create --config cluster.yaml\nkatlctl management enable-mtls --config cluster.yaml"}
	managementCmd.AddCommand(newManagementIdentityCommand(stdout, stderr))
	managementCmd.AddCommand(newManagementEnableMTLSCommand(stdout, stderr))
	cmd.AddCommand(managementCmd)

	configCmd := &cobra.Command{Use: "config", Short: "Prepare, validate, and compare cluster configuration"}
	configCmd.AddCommand(newConfigInitCommand(ctx, stdout, stderr))
	configCmd.AddCommand(newConfigAddNodeCommand(ctx, stdout))
	configCmd.AddCommand(newConfigValidateCommand(stdout, stderr))
	configCmd.AddCommand(newConfigSchemaCommand(stdout, stderr))
	configCmd.AddCommand(newConfigBundleCommand(ctx, stdout, stderr))
	configCmd.AddCommand(newConfigResolveCommand(stdout, stderr))
	configCmd.AddCommand(newConfigDiffCommand(stdout, stderr))
	renderNodeCmd := newConfigRenderNodeCommand(stdout, stderr)
	renderNodeCmd.Hidden = true
	configCmd.AddCommand(renderNodeCmd)
	cmd.AddCommand(configCmd)

	contextCmd := &cobra.Command{Use: "context", Short: "Save and inspect workstation contexts"}
	contextCmd.AddCommand(newContextSaveCommand(ctx, stdout, stderr))
	contextCmd.AddCommand(newContextRebindCommand(ctx, stdout, stderr))
	contextCmd.AddCommand(newConfigPathCommand(stdout, stderr))
	contextCmd.AddCommand(newContextListCommand(stdout, stderr))
	contextCmd.AddCommand(newContextCurrentCommand(stdout, stderr))
	contextCmd.AddCommand(newContextUseCommand(stdout, stderr))
	contextCmd.AddCommand(newContextDeleteCommand(stdout))
	topologyCmd := newConfigTopologyCommand(stdout, stderr)
	topologyCmd.Use = "show"
	topologyCmd.Short = "Show the selected cluster and its nodes"
	contextCmd.AddCommand(topologyCmd)
	cmd.AddCommand(contextCmd)

	cmd.AddCommand(newInstallCommand(ctx, stdout, stderr))
	cmd.AddCommand(newOperationCommand(ctx, stdout, stderr))

	nodeCmd := &cobra.Command{Use: "node", Short: "Manage individual KatlOS nodes"}
	nodeCmd.AddCommand(newHostStatusCommand(ctx, stdout, stderr))
	nodeCmd.AddCommand(newGenerationsCommand(ctx, stdout))
	nodeCmd.AddCommand(newNodeLogsCommand(ctx, stdout))
	nodeCmd.AddCommand(newHostRebootCommand(ctx, stdout, stderr))
	nodeCmd.AddCommand(newHostShutdownCommand(ctx, stdout, stderr))
	nodeCmd.AddCommand(newHostUpgradeCommand(ctx, stdout, stderr))
	nodeCmd.AddCommand(newNodeJoinCommand(ctx, stdout, stderr))
	nodeApplyCmd := newConfigApplyCommand(ctx, stdout, stderr)
	nodeApplyCmd.Hidden = true
	nodeCmd.AddCommand(nodeApplyCmd)
	nodeCmd.AddCommand(newNodeEncryptionCommand(ctx, stdout, stderr))
	nodeCmd.AddCommand(newWipeNodeCommand(ctx, stdout, stderr, "katlctl node wipe"))
	cmd.AddCommand(nodeCmd)
	cmd.AddCommand(newSystemExtensionCommand(ctx, stdout, stderr))

	configureCommandGroups(cmd)
	setMinimumInvocationExamples(cmd)
	applyOptionEnv(cmd)
	// Commands that read cmd.Context() must see the interrupt and progress
	// context, not cobra's background default.
	cmd.SetContext(ctx)
	return cmd
}

func configureCommandGroups(root *cobra.Command) {
	var visit func(*cobra.Command)
	visit = func(command *cobra.Command) {
		if command != root && command.HasSubCommands() && command.Run == nil && command.RunE == nil {
			command.Args = rejectUnknownSubcommand
			command.RunE = func(command *cobra.Command, _ []string) error {
				return command.Help()
			}
		}
		for _, child := range command.Commands() {
			visit(child)
		}
	}
	visit(root)
}

func rejectUnknownSubcommand(command *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	message := fmt.Sprintf("unknown command %q for %q", args[0], command.CommandPath())
	if command.SuggestionsMinimumDistance <= 0 {
		command.SuggestionsMinimumDistance = 2
	}
	if suggestions := command.SuggestionsFor(args[0]); len(suggestions) > 0 {
		message += "\n\nDid you mean this?\n\t" + strings.Join(suggestions, "\n\t")
	}
	return errors.New(message)
}

func setMinimumInvocationExamples(root *cobra.Command) {
	examples := map[string]string{
		"katlctl":                             "katlctl config init cluster.yaml --installer 192.0.2.10",
		"katlctl version":                     "katlctl version",
		"katlctl node encryption":             "katlctl node encryption status cp-1 --config cluster.yaml",
		"katlctl cluster":                     "katlctl cluster bootstrap --config cluster.yaml",
		"katlctl cluster status":              "katlctl cluster status --config cluster.yaml",
		"katlctl cluster apply":               "katlctl cluster apply --config cluster.yaml",
		"katlctl cluster etcd":                "katlctl cluster etcd members --config cluster.yaml",
		"katlctl cluster etcd members":        "katlctl cluster etcd members --config cluster.yaml",
		"katlctl cluster etcd remove":         "katlctl cluster etcd remove cp-3 --member-id MEMBER_ID --config cluster.yaml",
		"katlctl cluster etcd snapshot":       "katlctl cluster etcd snapshot --config cluster.yaml --output etcd.db",
		"katlctl cluster etcd defrag":         "katlctl cluster etcd defrag --config cluster.yaml",
		"katlctl context save":                "katlctl context save --config cluster.yaml",
		"katlctl context rebind":              "katlctl context rebind --node cp-1 --endpoint 192.0.2.51",
		"katlctl cluster bootstrap":           "katlctl cluster bootstrap --config cluster.yaml",
		"katlctl cluster wipe":                "katlctl cluster wipe --config cluster.yaml --all",
		"katlctl kubernetes":                  "katlctl kubernetes upgrade --config cluster.yaml",
		"katlctl kubernetes identity":         "katlctl kubernetes identity create --cluster-name homelab --output kubernetes-identity.katlkey",
		"katlctl kubernetes identity create":  "katlctl kubernetes identity create --cluster-name homelab --output kubernetes-identity.katlkey",
		"katlctl kubernetes identity inspect": "katlctl kubernetes identity inspect kubernetes-identity.katlkey",
		"katlctl kubernetes upgrade":          "katlctl kubernetes upgrade --config cluster.yaml",
		"katlctl management":                  "katlctl management identity path homelab",
		"katlctl management identity":         "katlctl management identity path homelab",
		"katlctl management identity path":    "katlctl management identity path homelab",
		"katlctl management identity inspect": "katlctl management identity inspect homelab.katlkey",
		"katlctl management identity import":  "katlctl management identity import homelab.katlkey",
		"katlctl management identity create":  "katlctl management identity create --config cluster.yaml",
		"katlctl management identity export":  "katlctl management identity export --config cluster.yaml",
		"katlctl config":                      "katlctl config validate cluster.yaml",
		"katlctl config init":                 "katlctl config init cluster.yaml --node cp-1=control-plane,192.0.2.10,/dev/disk/by-id/ata-root",
		"katlctl config validate":             "katlctl config validate cluster.yaml",
		"katlctl config schema":               "katlctl config schema",
		"katlctl config bundle":               "katlctl config bundle cluster.yaml --output cluster.katlcfg",
		"katlctl config resolve":              "katlctl config resolve cluster.yaml --node cp-1",
		"katlctl config diff":                 "katlctl config diff before.yaml after.yaml --node cp-1",
		"katlctl config render-node":          "katlctl config render-node --config cluster.yaml --node cp-1 --desired-version 1",
		"katlctl context":                     "katlctl context show",
		"katlctl context path":                "katlctl context path",
		"katlctl context list":                "katlctl context list",
		"katlctl context current":             "katlctl context current",
		"katlctl context use":                 "katlctl context use homelab",
		"katlctl context show":                "katlctl context show",
		"katlctl install":                     "katlctl install status --endpoint 192.0.2.10",
		"katlctl install apply":               "katlctl install apply --config cluster.yaml",
		"katlctl install ssh":                 "katlctl install ssh --config cluster.yaml --node cp-1",
		"katlctl install status":              "katlctl install status --endpoint 192.0.2.10",
		"katlctl operations":                  "katlctl operations list --config cluster.yaml --node cp-1",
		"katlctl operations status":           "katlctl operations status --config cluster.yaml --node cp-1 --watch",
		"katlctl operations list":             "katlctl operations list --config cluster.yaml --node cp-1",
		"katlctl node":                        "katlctl node status cp-1 --config cluster.yaml",
		"katlctl node status":                 "katlctl node status cp-1 --config cluster.yaml",
		"katlctl node reboot":                 "katlctl node reboot cp-1 --config cluster.yaml",
		"katlctl node shutdown":               "katlctl node shutdown cp-1 --config cluster.yaml",
		"katlctl node upgrade":                "katlctl node upgrade 2026.7.0 cp-1 --config cluster.yaml",
		"katlctl node apply":                  "katlctl node apply cp-1 --config cluster.yaml",
		"katlctl node join":                   "katlctl node join worker-1 --config cluster.yaml",
		"katlctl node apply validate":         "katlctl node apply validate --config cluster.yaml --node cp-1",
		"katlctl node apply status":           "katlctl node apply status --node cp-1",
		"katlctl node wipe":                   "katlctl node wipe worker-1 --config cluster.yaml --kubeconfig kubeconfig",
		"katlctl system-extension":            "katlctl system-extension status --node cp-1 --config cluster.yaml",
		"katlctl system-extension status":     "katlctl system-extension status --node cp-1 --config cluster.yaml",
		"katlctl system-extension inspect":    "katlctl system-extension inspect ghcr.io/example/routing:v1",
		"katlctl system-extension validate":   "katlctl system-extension validate ghcr.io/example/routing:v1 --runtime-interface katl-runtime-1 --architecture x86_64",
	}
	var visit func(*cobra.Command)
	visit = func(command *cobra.Command) {
		if command.Example == "" {
			command.Example = examples[command.CommandPath()]
		}
		for _, child := range command.Commands() {
			visit(child)
		}
	}
	visit(root)
}

type hostUpgradeOptions struct {
	applyConfig     bool
	flavour         string
	version         string
	artifact        string
	target          managementTargetOptions
	clientRequestID string
	actor           string
	plan            bool
	waitTimeout     time.Duration
	output          string
	// separateUpgrade and separateApply are the flags of the commands that
	// upgrade without --apply-config and then apply the configuration. They keep
	// the flags the invocation set that each command accepts.
	separateUpgrade, separateApply []string
}

type hostUpgradeReport struct {
	Plan                 *agentapi.HostUpgradePreview `json:"plan,omitempty"`
	DeferredChecks       bool                         `json:"deferredChecks,omitempty"`
	Flavour              string                       `json:"flavour"`
	Node                 string                       `json:"node"`
	Version              string                       `json:"version"`
	Image                string                       `json:"image"`
	Result               string                       `json:"result"`
	Rebooted             bool                         `json:"rebooted"`
	BootHealth           string                       `json:"bootHealth"`
	BootHealthDiagnostic string                       `json:"bootHealthDiagnostic,omitempty"`
	Kubernetes           string                       `json:"kubernetes,omitempty"`
	Extensions           []extensionPlanEntry         `json:"extensions,omitempty"`
}

type hostUpgradeArtifact struct {
	Flavour      string
	Path         string
	Version      string
	Architecture string
	SHA256       string
	SizeBytes    uint64
}

// katlOSBuildVersionPattern accepts the version a local upgrade image
// declares. Local builds embed versions such as 2026.7.0-local.1a2b3c4 that
// are never released, so it is wider than the release grammar of
// internal/releaseversion, which --version takes.
var katlOSBuildVersionPattern = regexp.MustCompile(`^[0-9]{4}\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z][0-9A-Za-z.-]*)?$`)

func newHostUpgradeCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := hostUpgradeOptions{actor: "katlctl node upgrade", waitTimeout: 30 * time.Minute, output: "text"}
	cmd := &cobra.Command{
		Use:   "upgrade [NODE]",
		Short: "Upgrade one KatlOS node and verify its next boot",
		Long: `Upgrade one KatlOS node to a published KatlOS release or a locally built image, reboot it, and verify that KatlOS and any existing Kubernetes role return healthy.

Use --version VERSION for a published release, or --artifact for an upgrade image and its generated .json metadata. Use the same ClusterConfig used to install the node. --endpoint can override the node's recorded address when DHCP or local routing changed. A saved katlctl context is optional shorthand for repeated commands.`,
		Example: "katlctl node upgrade cp-1 --config cluster.yaml --version 2026.9.0 --plan\nkatlctl node upgrade cp-1 --config cluster.yaml --artifact ./katlos-upgrade.squashfs",
		Args:    cobra.MaximumNArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			if strings.TrimSpace(opts.artifact) != "" || strings.TrimSpace(opts.version) != "" {
				if len(args) > 1 {
					return fmt.Errorf("--version and --artifact accept at most one positional NODE")
				}
				if len(args) == 1 && opts.artifact != "" && isReleaseVersion(args[0]) {
					return fmt.Errorf("VERSION cannot be combined with --artifact; pass NODE as the positional argument or with --node")
				}
				if err := selectHostNode(command, &opts.target.nodeName, args); err != nil {
					return err
				}
			} else {
				if len(args) == 0 || !isReleaseVersion(args[0]) {
					return fmt.Errorf("--version VERSION or --artifact is required; for example: katlctl node upgrade NODE --version VERSION --config cluster.yaml")
				}
				opts.version = args[0]
				if len(args) == 2 {
					if err := selectHostNode(command, &opts.target.nodeName, args[1:]); err != nil {
						return err
					}
				}
			}
			opts.separateUpgrade, opts.separateApply = separateUpgradeArgs(command.Flags(), newClusterApplyCommand(ctx, io.Discard, io.Discard).Flags(), opts)
			return runHostUpgrade(ctx, opts, stdout, stderr)
		},
	}
	addManagementTargetFlags(cmd, &opts.target)
	cmd.Flags().StringVar(&opts.flavour, "flavour", "", "kernel flavour: standard or lts (default: standard, or the --artifact image's flavour)")
	cmd.Flags().StringVar(&opts.version, "version", "", "published KatlOS release to install")
	cmd.Flags().StringVar(&opts.artifact, "artifact", "", "locally built KatlOS upgrade image (uses PATH.json metadata)")
	cmd.MarkFlagsMutuallyExclusive("version", "artifact")
	cmd.Flags().StringVar(&opts.clientRequestID, "client-request-id", "", "optional idempotency key for advanced retry control")
	cmd.Flags().Lookup("client-request-id").Hidden = true
	cmd.Flags().StringVar(&opts.actor, "actor", opts.actor, "operation actor")
	cmd.Flags().Lookup("actor").Hidden = true
	cmd.Flags().BoolVar(&opts.plan, "plan", false, "validate without accepting an operation")
	cmd.Flags().BoolVar(&opts.applyConfig, "apply-config", false, "stage supported host configuration from --config with the OS upgrade")
	cmd.Flags().DurationVar(&opts.waitTimeout, "timeout", opts.waitTimeout, "overall operation wait timeout")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	return cmd
}

func runHostUpgrade(ctx context.Context, opts hostUpgradeOptions, stdout, stderr io.Writer) error {
	if opts.applyConfig && strings.TrimSpace(opts.target.clusterConfigPath) == "" {
		return fmt.Errorf("--apply-config requires --config cluster.yaml")
	}
	requestedFlavour := opts.flavour
	selectedFlavour, err := flavour.Normalize(opts.flavour)
	if err != nil {
		return err
	}
	opts.flavour = selectedFlavour
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	if opts.waitTimeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	ctx, cancel := context.WithTimeout(ctx, opts.waitTimeout)
	defer cancel()
	var localArtifact *hostUpgradeArtifact
	if strings.TrimSpace(opts.artifact) != "" {
		artifact, err := readHostUpgradeArtifact(opts.artifact)
		if err != nil {
			return fmt.Errorf("--artifact: %w", err)
		}
		localArtifact = &artifact
		opts.version = artifact.Version
		// A local image declares its flavour; --flavour only asserts it.
		if requestedFlavour != "" && opts.flavour != artifact.Flavour {
			return fmt.Errorf("--flavour %s conflicts with local image flavour %s; omit --flavour to use the image's flavour", opts.flavour, artifact.Flavour)
		}
		opts.flavour = artifact.Flavour
	} else {
		version, err := releaseVersion(opts.version)
		if err != nil {
			return err
		}
		opts.version = version
	}
	requestID, err := clientRequestID(opts.clientRequestID)
	if err != nil {
		return err
	}
	request := operation.HostUpgrade{}
	target, err := resolveManagementTarget(ctx, opts.target)
	if err != nil {
		return err
	}
	ctx = withManagementTarget(ctx, target)
	conn, err := dialKatlcAgent(ctx, target.endpoint.String())
	if err != nil {
		return err
	}
	defer conn.Close()
	status, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		return fmt.Errorf("read node status: %w", err)
	}
	if err := bindManagementStatus(&target, status); err != nil {
		return err
	}
	recoveryRequirement := nodeRecoveryRequirementFor(status)
	current, err := conn.Client.GetGeneration(ctx, &agentapi.GetGenerationRequest{GenerationId: status.GetCurrentGenerationId()})
	if err != nil {
		return fmt.Errorf("read current node generation: %w", err)
	}
	if opts.flavour == flavour.LTS && current.GetRuntimeFlavour() == "" {
		return fmt.Errorf("this node predates kernel flavour support; first upgrade it to the standard flavour of this release, then retry with --flavour lts")
	}

	// A retained candidate from an earlier operation must not prevent another
	// upgrade from the same base after rollback. Retries share the request ID.
	candidateDigest := sha256.Sum256([]byte(current.GetGenerationId() + "\x00" + requestID))
	request.CandidateGenerationID = fmt.Sprintf("katlos%s-%s-%x", flavour.Suffix(opts.flavour), opts.version, candidateDigest[:6])
	architecture, err := nodeArtifactArchitecture(current)
	if err != nil {
		return err
	}
	image := ""
	if localArtifact != nil {
		if architecture != localArtifact.Architecture {
			return fmt.Errorf("local KatlOS image architecture %q does not match node architecture %q", localArtifact.Architecture, architecture)
		}
		request.ImageLocalRef = hostUpgradeArtifactLocalRef(localArtifact.SHA256)
		request.ImageSHA256 = localArtifact.SHA256
		request.ImageSizeBytes = localArtifact.SizeBytes
		image = localArtifact.Path
	} else {
		request.ImageURL = katlOSReleaseURL(opts.version, architecture, opts.flavour)
		image = request.ImageURL
	}
	if err := operation.ValidateHostUpgrade(request); err != nil {
		return err
	}
	installedFlavour, flavourErr := flavour.Normalize(current.GetRuntimeFlavour())
	if flavourErr != nil {
		return flavourErr
	}

	// Published releases are immutable; local builds may reuse a version label
	// with different runtime or extension content and must undergo preflight.
	if localArtifact == nil && !opts.applyConfig && current.GetRuntimeVersion() == opts.version && installedFlavour == opts.flavour && current.GetCommitState() == generation.CommitStateCommitted && current.GetBootState() == generation.BootStateGood && current.GetHealthState() == generation.HealthStateHealthy {
		return reportInstalledHostUpgrade(ctx, conn.Client, opts, target, status, recoveryRequirement, image, operation.ResultSucceeded, nil, stdout, stderr)
	}
	// The configuration renders first, so that a refused one stages nothing.
	var configYAML []byte
	var extensions []extensionPlanEntry
	if opts.applyConfig {
		admitter := newExtensionAdmitter(ctx, stderr, func(ctx context.Context, node string) (nodeAdmissions, error) {
			records, _, err := fetchExtensionAdmissions(ctx, conn.Client, node, "")
			return nodeAdmissions{records: records.Records}, err
		})
		configYAML, extensions, err = renderUpgradeConfig(ctx, opts.target.clusterConfigPath, status, admitter, stderr)
		if err != nil {
			return err
		}
		if len(configYAML) > maxUpgradeConfigBytes {
			return errUpgradeConfigTooLarge
		}
	}
	if localArtifact != nil {
		localRef, err := stageHostUpgradeArtifact(ctx, conn.Client, strings.TrimSpace(opts.actor), status, *localArtifact, target.nodeName, stderr)
		if err != nil {
			return err
		}
		request.ImageLocalRef = localRef
		if err := operation.ValidateHostUpgrade(request); err != nil {
			return fmt.Errorf("validate staged KatlOS image: %w", err)
		}
	}
	submit := &agentapi.SubmitOperationRequest{
		ApiVersion:                  operation.APIVersion,
		Kind:                        "SubmitOperationRequest",
		ClientRequestId:             requestID,
		OperationKind:               "host-upgrade",
		Actor:                       strings.TrimSpace(opts.actor),
		ExpectedEnrollmentId:        status.GetEnrollmentId(),
		ExpectedInventoryNodeName:   status.GetInventoryNodeName(),
		ExpectedMachineId:           status.GetMachineId(),
		ExpectedCurrentGenerationId: status.GetCurrentGenerationId(),
		DryRun:                      true,
		HostUpgrade: &agentapi.HostUpgradeOperationRequest{
			ImageUrl:              request.ImageURL,
			ImageLocalRef:         request.ImageLocalRef,
			ImageSha256:           request.ImageSHA256,
			ImageSizeBytes:        request.ImageSizeBytes,
			CandidateGenerationId: request.CandidateGenerationID,
		},
	}
	if opts.applyConfig {
		submit.HostUpgrade.ConfigYaml = string(configYAML)
		submit.HostUpgrade.ReportRefusal = true
	}
	useHandoff := slices.Contains(status.GetSupportedOperationKinds(), "host-upgrade-handoff")
	useV2Kind := slices.Contains(status.GetSupportedOperationKinds(), "host-upgrade-v2")
	if useHandoff {
		submit.OperationKind = "host-upgrade-handoff"
	} else if useV2Kind {
		submit.OperationKind = "host-upgrade-v2"
	} else {
		// The shipped beta.16 agent used a distinct request kind on the original
		// RPC. Older agents reject that kind, so only then use its source-only plan.
		submit.Kind = "HostUpgradeRequestV2"
	}
	prepared, err := conn.Client.SubmitOperation(ctx, submit)
	if !useHandoff && !useV2Kind && grpcstatus.Code(err) == codes.InvalidArgument && grpcstatus.Convert(err).Message() == `kind must be "SubmitOperationRequest"` {
		if opts.applyConfig {
			return fmt.Errorf("this node cannot plan a combined OS and configuration upgrade; upgrade without --apply-config first, then apply the configuration separately")
		}
		submit.Kind = "SubmitOperationRequest"
		prepared, err = conn.Client.SubmitOperation(ctx, submit)
	}
	if err != nil {
		return explainHostUpgradeError(err)
	}
	if (useV2Kind || useHandoff || submit.Kind == "HostUpgradeRequestV2") && prepared.GetHostUpgradePreview() == nil {
		return fmt.Errorf("source agent does not provide target-generation upgrade planning; upgrade the source agent before retrying")
	}
	if preview := prepared.GetHostUpgradePreview(); preview != nil {
		if preview.GetNoChanges() {
			return reportInstalledHostUpgrade(ctx, conn.Client, opts, target, status, recoveryRequirement, image, "unchanged", extensions, stdout, stderr)
		}
		submit.HostUpgrade.ImageSha256 = preview.ImageSha256
		submit.HostUpgrade.ImageSizeBytes = preview.ImageSizeBytes
	}
	report := hostUpgradeReport{
		Node:       target.nodeName,
		Version:    opts.version,
		Flavour:    opts.flavour,
		Image:      image,
		Result:     "planned",
		BootHealth: "not-run",
		Extensions: extensions,
	}
	report.Plan = prepared.HostUpgradePreview
	report.DeferredChecks = false
	if report.Node == "" {
		report.Node = target.endpoint.String()
	}
	if prepared.GetHostUpgradePreview().GetRefusal() != "" {
		return refuseHostUpgradeConfig(report, firstNonEmpty(target.nodeName, status.GetInventoryNodeName()), opts, stdout, stderr)
	}
	if opts.plan {
		return writeHostUpgradeReport(stdout, opts.output, report)
	}
	if err := writeHostUpgradeReport(stderr, "text", report); err != nil {
		return err
	}
	submit.DryRun = false
	accepted, err := conn.Client.SubmitOperation(ctx, submit)
	if err != nil {
		return explainHostUpgradeError(err)
	}
	terminal, err := waitAcceptedOperationStatus(ctx, conn.Client, accepted, opts.waitTimeout, stderr)
	if err != nil {
		report.Result = "failed"
		_ = writeHostUpgradeReport(stdout, opts.output, report)
		return err
	}
	if err := operationResultError(terminal); err != nil {
		report.Result = terminal.GetResult()
		_ = writeHostUpgradeReport(stdout, opts.output, report)
		return explainHostUpgradeError(err)
	}
	agentStart := status.GetAgentStartId()
	stagedStatus, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		report.Result = "staged"
		_ = writeHostUpgradeReport(stdout, opts.output, report)
		return fmt.Errorf("read staged node status before reboot: %w", err)
	}
	if err := bindManagementStatus(&target, stagedStatus); err != nil {
		report.Result = "staged"
		_ = writeHostUpgradeReport(stdout, opts.output, report)
		return err
	}
	stagedGeneration := stagedStatus.GetCurrentGenerationId()
	if useHandoff {
		stagedGeneration = stagedStatus.GetBootTargetGenerationId()
	}
	if stagedGeneration != request.CandidateGenerationID {
		report.Result = "staged"
		_ = writeHostUpgradeReport(stdout, opts.output, report)
		return fmt.Errorf("staged host upgrade reports target generation %q, want %q before reboot", stagedGeneration, request.CandidateGenerationID)
	}
	if _, err := requestNodeReboot(ctx, conn.Client, opts.actor, stagedStatus, request.CandidateGenerationID); err != nil {
		report.Result = "staged"
		_ = writeHostUpgradeReport(stdout, opts.output, report)
		return fmt.Errorf("reboot node %s: %w", report.Node, err)
	}
	_ = conn.Close()
	_, _ = fmt.Fprintf(stderr, "upgrade node=%s reboot-scheduled\n", report.Node)
	bootCtx, cancel := context.WithTimeout(ctx, opts.waitTimeout)
	verifiedConn, verified, err := waitNodeBootHealth(bootCtx, bootWaitTarget{nodeName: report.Node, endpoints: []string{target.endpoint.String()}, flags: opts.target.guidanceFlags()}, agentStart, request.CandidateGenerationID, recoveryRequirement, "upgrade node="+report.Node, stderr)
	cancel()
	report.Rebooted = true
	report.BootHealth = observedBootHealth(verified, request.CandidateGenerationID)
	report.BootHealthDiagnostic = strings.TrimSpace(verified.Status.GetBootHealthDiagnostic())
	report.Kubernetes = "unknown"
	if verified.Status != nil {
		report.Kubernetes = nodeUpgradeRecovery(verified.Status, recoveryRequirement).State
	}
	if err != nil {
		report.Result = "failed"
		_ = writeHostUpgradeReport(stdout, opts.output, report)
		return err
	}
	_ = verifiedConn.Close()
	report.Result = operation.ResultSucceeded
	return writeHostUpgradeReport(stdout, opts.output, report)
}

func observedBootHealth(verified verifiedNodeBoot, targetGeneration string) string {
	if verified.Status.GetBootHealthState() == bootHealthUnhealthy && runningGeneration(verified.Status) == targetGeneration {
		return bootHealthUnhealthy
	}
	if verified.Status.GetBootHealthState() == bootHealthUnknown || verified.Generation == nil {
		return bootHealthUnknown
	}
	if verified.Generation.GetHealthState() == generation.HealthStateUnhealthy {
		return "failed"
	}
	if runningGeneration(verified.Status) == targetGeneration && verified.Status.GetBootHealthState() == bootHealthFailed {
		return "failed"
	}
	if verified.healthyOn(targetGeneration) {
		return generation.HealthStateHealthy
	}
	return "unknown"
}

func reportInstalledHostUpgrade(ctx context.Context, client agentapi.KatlcAgentClient, opts hostUpgradeOptions, target managementTarget, status *agentapi.NodeStatus, requirement nodeRecoveryRequirement, image, result string, extensions []extensionPlanEntry, stdout, stderr io.Writer) error {
	node := target.nodeName
	if node == "" {
		node = target.endpoint.String()
	}
	recovery := nodeUpgradeRecovery(status, requirement)
	if status.GetBootHealthState() != bootHealthFailed && !recovery.Ready {
		recoveryCtx, cancel := context.WithTimeout(ctx, opts.waitTimeout)
		recoveryConn, recoveredStatus, err := waitNodeKubernetesRecovery(recoveryCtx, node, target.endpoint.String(), requirement, "upgrade node="+node, stderr)
		cancel()
		if err != nil {
			return err
		}
		status = recoveredStatus
		recovery = nodeUpgradeRecovery(status, requirement)
		_ = recoveryConn.Close()
	}
	if status.GetBootHealthState() == bootHealthFailed {
		return bootHealthFailure(ctx, client, bootWaitTarget{nodeName: node, flags: opts.target.guidanceFlags()}, runningGeneration(status), status, false)
	}
	report := hostUpgradeReport{
		Node: node, Version: opts.version, Flavour: opts.flavour, Image: image, Result: result,
		BootHealth:           firstNonEmpty(strings.TrimSpace(status.GetBootHealthState()), "unknown"),
		BootHealthDiagnostic: strings.TrimSpace(status.GetBootHealthDiagnostic()), Kubernetes: recovery.State,
		Extensions: extensions,
	}
	if err := writeHostUpgradeReport(stdout, opts.output, report); err != nil || opts.output == "json" || report.BootHealthDiagnostic == "" {
		return err
	}
	_, err := fmt.Fprintln(stdout, report.BootHealthDiagnostic)
	return err
}

func writeHostUpgradeReport(stdout io.Writer, output string, report hostUpgradeReport) error {
	label := "KatlOS" + flavour.Suffix(report.Flavour)
	if output == "json" {
		return writeJSON(stdout, report)
	}
	if err := writeExtensionPlan(stdout, report.Extensions); err != nil {
		return err
	}
	for _, warning := range report.Plan.GetWarnings() {
		if _, err := fmt.Fprintf(stdout, "warning: %s\n", warning); err != nil {
			return err
		}
	}
	for _, line := range containerdRuntimeLines(containerdRuntimeReport(report.Plan.GetContainerdRuntimes())) {
		if _, err := fmt.Fprintln(stdout, line); err != nil {
			return err
		}
	}
	if report.Result == "planned" {
		if report.Plan == nil {
			_, err := fmt.Fprintf(stdout, "%s passed source upgrade prerequisites for %s %s; the target image will be checked during staging\n", report.Node, label, report.Version)
			return err
		}
		if report.DeferredChecks {
			_, err := fmt.Fprintf(stdout, "%s passed source staging checks for %s %s; target configuration and extensions will be checked during the trial boot\n", report.Node, label, report.Version)
			return err
		}
		if _, err := fmt.Fprintf(stdout, "%s can upgrade to %s %s\n", report.Node, label, report.Version); err != nil {
			return err
		}
		w := newTable(stdout)
		w.row("COMPONENT", "CURRENT", "TARGET")
		w.row("KatlOS", report.Plan.PreviousVersion, report.Plan.Version)
		w.row("Kernel", report.Plan.PreviousKernel, report.Plan.GetExtensionRelease().GetKernelRelease())
		for _, change := range report.Plan.Extensions {
			next := change.Digest
			if next == change.PreviousDigest {
				next = "unchanged"
			}
			w.row(change.Name, change.PreviousDigest, next)
		}
		w.row("Kubernetes", "selected payload", "unchanged")
		if len(report.Plan.ChangedDomains) > 0 {
			w.row("Host configuration", "effective", strings.Join(report.Plan.ChangedDomains, ", "))
		}
		w.row("Activation", "", "one reboot")
		if err := w.flush(); err != nil {
			return err
		}
		if changes := configPlanChanges(&agentapi.ConfigValidationResult{
			AcceptedApplyMode: generation.ApplyModeNextBoot,
			DomainActions:     report.Plan.GetDomainActions(),
			ChangedDomains:    report.Plan.ChangedDomains,
		}); len(changes) > 0 {
			if _, err := fmt.Fprintln(stdout, "Configuration changes:"); err != nil {
				return err
			}
			return writeConfigPlanChanges(stdout, changes)
		}
		return nil
	}
	if report.Result == "refused" {
		if _, err := fmt.Fprintf(stdout, "%s cannot upgrade to %s %s with --apply-config\n", report.Node, label, report.Version); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(stdout, "Configuration changes:"); err != nil {
			return err
		}
		changes := configPlanChanges(&agentapi.ConfigValidationResult{AcceptedApplyMode: generation.ApplyModeNextBoot, DomainActions: report.Plan.GetDomainActions()})
		markUpgradeConflicts(changes, report.Plan.GetRefusedDomains())
		return writeConfigPlanChanges(stdout, changes)
	}
	if report.Result == operation.ResultSucceeded {
		kubernetes := ""
		if report.Kubernetes != "" {
			kubernetes = "; Kubernetes " + report.Kubernetes
		}
		_, err := fmt.Fprintf(stdout, "%s runs %s %s; health %s%s\n", report.Node, label, report.Version, report.BootHealth, kubernetes)
		return err
	}
	if report.Result == "unchanged" {
		_, err := fmt.Fprintf(stdout, "%s already runs %s %s; no reboot needed\n", report.Node, label, report.Version)
		return err
	}
	kubernetes := ""
	if report.Kubernetes != "" {
		kubernetes = "; Kubernetes " + report.Kubernetes
	}
	_, err := fmt.Fprintf(stdout, "%s %s %s upgrade result: %s; health %s%s\n", report.Node, label, report.Version, report.Result, report.BootHealth, kubernetes)
	return err
}

// releaseVersion reads a published KatlOS release, with or without its v
// prefix.
func releaseVersion(input string) (string, error) {
	version := strings.TrimPrefix(strings.TrimSpace(input), "v")
	if _, err := releaseversion.Parse(version); err != nil {
		return "", fmt.Errorf("VERSION %q must be a KatlOS release such as 2026.7.0 or 2026.7.0-alpha.9", input)
	}
	return version, nil
}

func isReleaseVersion(input string) bool {
	_, err := releaseVersion(input)
	return err == nil
}

func nodeArtifactArchitecture(current *agentapi.Generation) (string, error) {
	if architecture, ok := supportedArtifactArchitecture(current.GetRuntimeArchitecture()); ok {
		return architecture, nil
	}
	for _, ref := range current.GetSysexts() {
		if architecture, ok := supportedArtifactArchitecture(ref.GetArchitecture()); ok {
			return architecture, nil
		}
	}
	return "", fmt.Errorf("current node generation does not report a supported artifact architecture")
}

func supportedArtifactArchitecture(value string) (string, bool) {
	switch strings.TrimSpace(value) {
	case "x86_64":
		return "x86_64", true
	case "aarch64":
		return "aarch64", true
	case "amd64":
		return "x86_64", true
	case "arm64":
		return "aarch64", true
	default:
		return "", false
	}
}

func katlOSReleaseURL(version, architecture, kernelFlavour string) string {
	tag := "v" + version
	name := "katlos" + flavour.Suffix(kernelFlavour) + "-upgrade-" + version + "-" + architecture + ".squashfs"
	return "https://github.com/katl-dev/katl/releases/download/" + tag + "/" + name
}

func readHostUpgradeArtifact(path string) (hostUpgradeArtifact, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return hostUpgradeArtifact{}, fmt.Errorf("path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return hostUpgradeArtifact{}, fmt.Errorf("resolve path: %w", err)
	}
	metadata, err := katlosimage.ReadArtifactMetadata(absolute+".json", katlosimage.RoleUpgrade)
	if err != nil {
		return hostUpgradeArtifact{}, err
	}
	if err := metadata.VerifyFile(absolute); err != nil {
		return hostUpgradeArtifact{}, err
	}
	version := strings.TrimPrefix(strings.TrimSpace(metadata.Version), "v")
	if !katlOSBuildVersionPattern.MatchString(version) {
		return hostUpgradeArtifact{}, fmt.Errorf("metadata version: VERSION %q must look like 2026.7.0-local.1a2b3c4", metadata.Version)
	}
	kernelFlavour, err := flavour.Normalize(metadata.Flavour)
	if err != nil {
		return hostUpgradeArtifact{}, err
	}
	architecture, ok := supportedArtifactArchitecture(metadata.Architecture)
	if !ok {
		return hostUpgradeArtifact{}, fmt.Errorf("metadata architecture %q is unsupported", metadata.Architecture)
	}
	return hostUpgradeArtifact{
		Path:         absolute,
		Flavour:      kernelFlavour,
		Version:      version,
		Architecture: architecture,
		SHA256:       metadata.SHA256,
		SizeBytes:    uint64(metadata.SizeBytes),
	}, nil
}

func hostUpgradeArtifactLocalRef(sha256 string) string {
	return "host-upgrade/uploads/" + sha256 + ".squashfs"
}

type localArtifactUpload struct {
	Path                string
	Label               string
	Version             string
	Kind                string
	Actor               string
	MachineID           string
	EnrollmentID        string
	InventoryNodeName   string
	CurrentGenerationID string
	SHA256              string
	SizeBytes           uint64
	LocalRef            string
	Node                string
}

func stageHostUpgradeArtifact(ctx context.Context, client agentapi.KatlcAgentClient, actor string, status *agentapi.NodeStatus, artifact hostUpgradeArtifact, node string, stderr io.Writer) (string, error) {
	return stageLocalUpgradeArtifact(ctx, client, localArtifactUpload{
		Path: artifact.Path, Label: "KatlOS", Version: artifact.Version,
		Kind: "StageHostUpgradeArtifactRequest", Actor: actor, MachineID: status.GetMachineId(),
		EnrollmentID: status.GetEnrollmentId(), InventoryNodeName: status.GetInventoryNodeName(), CurrentGenerationID: status.GetCurrentGenerationId(),
		SHA256: artifact.SHA256, SizeBytes: artifact.SizeBytes,
		LocalRef: hostUpgradeArtifactLocalRef(artifact.SHA256), Node: node,
	}, stderr)
}

func stageLocalUpgradeArtifact(ctx context.Context, client agentapi.KatlcAgentClient, upload localArtifactUpload, stderr io.Writer) (string, error) {
	// The node refuses an upload that cannot continue only once it has received
	// the image, so ask first. An agent without the preflight still refuses the
	// upload itself.
	if _, err := client.PreflightHostUpgrade(ctx, &agentapi.PreflightHostUpgradeRequest{}); err != nil {
		if grpcstatus.Code(err) == codes.FailedPrecondition {
			return "", fmt.Errorf("node refused the %s upgrade before upload: %s", upload.Label, grpcstatus.Convert(err).Message())
		}
		if grpcstatus.Code(err) != codes.Unimplemented {
			return "", localArtifactStageError(upload.Label, err)
		}
	}
	stream, err := client.StageHostUpgradeArtifact(ctx)
	if err != nil {
		return "", localArtifactStageError(upload.Label, err)
	}
	file, err := os.Open(upload.Path)
	if err != nil {
		return "", fmt.Errorf("open local %s image: %w", upload.Label, err)
	}
	defer file.Close()
	if strings.TrimSpace(upload.Node) == "" {
		upload.Node = "node"
	}
	fmt.Fprintf(stderr, "%s: uploading local %s %s image (%d bytes)\n", upload.Node, upload.Label, upload.Version, upload.SizeBytes)
	buffer := make([]byte, 1<<20)
	first := true
	var sent uint64
	var lastProgress uint64
	for {
		n, readErr := file.Read(buffer)
		if n > 0 {
			request := &agentapi.StageHostUpgradeArtifactRequest{Chunk: slices.Clone(buffer[:n])}
			if first {
				request.ApiVersion = operation.APIVersion
				request.Kind = upload.Kind
				request.Actor = upload.Actor
				request.ExpectedMachineId = upload.MachineID
				request.ExpectedEnrollmentId = upload.EnrollmentID
				request.ExpectedInventoryNodeName = upload.InventoryNodeName
				request.ExpectedCurrentGenerationId = upload.CurrentGenerationID
				request.Sha256 = upload.SHA256
				request.SizeBytes = upload.SizeBytes
				first = false
			}
			if err := stream.Send(request); err != nil {
				if errors.Is(err, io.EOF) {
					if _, closeErr := stream.CloseAndRecv(); closeErr != nil {
						return "", localArtifactStageError(upload.Label, closeErr)
					}
				}
				return "", localArtifactStageError(upload.Label, err)
			}
			sent += uint64(n)
			if sent < upload.SizeBytes && sent-lastProgress >= 256<<20 {
				fmt.Fprintf(stderr, "%s: uploaded %d%%\n", upload.Node, sent*100/upload.SizeBytes)
				lastProgress = sent
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return "", fmt.Errorf("read local %s image: %w", upload.Label, readErr)
		}
	}
	staged, err := stream.CloseAndRecv()
	if err != nil {
		return "", localArtifactStageError(upload.Label, err)
	}
	if staged.GetLocalRef() != upload.LocalRef || staged.GetSha256() != upload.SHA256 || staged.GetSizeBytes() != upload.SizeBytes {
		return "", fmt.Errorf("node returned an inconsistent staged %s image identity", upload.Label)
	}
	fmt.Fprintf(stderr, "%s: local %s image uploaded\n", upload.Node, upload.Label)
	return staged.GetLocalRef(), nil
}

func localArtifactStageError(label string, err error) error {
	if grpcstatus.Code(err) == codes.Unimplemented {
		if label == "Kubernetes" {
			return fmt.Errorf("node does not support local Kubernetes artifact delivery; upgrade KatlOS to a build with local Kubernetes artifact support, then retry --artifact")
		}
		return fmt.Errorf("node does not support local KatlOS artifact delivery; upgrade it once from a published release, then retry --artifact")
	}
	return fmt.Errorf("upload local %s image: %w", label, err)
}

func writeJSON(stdout io.Writer, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

type wipeClusterOptions struct {
	command           string
	selectedNodes     stringList
	configPath        string
	inventoryPath     string
	workstationConfig string
	contextName       string
	all               bool
	allowPartial      bool
	clientRequestID   string
	planOnly          bool
	noWait            bool
	timeout           time.Duration
	output            string
}

const defaultWipeTimeout = 25 * time.Minute

func newWipeClusterCommand(ctx context.Context, stdout, stderr io.Writer, commandName string) *cobra.Command {
	opts := wipeClusterOptions{command: commandName, output: "text"}
	cmd := &cobra.Command{
		Use:   "wipe",
		Short: "Destructively reset cluster nodes for installer-media reinstall",
		Long:  "Erase KatlOS boot artifacts from the selected cluster nodes. Every wiped node must boot installer media or PXE before it can be used again.",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runWipeClusterOptions(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.inventoryPath, "inventory", "", "path to cluster inventory")
	cmd.Flags().StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	cmd.Flags().StringVar(&opts.workstationConfig, "context-file", "", "workstation context file path")
	cmd.Flags().Lookup("inventory").Hidden = true
	cmd.Flags().Lookup("context-file").Hidden = true
	cmd.Flags().StringVar(&opts.contextName, "context", "", "katlctl context name")
	cmd.Flags().BoolVar(&opts.all, "all", false, "select every node in the inventory")
	cmd.Flags().BoolVar(&opts.allowPartial, "allow-partial-cluster", false, "allow a partial cluster target set")
	cmd.Flags().StringVar(&opts.clientRequestID, "client-request-id", "", "optional idempotency key for advanced retry control")
	cmd.Flags().Lookup("client-request-id").Hidden = true
	cmd.Flags().BoolVar(&opts.planOnly, "plan", false, "print the destructive wipe plan without accepting node-local operations")
	cmd.Flags().BoolVar(&opts.noWait, "no-wait", false, "return after nodes accept their operations")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", defaultWipeTimeout, "operation and wait timeout (maximum 25m)")
	addOutputFlag(cmd, &opts.output, "text", "text", "json")
	cmd.Flags().Var(&opts.selectedNodes, "node", "inventory node name to wipe; may be repeated")
	return cmd
}

func runWipeClusterOptions(ctx context.Context, opts wipeClusterOptions, stdout, stderr io.Writer) error {
	_ = stderr
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	requestID, err := clientRequestID(opts.clientRequestID)
	if err != nil {
		return err
	}
	waitTimeout := opts.timeout
	if waitTimeout <= 0 {
		return fmt.Errorf("--timeout must be a positive duration")
	}
	if waitTimeout > 25*time.Minute {
		return fmt.Errorf("--timeout must not exceed 25m")
	}
	if opts.all && len(opts.selectedNodes.values) > 0 {
		return fmt.Errorf("--all and --node cannot be combined")
	}

	refreshed, err := refreshConfiguredManagement(ctx, opts.configPath, opts.workstationConfig, opts.contextName, stderr, opts.selectedNodes.values...)
	if err != nil {
		return err
	}
	ctx = refreshed
	targets, partial, err := resolveWipeClusterTargets(ctx, opts, stderr)
	if err != nil {
		return err
	}
	ctx, err = managementContextForCluster(ctx, opts.configPath, opts.workstationConfig, opts.contextName)
	if err != nil {
		return err
	}
	report := newWipeClusterReport(opts.planOnly, partial, targets)
	report.Output = opts.output
	report.Command = opts.command
	if partial && !opts.allowPartial {
		report.Refusals = append(report.Refusals, "partial cluster wipe requires --allow-partial-cluster")
		if printErr := printWipeClusterReport(stdout, report); printErr != nil {
			return printErr
		}
		return fmt.Errorf("partial cluster wipe requires --allow-partial-cluster")
	}

	connector := newWipeClusterConnector()
	if connector == nil {
		return fmt.Errorf("katlc agent connector is required")
	}
	statuses, err := preflightWipeCluster(ctx, connector, &report, targets)
	if err != nil {
		if printErr := printWipeClusterReport(stdout, report); printErr != nil {
			return printErr
		}
		return err
	}
	if opts.planOnly {
		report.NodeLocalOperations = plannedWipeClusterOperations(targets)
		return printWipeClusterReport(stdout, report)
	}
	submitErr := submitWipeCluster(ctx, connector, &report, targets, statuses, requestID, opts.timeout.String(), opts.noWait, waitTimeout, stderr)
	if submitErr == nil {
		report.NextAction = wipeNextAction(opts.noWait)
	}
	if printErr := printWipeClusterReport(stdout, report); printErr != nil {
		return printErr
	}
	return submitErr
}

func resolveWipeClusterTargets(ctx context.Context, opts wipeClusterOptions, stderr io.Writer) ([]inventory.PlannedNode, bool, error) {
	hasExplicitTopology := strings.TrimSpace(opts.configPath) != "" || strings.TrimSpace(opts.inventoryPath) != ""
	if !hasExplicitTopology {
		topology, err := workstation.ResolveTopology(workstation.ResolveRequest{
			ConfigPath:  strings.TrimSpace(opts.workstationConfig),
			ContextName: strings.TrimSpace(opts.contextName),
		})
		if err != nil {
			return nil, false, fmt.Errorf("resolve cluster from workstation context: %w", err)
		}
		plan := inventory.Plan{ControlPlaneEndpoint: topology.ControlPlaneEndpoint, Nodes: make([]inventory.PlannedNode, 0, len(topology.Nodes))}
		for _, node := range topology.Nodes {
			plan.Nodes = append(plan.Nodes, plannedWipeNode(node.InventoryNode()))
		}
		return wipeClusterTargets(plan, opts.all, opts.selectedNodes.values)
	}

	inv, err := loadWipeInventory(ctx, opts.configPath, opts.inventoryPath, stderr)
	if err != nil {
		return nil, false, err
	}
	inv, err = overlayWipeContext(ctx, inv, opts.workstationConfig, opts.contextName, opts.configPath)
	if err != nil {
		return nil, false, err
	}
	plan, err := planWipeInventory(inv)
	if err != nil {
		return nil, false, err
	}
	return wipeClusterTargets(plan, opts.all, opts.selectedNodes.values)
}

type wipeNodeOptions struct {
	command           string
	selectedNodes     stringList
	configPath        string
	inventoryPath     string
	workstationConfig string
	contextName       string
	kubeconfigPath    string
	endpoint          string
	clientRequestID   string
	planOnly          bool
	noWait            bool
	timeout           time.Duration
	output            string
}

func newWipeNodeCommand(ctx context.Context, stdout, stderr io.Writer, commandName string) *cobra.Command {
	opts := wipeNodeOptions{command: commandName, output: "text"}
	var nodeName string
	cmd := &cobra.Command{
		Use:   "wipe NODE",
		Short: "Remove one node and reset it for installer-media reinstall",
		Long:  "Remove one node from Kubernetes and erase its KatlOS boot artifacts. A control-plane node can be wiped before bootstrap; an enrolled control-plane requires etcd membership coordination. The node must boot installer media or PXE before it can be used again.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if err := selectHostNode(command, &nodeName, args); err != nil {
				return err
			}
			if strings.TrimSpace(nodeName) == "" {
				return fmt.Errorf("NODE or --node is required; use 'katlctl node wipe NODE --config cluster.yaml --plan' to review the wipe")
			}
			opts.selectedNodes.values = []string{nodeName}
			return runWipeNodeOptions(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.inventoryPath, "inventory", "", "path to cluster inventory")
	cmd.Flags().StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	cmd.Flags().StringVar(&opts.workstationConfig, "context-file", "", "workstation context file path")
	cmd.Flags().Lookup("inventory").Hidden = true
	cmd.Flags().Lookup("context-file").Hidden = true
	cmd.Flags().StringVar(&opts.contextName, "context", "", "katlctl context name")
	cmd.Flags().StringVar(&opts.kubeconfigPath, "kubeconfig", "", "path to operator kubeconfig")
	cmd.Flags().StringVar(&nodeName, "node", "", "node name (alternative to NODE)")
	cmd.Flags().StringVar(&opts.endpoint, "endpoint", "", "address where the node answers now, when cluster.yaml already moves it to a new management.address (requires --config)")
	cmd.Flags().StringVar(&opts.clientRequestID, "client-request-id", "", "optional idempotency key for advanced retry control")
	cmd.Flags().Lookup("client-request-id").Hidden = true
	cmd.Flags().BoolVar(&opts.planOnly, "plan", false, "print the destructive wipe plan without accepting node-local operation")
	cmd.Flags().BoolVar(&opts.noWait, "no-wait", false, "return after the node accepts the operation")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", defaultWipeTimeout, "operation and wait timeout (maximum 25m)")
	addOutputFlag(cmd, &opts.output, "text", "text", "json")
	return cmd
}

func runWipeNodeOptions(ctx context.Context, opts wipeNodeOptions, stdout, stderr io.Writer) error {
	_ = stderr
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	if len(opts.selectedNodes.values) != 1 {
		return fmt.Errorf("exactly one --node is required")
	}
	requestID, err := clientRequestID(opts.clientRequestID)
	if err != nil {
		return err
	}
	waitTimeout := opts.timeout
	if waitTimeout <= 0 {
		return fmt.Errorf("--timeout must be a positive duration")
	}
	if waitTimeout > 25*time.Minute {
		return fmt.Errorf("--timeout must not exceed 25m")
	}

	var endpoints map[string]inventory.HostPort
	if strings.TrimSpace(opts.endpoint) != "" {
		current, err := nodeEndpointFlag(opts.configPath, opts.endpoint, opts.selectedNodes.values)
		if err != nil {
			return err
		}
		endpoints = map[string]inventory.HostPort{opts.selectedNodes.values[0]: current}
	}
	refreshed, checked, err := refreshConfiguredManagementAt(ctx, opts.configPath, opts.workstationConfig, opts.contextName, endpoints, stderr, opts.selectedNodes.values...)
	if err != nil {
		return err
	}
	ctx = refreshed
	target, partial, err := resolveWipeNodeTarget(ctx, opts, stderr)
	if err != nil {
		return err
	}
	ctx, err = managementContextForCluster(ctx, opts.configPath, opts.workstationConfig, opts.contextName)
	if err != nil {
		return err
	}
	report := newWipeNodeReport(opts.planOnly, partial, target)
	report.Output = opts.output
	report.Command = opts.command

	connector := newWipeClusterConnector()
	if connector == nil {
		return fmt.Errorf("katlc agent connector is required")
	}
	statuses, err := preflightWipeCluster(ctx, connector, &report.wipeClusterReport, []inventory.PlannedNode{target})
	if err != nil {
		if printErr := printWipeNodeReport(stdout, report); printErr != nil {
			return printErr
		}
		return err
	}
	notConfigured := strings.TrimSpace(statuses[target.Name].GetKubernetes().GetState()) == "not-configured"
	var etcdPlan etcdRemovalPlan
	if target.SystemRole == inventory.RoleControlPlane && !notConfigured {
		fullInventory, inventoryErr := wipeNodeInventory(ctx, opts, nil)
		if inventoryErr != nil {
			return inventoryErr
		}
		coordinator, selectErr := selectEtcdCoordinator(fullInventory, "", target.Name)
		if errors.Is(selectErr, errNoSurvivingControlPlane) {
			var moved *addressMove
			if m, ok := checked[target.Name].move(); ok {
				moved = m.addressMove(kubernetesPin(fullInventory, target.Name))
			}
			refusal := lastControlPlaneRefusal(target.Name, opts.configPath, clusterShapeOf(fullInventory), moved)
			if statuses[target.Name].GetGenerationActivationFailed() {
				refusal = fmt.Errorf("%w\nTo keep the cluster instead, %s", refusal, recoverInPlace(target.Name, opts.configPath, opts.endpoint))
			}
			report.EtcdCleanup = "refused"
			report.Nodes = append(report.Nodes, wipeClusterNodeResult{Node: target.Name, Result: "refused"})
			// The returned error carries the refusal, so the report does not repeat it.
			if printErr := printWipeNodeReport(stdout, report); printErr != nil {
				return printErr
			}
			return refusal
		}
		if selectErr != nil {
			return selectErr
		}
		// The target keeps the address it answers at; the coordinator's refresh
		// would otherwise reset it to the configured management.address.
		refreshed, _, err := refreshConfiguredManagementAt(ctx, opts.configPath, opts.workstationConfig, opts.contextName, endpoints, stderr, coordinator.Name)
		if err != nil {
			return err
		}
		ctx = refreshed
		fullInventory, err = wipeNodeInventory(ctx, opts, nil)
		if err != nil {
			return err
		}
		observeKubernetesAddress(fullInventory, target.Name, statuses[target.Name])
		etcdPlan, err = planWipeEtcdRemoval(ctx, fullInventory, target.Name, "", stderr)
		if err != nil {
			if statuses[target.Name].GetGenerationActivationFailed() {
				err = fmt.Errorf("%w; %s", err, recoverInPlace(target.Name, opts.configPath, opts.endpoint))
			}
			report.EtcdCleanup = "refused"
			report.Nodes = append(report.Nodes, wipeClusterNodeResult{Node: target.Name, Result: "refused"})
			report.Refusals = append(report.Refusals, inventory.Redact(err.Error()))
			if printErr := printWipeNodeReport(stdout, report); printErr != nil {
				return printErr
			}
			return fmt.Errorf("control-plane etcd cleanup preflight: %w", err)
		}
		report.EtcdCleanup = "planned"
		if etcdPlan.AlreadyGone {
			report.EtcdCleanup = "already-removed"
		}
		report.EtcdCoordinator = etcdPlan.Coordinator.Name
		if etcdPlan.Member != nil {
			report.EtcdMemberID = etcdPlan.Member.GetId()
		}
	}
	if opts.planOnly {
		if notConfigured {
			report.KubernetesCleanup = "not-needed"
		} else if strings.TrimSpace(opts.kubeconfigPath) == "" {
			report.KubernetesCleanup = "unknown"
		} else {
			report.KubernetesCleanup = "planned"
		}
		report.NodeLocalOperations = []wipeClusterNodeLocalOperation{wipeNodeOperation(target)}
		return printWipeNodeReport(stdout, report)
	}

	if notConfigured {
		report.KubernetesCleanup = "not-needed"
	} else {
		if strings.TrimSpace(opts.kubeconfigPath) == "" {
			report.KubernetesCleanup = "refused"
			report.Refusals = append(report.Refusals, "Kubernetes cleanup requires --kubeconfig")
			if printErr := printWipeNodeReport(stdout, report); printErr != nil {
				return printErr
			}
			return fmt.Errorf("--kubeconfig is required for an enrolled node")
		}
		cleanup := wipeNodeCleanupResult{Status: "succeeded"}
		if target.SystemRole == inventory.RoleControlPlane {
			cleanup = prepareWipeNodeKubernetes(ctx, strings.TrimSpace(opts.kubeconfigPath), target, opts.timeout.String())
			if !etcdPlan.AlreadyGone {
				err = submitEtcdRemoval(ctx, etcdPlan, waitTimeout, stderr, "katlctl node wipe")
			}
			if err != nil {
				report.EtcdCleanup = "recovery-required"
				report.KubernetesCleanup = cleanup.Status
				report.KubernetesDiagnostics = cleanup.Diagnostics
				report.Refusals = append(report.Refusals, inventory.Redact(err.Error()))
				if printErr := printWipeNodeReport(stdout, report); printErr != nil {
					return printErr
				}
				return fmt.Errorf("control-plane etcd cleanup failed before node-local wipe: %w", err)
			}
			if etcdPlan.AlreadyGone {
				report.EtcdCleanup = "already-removed"
			} else {
				report.EtcdCleanup = "succeeded"
			}
			deleted := deleteWipeNodeKubernetes(ctx, strings.TrimSpace(opts.kubeconfigPath), target, etcdPlan.Plan.WorkstationKubernetesEndpoint(etcdPlan.Coordinator))
			cleanup.Diagnostics = append(cleanup.Diagnostics, deleted.Diagnostics...)
			if deleted.Status == "recovery-required" {
				cleanup.Status = deleted.Status
			}
		} else {
			cleanup = cleanupWipeNodeKubernetes(ctx, strings.TrimSpace(opts.kubeconfigPath), target, opts.timeout.String())
		}
		report.KubernetesCleanup = cleanup.Status
		report.KubernetesDiagnostics = cleanup.Diagnostics
		if cleanup.Status == "recovery-required" {
			if printErr := printWipeNodeReport(stdout, report); printErr != nil {
				return printErr
			}
			return fmt.Errorf("Kubernetes cleanup failed before node-local wipe: %s", strings.Join(cleanup.Diagnostics, "; "))
		}
	}

	submitErr := submitWipeCluster(ctx, connector, &report.wipeClusterReport, []inventory.PlannedNode{target}, statuses, requestID, opts.timeout.String(), opts.noWait, waitTimeout, stderr)
	if submitErr == nil {
		report.NextAction = wipeNextAction(opts.noWait)
	}
	if printErr := printWipeNodeReport(stdout, report); printErr != nil {
		return printErr
	}
	return submitErr
}

// observeKubernetesAddress fills in the node's Kubernetes address from its own
// status when the input does not declare one.
func observeKubernetesAddress(inv inventory.Inventory, name string, status *agentapi.NodeStatus) {
	for i := range inv.Nodes {
		if inv.Nodes[i].Name != name || inv.Nodes[i].KubernetesAddress.IsValid() {
			continue
		}
		if addr, ok := reportedKubernetesAddress(status); ok {
			inv.Nodes[i].KubernetesAddress = addr
		}
	}
}

// reportedKubernetesAddress returns the address a node says other nodes reach
// it at. The etcd peer address it registered comes first: without a declared
// kubernetes.address kubeadm chooses it, and nothing in configuration names it.
// Otherwise it is the local API proxy backend, which a saved context or a
// bundle from before kubernetes.address was recorded leaves as the only copy.
// Either is the node's own, so a different member still fails to match.
func reportedKubernetesAddress(status *agentapi.NodeStatus) (netip.Addr, bool) {
	if addr, err := netip.ParseAddr(status.GetKubernetes().GetEtcdPeerAddress()); err == nil {
		return addr.Unmap(), true
	}
	for _, backend := range status.GetApiProxy().GetBackends() {
		if !backend.GetLocal() {
			continue
		}
		if addr, ok := inventory.BackendKubernetesAddress(backend.GetAddress()); ok {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

func wipeNodeInventory(ctx context.Context, opts wipeNodeOptions, stderr io.Writer) (inventory.Inventory, error) {
	if strings.TrimSpace(opts.configPath) != "" || strings.TrimSpace(opts.inventoryPath) != "" {
		inv, err := loadWipeInventory(ctx, opts.configPath, opts.inventoryPath, stderr)
		if err != nil {
			return inventory.Inventory{}, err
		}
		return overlayWipeContext(ctx, inv, opts.workstationConfig, opts.contextName, opts.configPath)
	}
	topology, err := workstation.ResolveTopology(workstation.ResolveRequest{
		ConfigPath:  strings.TrimSpace(opts.workstationConfig),
		ContextName: strings.TrimSpace(opts.contextName),
	})
	if err != nil {
		return inventory.Inventory{}, fmt.Errorf("resolve cluster from workstation context: %w", err)
	}
	return topology.Inventory(), nil
}

func resolveWipeNodeTarget(ctx context.Context, opts wipeNodeOptions, stderr io.Writer) (inventory.PlannedNode, bool, error) {
	hasExplicitTopology := strings.TrimSpace(opts.configPath) != "" || strings.TrimSpace(opts.inventoryPath) != ""
	if !hasExplicitTopology {
		topology, err := workstation.ResolveTopology(workstation.ResolveRequest{
			ConfigPath:  strings.TrimSpace(opts.workstationConfig),
			ContextName: strings.TrimSpace(opts.contextName),
		})
		if err != nil {
			return inventory.PlannedNode{}, false, fmt.Errorf("resolve node from workstation context: %w", err)
		}
		for _, node := range topology.Nodes {
			if node.Name != opts.selectedNodes.values[0] {
				continue
			}
			return plannedWipeNode(node.InventoryNode()), len(topology.Nodes) > 1, nil
		}
		return inventory.PlannedNode{}, false, fmt.Errorf("node %q is not in context %q", opts.selectedNodes.values[0], topology.ContextName)
	}

	inv, err := loadWipeInventory(ctx, opts.configPath, opts.inventoryPath, stderr)
	if err != nil {
		return inventory.PlannedNode{}, false, err
	}
	inv, err = overlayWipeContext(ctx, inv, opts.workstationConfig, opts.contextName, opts.configPath)
	if err != nil {
		return inventory.PlannedNode{}, false, err
	}
	plan, err := planWipeInventory(inv)
	if err != nil {
		return inventory.PlannedNode{}, false, err
	}
	targets, partial, err := wipeClusterTargets(plan, false, opts.selectedNodes.values)
	if err != nil {
		return inventory.PlannedNode{}, false, err
	}
	return targets[0], partial, nil
}

// plannedWipeNode returns the agent-managed node as a wipe target.
func plannedWipeNode(node inventory.Node) inventory.PlannedNode {
	return inventory.PlannedNode{
		Name:         node.Name,
		Address:      node.Address,
		SystemRole:   node.SystemRole,
		Access:       node.Access,
		EnrollmentID: node.EnrollmentID,
		MachineID:    node.MachineID,
	}
}

func loadWipeInventory(ctx context.Context, configPath, inventoryPath string, stderr io.Writer) (inventory.Inventory, error) {
	inputs := 0
	for _, value := range []string{configPath, inventoryPath} {
		if strings.TrimSpace(value) != "" {
			inputs++
		}
	}
	if inputs != 1 {
		return inventory.Inventory{}, fmt.Errorf("exactly one of --config or --inventory is required")
	}
	if strings.TrimSpace(inventoryPath) != "" {
		return loadInventory(inventoryPath)
	}
	inv, err := readManagementInventory(configPath)
	if err != nil {
		return inventory.Inventory{}, err
	}
	topology, err := resolveClusterConfigTopology(ctx, configPath)
	if err != nil {
		return inventory.Inventory{}, err
	}
	for index := range inv.Nodes {
		enrolled, ok := enrolledTarget(ctx, "", "", topology.ClusterName, inv.Nodes[index].Name)
		if !ok {
			continue
		}
		inv.Nodes[index].Address = enrolled.endpoint.ManagementAddress()
		inv.Nodes[index].EnrollmentID = enrolled.enrollmentID
		inv.Nodes[index].MachineID = enrolled.machineID
	}
	return inv, nil
}

func overlayWipeContext(ctx context.Context, inv inventory.Inventory, configPath, contextName, sourcePath string) (inventory.Inventory, error) {
	if sourcePath != "" && ctx.Value(observedManagementKey{}) != nil {
		return inv, nil
	}
	if strings.TrimSpace(configPath) == "" && strings.TrimSpace(contextName) == "" {
		complete := len(inv.Nodes) > 0
		for _, node := range inv.Nodes {
			complete = complete && strings.TrimSpace(node.EnrollmentID) != "" && strings.TrimSpace(node.MachineID) != ""
		}
		if complete {
			return inv, nil
		}
		if sourcePath == "" {
			return inventory.Inventory{}, fmt.Errorf("inventory nodes are not enrolled on this workstation; select their saved --context or use --config with the cluster configuration")
		}
		data, err := os.ReadFile(sourcePath)
		if err == nil {
			if _, err := managementClientForConfig(sourcePath); err != nil {
				return inventory.Inventory{}, err
			}
			if source, decodeErr := configbundle.DecodeSource(bytes.NewReader(data)); decodeErr == nil {
				authentication, err := source.ManagementAuthentication()
				if err != nil {
					return inventory.Inventory{}, err
				}
				if source.Spec.ManagementIdentity != "" || authentication == managementidentity.TrustedNetwork {
					return inv, nil
				}
			}
		}
		return inventory.Inventory{}, fmt.Errorf("workstation context needs refreshing; run: %s", contextSaveInvocation(sourcePath))
	}
	topology, err := workstation.ResolveTopology(workstation.ResolveRequest{ConfigPath: strings.TrimSpace(configPath), ContextName: strings.TrimSpace(contextName)})
	if err != nil {
		return inventory.Inventory{}, fmt.Errorf("resolve enrolled node identities: %w", err)
	}
	byName := make(map[string]workstation.TopologyNode, len(topology.Nodes))
	for _, node := range topology.Nodes {
		byName[node.Name] = node
	}
	for index := range inv.Nodes {
		node, ok := byName[inv.Nodes[index].Name]
		if !ok {
			return inventory.Inventory{}, fmt.Errorf("node %q from wipe input is missing from context %q", inv.Nodes[index].Name, topology.ContextName)
		}
		inv.Nodes[index].Address = node.InventoryNode().Address
		inv.Nodes[index].Access = inventory.Access{Method: "agent"}
		inv.Nodes[index].EnrollmentID = node.EnrollmentID
		inv.Nodes[index].MachineID = node.MachineID
	}
	return inv, nil
}

type wipeClusterReport struct {
	Output              string                          `json:"-"`
	APIVersion          string                          `json:"apiVersion"`
	Kind                string                          `json:"kind"`
	Command             string                          `json:"command"`
	Plan                bool                            `json:"plan"`
	PartialCluster      bool                            `json:"partialCluster"`
	Targets             []wipeClusterTarget             `json:"targets"`
	KubernetesCleanup   string                          `json:"kubernetesCleanup"`
	NodeLocalOperations []wipeClusterNodeLocalOperation `json:"nodeLocalOperations"`
	WipedState          []string                        `json:"wipedState"`
	PreservedState      []string                        `json:"preservedState"`
	NextAction          string                          `json:"nextAction,omitempty"`
	Refusals            []string                        `json:"refusals,omitempty"`
	Nodes               []wipeClusterNodeResult         `json:"nodes,omitempty"`
}

type wipeNodeReport struct {
	wipeClusterReport
	KubernetesDiagnostics []string `json:"kubernetesDiagnostics,omitempty"`
	EtcdCleanup           string   `json:"etcdCleanup,omitempty"`
	EtcdCoordinator       string   `json:"etcdCoordinator,omitempty"`
	EtcdMemberID          string   `json:"etcdMemberID,omitempty"`
}

type wipeClusterTarget struct {
	Name       string `json:"name"`
	Address    string `json:"address"`
	SystemRole string `json:"systemRole"`
}

type wipeClusterNodeLocalOperation struct {
	Node                   string   `json:"node"`
	OperationKind          string   `json:"operationKind"`
	ResetScope             string   `json:"resetScope"`
	TargetGenerationID     string   `json:"targetGenerationID,omitempty"`
	DiscardClusterIdentity bool     `json:"discardClusterIdentity"`
	WipeSurfaces           []string `json:"wipeSurfaces"`
}

type wipeClusterNodeResult struct {
	Node          string   `json:"node"`
	Endpoint      string   `json:"endpoint,omitempty"`
	Accepted      bool     `json:"accepted"`
	OperationID   string   `json:"operationID,omitempty"`
	OperationKind string   `json:"operationKind,omitempty"`
	Phase         string   `json:"phase,omitempty"`
	Terminal      bool     `json:"terminal,omitempty"`
	Result        string   `json:"result,omitempty"`
	Diagnostics   []string `json:"diagnostics,omitempty"`
}

func newWipeClusterReport(planOnly bool, partial bool, nodes []inventory.PlannedNode) wipeClusterReport {
	report := wipeClusterReport{
		APIVersion:        operation.APIVersion,
		Kind:              "WipeClusterReport",
		Command:           "katlctl cluster wipe",
		Plan:              planOnly,
		PartialCluster:    partial,
		KubernetesCleanup: "not-attempted",
		WipedState: []string{
			"katlos-boot-artifacts",
			"disk-boot-path",
		},
		PreservedState: []string{
			"existing-kubernetes-state-until-installer-reinstall",
			"existing-kubelet-etcd-cni-and-container-runtime-state-until-installer-reinstall",
			"existing-generation-operation-and-node-identity-state-until-installer-reinstall",
			"off-node-artifacts",
			"operator-workstations",
			"external-backups",
			"external-load-balancers",
			"non-target-disks",
		},
	}
	for _, node := range nodes {
		report.Targets = append(report.Targets, wipeClusterTarget{
			Name:       node.Name,
			Address:    managementHost(node.ManagementEndpoint()),
			SystemRole: string(node.SystemRole),
		})
	}
	return report
}

func newWipeNodeReport(planOnly bool, partial bool, node inventory.PlannedNode) wipeNodeReport {
	report := wipeNodeReport{wipeClusterReport: newWipeClusterReport(planOnly, partial, []inventory.PlannedNode{node})}
	report.Kind = "WipeNodeReport"
	report.Command = "katlctl node wipe"
	if planOnly && strings.TrimSpace(report.KubernetesCleanup) == "not-attempted" {
		report.KubernetesCleanup = "planned"
	}
	return report
}

func wipeClusterTargets(plan inventory.Plan, all bool, selected []string) ([]inventory.PlannedNode, bool, error) {
	if !all && len(selected) == 0 {
		return nil, false, fmt.Errorf("--all or at least one --node is required")
	}
	byName := make(map[string]inventory.PlannedNode, len(plan.Nodes))
	for _, node := range plan.Nodes {
		byName[node.Name] = node
	}
	if all {
		return slices.Clone(plan.Nodes), false, nil
	}
	targets := make([]inventory.PlannedNode, 0, len(selected))
	seen := make(map[string]struct{}, len(selected))
	for _, name := range selected {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, false, fmt.Errorf("--node value is required")
		}
		if _, ok := seen[name]; ok {
			return nil, false, fmt.Errorf("duplicate --node %q", name)
		}
		seen[name] = struct{}{}
		node, ok := byName[name]
		if !ok {
			return nil, false, fmt.Errorf("--node %q is not in the inventory", name)
		}
		targets = append(targets, node)
	}
	return targets, len(targets) != len(plan.Nodes), nil
}

func planWipeInventory(inv inventory.Inventory) (inventory.Plan, error) {
	// Wiping targets existing nodes; it must not compile desired software or
	// require a valid Kubernetes bootstrap configuration.
	plan := inventory.Plan{ControlPlaneEndpoint: inv.ControlPlaneEndpoint}
	seen := map[string]bool{}
	for _, node := range inv.Nodes {
		if node.Name == "" || seen[node.Name] {
			return inventory.Plan{}, fmt.Errorf("wipe inventory requires unique, nonempty node names")
		}
		seen[node.Name] = true
		if node.SystemRole != inventory.RoleControlPlane && node.SystemRole != inventory.RoleWorker {
			return inventory.Plan{}, fmt.Errorf("node %q has unsupported role %q", node.Name, node.SystemRole)
		}
		plan.Nodes = append(plan.Nodes, inventory.PlannedNode{
			Name:              node.Name,
			Address:           node.Address,
			KubernetesAddress: node.KubernetesAddress,
			SystemRole:        node.SystemRole,
			Access:            inventory.Access{Method: "agent"},
			EnrollmentID:      node.EnrollmentID,
			MachineID:         node.MachineID,
		})
	}
	return plan, nil
}

func preflightWipeCluster(ctx context.Context, connector cluster.AgentConnector, report *wipeClusterReport, targets []inventory.PlannedNode) (map[string]*agentapi.NodeStatus, error) {
	var failures []string
	statuses := make(map[string]*agentapi.NodeStatus, len(targets))
	for _, node := range targets {
		result := wipeClusterNodeResult{Node: node.Name}
		if node.Address.IsZero() {
			result.Result = "refused"
			result.Diagnostics = append(result.Diagnostics, "inventory node address is required")
			report.Nodes = append(report.Nodes, result)
			failures = append(failures, node.Name)
			continue
		}
		if node.Access.Method != "agent" {
			result.Result = "refused"
			result.Diagnostics = append(result.Diagnostics, fmt.Sprintf("inventory access method %q is not supported", node.Access.Method))
			report.Nodes = append(report.Nodes, result)
			failures = append(failures, node.Name)
			continue
		}
		conn, err := connector.Connect(ctx, node)
		if err != nil {
			result.Result = "refused"
			result.Diagnostics = append(result.Diagnostics, inventory.Redact(err.Error()))
			report.Nodes = append(report.Nodes, result)
			failures = append(failures, node.Name)
			continue
		}
		result.Endpoint = conn.Endpoint
		status, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
		closeErr := closeAgentConnection(conn)
		if err != nil {
			result.Diagnostics = append(result.Diagnostics, inventory.Redact(err.Error()))
		} else {
			target := managementTarget{nodeName: node.Name, enrollmentID: node.EnrollmentID, machineID: node.MachineID}
			if verifyErr := bindManagementStatus(&target, status); verifyErr != nil {
				result.Diagnostics = append(result.Diagnostics, inventory.Redact(verifyErr.Error()))
			} else {
				statuses[node.Name] = status
			}
			result.Diagnostics = append(result.Diagnostics, wipeClusterStatusDiagnostics(status)...)
		}
		if closeErr != nil {
			result.Diagnostics = append(result.Diagnostics, inventory.Redact(closeErr.Error()))
		}
		if len(result.Diagnostics) > 0 {
			result.Result = "refused"
			failures = append(failures, node.Name)
		}
		report.Nodes = append(report.Nodes, result)
	}
	if len(failures) > 0 {
		report.Refusals = append(report.Refusals, "node-local preflight failed for: "+strings.Join(failures, ","))
		return statuses, fmt.Errorf("node-local preflight failed for: %s", strings.Join(failures, ","))
	}
	report.Nodes = nil
	return statuses, nil
}

func wipeClusterStatusDiagnostics(status *agentapi.NodeStatus) []string {
	if status == nil {
		return []string{"node status is missing"}
	}
	var diagnostics []string
	if status.GetApiVersion() != operation.APIVersion {
		diagnostics = append(diagnostics, fmt.Sprintf("node reports API version %q", status.GetApiVersion()))
	}
	if !containsString(status.GetSupportedOperationKinds(), wipeClusterOperationKind) {
		diagnostics = append(diagnostics, wipeClusterOperationKind+" operation is not supported")
	}
	if status.GetOperationLockHeld() {
		diagnostics = append(diagnostics, "operation lock is held by "+strings.Join(status.GetActiveOperationIds(), ","))
	}
	if strings.TrimSpace(status.GetMachineId()) == "" {
		diagnostics = append(diagnostics, "node did not report a machine identity")
	}
	return diagnostics
}

func plannedWipeClusterOperations(targets []inventory.PlannedNode) []wipeClusterNodeLocalOperation {
	operations := make([]wipeClusterNodeLocalOperation, 0, len(targets))
	for _, node := range targets {
		operations = append(operations, wipeClusterOperation(node))
	}
	return operations
}

func wipeClusterOperation(node inventory.PlannedNode) wipeClusterNodeLocalOperation {
	return wipeClusterNodeLocalOperation{
		Node:                   node.Name,
		OperationKind:          wipeClusterOperationKind,
		ResetScope:             "cluster",
		DiscardClusterIdentity: true,
		WipeSurfaces: []string{
			"katlos-boot-artifacts",
			"disk-boot-path",
		},
	}
}

func wipeNodeOperation(node inventory.PlannedNode) wipeClusterNodeLocalOperation {
	operation := wipeClusterOperation(node)
	operation.ResetScope = "node"
	return operation
}

func submitWipeCluster(ctx context.Context, connector cluster.AgentConnector, report *wipeClusterReport, targets []inventory.PlannedNode, statuses map[string]*agentapi.NodeStatus, clientRequestID string, timeout string, noWait bool, waitTimeout time.Duration, stderr io.Writer) error {
	var failures []string
	for _, node := range targets {
		result := wipeClusterNodeResult{Node: node.Name}
		conn, err := connector.Connect(ctx, node)
		if err != nil {
			result.Diagnostics = append(result.Diagnostics, inventory.Redact(err.Error()))
			report.Nodes = append(report.Nodes, result)
			failures = append(failures, node.Name)
			continue
		}
		result.Endpoint = conn.Endpoint
		operationSpec := wipeClusterOperation(node)
		if report.Kind == "WipeNodeReport" {
			operationSpec = wipeNodeOperation(node)
		}
		actor := strings.TrimSpace(report.Command)
		if actor == "" {
			actor = "katlctl cluster wipe"
		}
		status := statuses[node.Name]
		if status == nil {
			result.Diagnostics = append(result.Diagnostics, "verified node status is missing")
			report.Nodes = append(report.Nodes, result)
			failures = append(failures, node.Name)
			_ = closeAgentConnection(conn)
			continue
		}
		accepted, err := conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{
			ApiVersion:                  operation.APIVersion,
			Kind:                        "SubmitOperationRequest",
			ClientRequestId:             clientRequestID,
			OperationKind:               operationSpec.OperationKind,
			Actor:                       actor,
			ExpectedEnrollmentId:        status.GetEnrollmentId(),
			ExpectedInventoryNodeName:   status.GetInventoryNodeName(),
			ExpectedMachineId:           status.GetMachineId(),
			ExpectedCurrentGenerationId: status.GetCurrentGenerationId(),
			OperationTimeout:            timeout,
			DestructiveReset: &agentapi.DestructiveResetOperationRequest{
				InventoryNodeName:      operationSpec.Node,
				ResetScope:             operationSpec.ResetScope,
				TargetGenerationId:     operationSpec.TargetGenerationID,
				DiscardClusterIdentity: operationSpec.DiscardClusterIdentity,
				WipeSurfaces:           operationSpec.WipeSurfaces,
			},
		})
		if err != nil {
			result.Diagnostics = append(result.Diagnostics, inventory.Redact(err.Error()))
			failures = append(failures, node.Name)
		} else if accepted == nil {
			result.Diagnostics = append(result.Diagnostics, "agent did not return operation acceptance")
			failures = append(failures, node.Name)
		} else {
			result.Accepted = true
			if noWait {
				result.OperationID = accepted.GetOperationId()
			}
			result.OperationKind = accepted.GetOperationKind()
			if status := accepted.GetInitialStatus(); status != nil {
				result.Phase = status.GetPhase()
				result.Terminal = status.GetTerminal()
				result.Result = status.GetResult()
				if strings.TrimSpace(status.GetFailureReason()) != "" {
					result.Diagnostics = append(result.Diagnostics, inventory.Redact(status.GetFailureReason()))
				}
			}
			if !noWait {
				waitCtx, cancel := context.WithTimeout(ctx, waitTimeout)
				status := accepted.GetInitialStatus()
				if status == nil {
					status, err = conn.Client.GetOperation(waitCtx, &agentapi.GetOperationRequest{OperationId: accepted.GetOperationId(), IncludeDiagnostics: "normal"})
				}
				if err == nil && status != nil && !status.GetTerminal() {
					status, err = followOperation(waitCtx, conn.Client, &agentapi.GetOperationRequest{OperationId: accepted.GetOperationId(), IncludeDiagnostics: "normal"}, status, stderr)
				}
				cancel()
				if err != nil {
					result.Diagnostics = append(result.Diagnostics, inventory.Redact(err.Error()))
					failures = append(failures, node.Name)
				} else if status == nil {
					result.Diagnostics = append(result.Diagnostics, "agent returned an empty operation status")
					failures = append(failures, node.Name)
				} else {
					result.Phase = status.GetPhase()
					result.Terminal = status.GetTerminal()
					result.Result = status.GetResult()
					if resultErr := operationResultError(status); resultErr != nil {
						result.Diagnostics = append(result.Diagnostics, inventory.Redact(resultErr.Error()))
						failures = append(failures, node.Name)
					}
				}
			}
		}
		closeErr := closeAgentConnection(conn)
		if closeErr != nil {
			result.Diagnostics = append(result.Diagnostics, inventory.Redact(closeErr.Error()))
			failures = append(failures, node.Name)
		}
		report.Nodes = append(report.Nodes, result)
	}
	if len(failures) > 0 {
		return fmt.Errorf("destructive reset submission failed for: %s", strings.Join(failures, ","))
	}
	return nil
}

func closeAgentConnection(conn cluster.AgentConnection) error {
	if conn.Close == nil {
		return nil
	}
	return conn.Close()
}

func printWipeClusterReport(stdout io.Writer, report wipeClusterReport) error {
	if report.Output == "text" {
		return printWipeText(stdout, report)
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal cluster wipe report: %w", err)
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

func printWipeNodeReport(stdout io.Writer, report wipeNodeReport) error {
	if report.Output == "text" {
		if err := printWipeText(stdout, report.wipeClusterReport); err != nil {
			return err
		}
		if strings.TrimSpace(report.EtcdCleanup) != "" {
			fmt.Fprintf(stdout, "etcd cleanup=%s coordinator=%s member=%s\n", report.EtcdCleanup, report.EtcdCoordinator, report.EtcdMemberID)
		}
		if strings.TrimSpace(report.KubernetesCleanup) != "" {
			fmt.Fprintf(stdout, "Kubernetes cleanup=%s\n", report.KubernetesCleanup)
		}
		for _, diagnostic := range report.KubernetesDiagnostics {
			fmt.Fprintf(stdout, "Kubernetes: %s\n", diagnostic)
		}
		return nil
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal wipe node report: %w", err)
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

func printWipeText(stdout io.Writer, report wipeClusterReport) error {
	action := "wipe"
	if report.Plan {
		action = "wipe plan"
	}
	fmt.Fprintf(stdout, "%s:\n", action)
	w := newTable(stdout)
	w.row("NODE", "ROLE", "ADDRESS", "RESULT")
	results := make(map[string]string, len(report.Nodes))
	for _, node := range report.Nodes {
		result := node.Result
		if result == "" {
			switch {
			case report.Plan:
				result = "planned"
			case node.Accepted:
				result = "accepted"
			default:
				result = "failed"
			}
		}
		results[node.Node] = result
	}
	for _, target := range report.Targets {
		result := results[target.Name]
		if result == "" {
			if report.Plan {
				result = "planned"
			} else {
				result = "failed"
			}
		}
		w.row(target.Name, target.SystemRole, target.Address, result)
	}
	if err := w.flush(); err != nil {
		return err
	}
	if report.Plan {
		if len(report.WipedState) > 0 {
			fmt.Fprintf(stdout, "Wipes: %s\n", strings.Join(report.WipedState, "; "))
		}
		if len(report.PreservedState) > 0 {
			fmt.Fprintf(stdout, "Preserves: %s\n", strings.Join(report.PreservedState, "; "))
		}
	}
	for _, refusal := range report.Refusals {
		fmt.Fprintf(stdout, "Refused: %s\n", refusal)
	}
	for _, node := range report.Nodes {
		for _, diagnostic := range node.Diagnostics {
			fmt.Fprintf(stdout, "%s: %s\n", node.Node, diagnostic)
		}
	}
	if strings.TrimSpace(report.NextAction) != "" {
		fmt.Fprintf(stdout, "Next: %s\n", report.NextAction)
	}
	return nil
}

func wipeNextAction(noWait bool) string {
	if noWait {
		return "wait for every destructive reset to succeed and power off its node, then select installer media or PXE and start each node"
	}
	return "each wiped node is powering off; select installer media or PXE, then start it to reinstall"
}

type wipeNodeCleanupResult struct {
	Status      string
	Diagnostics []string
}

func cleanupWipeNodeKubernetes(ctx context.Context, kubeconfigPath string, node inventory.PlannedNode, timeout string) wipeNodeCleanupResult {
	result := wipeNodeCleanupResult{Status: "succeeded"}
	diagnostic := func(format string, args ...any) {
		result.Diagnostics = append(result.Diagnostics, inventory.Redact(fmt.Sprintf(format, args...)))
	}
	run := func(name string, args ...string) bool {
		argv := append([]string{"kubectl", "--kubeconfig", kubeconfigPath}, args...)
		output, err := operatorKubectlRunner.Run(ctx, argv)
		if err != nil {
			diagnostic("%s failed: %v", name, err)
			return false
		}
		if output.ExitStatus != 0 {
			diagnostic("%s failed: %s", name, strings.TrimSpace(output.Stderr))
			return false
		}
		return true
	}

	_ = run("cordon node", "cordon", node.Name)
	drainTimeout := strings.TrimSpace(timeout)
	if drainTimeout == "" {
		drainTimeout = "10m"
	}
	_ = run("drain node", "drain", node.Name, "--ignore-daemonsets", "--delete-emptydir-data", "--force", "--timeout="+drainTimeout)
	if !run("delete node", "delete", "node", node.Name, "--ignore-not-found=true") {
		result.Status = "recovery-required"
		return result
	}
	if len(result.Diagnostics) > 0 {
		result.Status = "best-effort"
	}
	return result
}

func prepareWipeNodeKubernetes(ctx context.Context, kubeconfigPath string, node inventory.PlannedNode, timeout string) wipeNodeCleanupResult {
	result := wipeNodeCleanupResult{Status: "succeeded"}
	run := func(name string, args ...string) {
		argv := append([]string{"kubectl", "--kubeconfig", kubeconfigPath}, args...)
		output, err := operatorKubectlRunner.Run(ctx, argv)
		if err != nil {
			result.Diagnostics = append(result.Diagnostics, inventory.Redact(fmt.Sprintf("%s failed: %v", name, err)))
		} else if output.ExitStatus != 0 {
			result.Diagnostics = append(result.Diagnostics, inventory.Redact(fmt.Sprintf("%s failed: %s", name, strings.TrimSpace(output.Stderr))))
		}
	}
	run("cordon node", "cordon", node.Name)
	if strings.TrimSpace(timeout) == "" {
		timeout = "10m"
	}
	run("drain node", "drain", node.Name, "--ignore-daemonsets", "--delete-emptydir-data", "--force", "--timeout="+timeout)
	if len(result.Diagnostics) > 0 {
		result.Status = "best-effort"
	}
	return result
}

func deleteWipeNodeKubernetes(ctx context.Context, kubeconfigPath string, node inventory.PlannedNode, apiserver inventory.TLSEndpoint) wipeNodeCleanupResult {
	result := wipeNodeCleanupResult{Status: "succeeded"}
	argv := []string{"kubectl", "--kubeconfig", kubeconfigPath, "--server=" + apiserver.URL(), "--tls-server-name=" + apiserver.ServerName.String(), "delete", "node", node.Name, "--ignore-not-found=true"}
	output, err := operatorKubectlRunner.Run(ctx, argv)
	if err != nil {
		result.Status = "recovery-required"
		result.Diagnostics = append(result.Diagnostics, inventory.Redact(fmt.Sprintf("delete node failed: %v", err)))
	} else if output.ExitStatus != 0 {
		result.Status = "recovery-required"
		result.Diagnostics = append(result.Diagnostics, inventory.Redact(fmt.Sprintf("delete node failed: %s", strings.TrimSpace(output.Stderr))))
	}
	return result
}

type execWipeNodeKubectlRunner struct{}

func (execWipeNodeKubectlRunner) Run(ctx context.Context, argv []string) (readiness.CommandResult, error) {
	if len(argv) == 0 {
		return readiness.CommandResult{}, fmt.Errorf("argv is required")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitStatus := int32(0)
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitStatus = int32(exitErr.ExitCode())
		} else {
			return readiness.CommandResult{}, err
		}
	}
	return readiness.CommandResult{
		ExitStatus: exitStatus,
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
	}, nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func newConfigPathCommand(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "path",
		Short: "Print the workstation context file path",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runConfigPath(stdout, stderr)
		},
	}
}

func runConfigPath(stdout, stderr io.Writer) error {
	_ = stderr
	path, err := workstation.ConfigPath()
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, path)
	return nil
}

type configTopologyOptions struct {
	configPath  string
	contextName string
	output      string
}

func newConfigTopologyCommand(stdout, stderr io.Writer) *cobra.Command {
	opts := configTopologyOptions{output: "text"}
	cmd := &cobra.Command{
		Use:   "topology",
		Short: "Print the resolved workstation topology",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runConfigTopology(opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "context-file", "", "workstation context file path")
	cmd.Flags().Lookup("context-file").Hidden = true
	cmd.Flags().StringVar(&opts.contextName, "context", "", "context name")
	addOutputFlag(cmd, &opts.output, "text", "text", "json")
	return cmd
}

func runConfigTopology(opts configTopologyOptions, stdout, stderr io.Writer) error {
	_ = stderr
	if opts.output != "json" && opts.output != "text" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	resolved, err := workstation.ResolveTopology(workstation.ResolveRequest{
		ConfigPath:  opts.configPath,
		ContextName: opts.contextName,
	})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no saved katlctl contexts; create one with 'katlctl context save --config cluster.yaml'")
		}
		return err
	}
	if opts.output == "text" {
		w := newTable(stdout)
		w.row("Context:", resolved.ContextName)
		w.row("Cluster:", resolved.ClusterName)
		w.row("NODE", "ROLE", "ENDPOINT")
		for _, node := range resolved.Nodes {
			w.row(node.Name, string(node.SystemRole), node.ManagementEndpoint.String())
		}
		return w.flush()
	}
	data, err := json.MarshalIndent(resolved, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal topology: %w", err)
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

type configBundleOptions struct {
	sourcePath          string
	outputPath          string
	katlosImageURL      string
	katlosImageMetadata string
}

type katlosImageArtifactMetadata = katlosimage.ArtifactMetadata

type nodeConfigInputOptions struct {
	configPath     string
	nodeName       string
	sourceID       string
	desiredVersion string
}

type configValidationNode struct {
	Name         string `json:"name"`
	ControlPlane bool   `json:"controlPlane,omitempty"`
}

type configValidationReport struct {
	ExtensionResolution string                            `json:"extensionResolution,omitempty"`
	APIVersion          string                            `json:"apiVersion"`
	Kind                string                            `json:"kind"`
	Source              string                            `json:"source"`
	ClusterName         string                            `json:"clusterName"`
	Nodes               []configValidationNode            `json:"nodes"`
	Warnings            []configbundle.CompilationWarning `json:"warnings,omitempty"`
}

func newConfigValidateCommand(stdout, stderr io.Writer) *cobra.Command {
	output := "text"
	cmd := &cobra.Command{
		Use:   "validate SOURCE",
		Short: "Validate cluster intent and local inputs without acquiring extensions",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return runConfigValidate(args[0], output, stdout, stderr)
		},
	}
	addOutputFlag(cmd, &output, output, "text", "json")
	return cmd
}

// planConfigFile applies the validation that config validate reports.
func planConfigFile(sourcePath string) (configbundle.ConfigurationPlan, error) {
	if err := configbundle.ValidateSourceFile(sourcePath); err != nil {
		return configbundle.ConfigurationPlan{}, err
	}
	return configbundle.PlanConfiguration(configbundle.BuildRequest{
		SourcePath:     sourcePath,
		KatlctlVersion: version,
		KatlctlCommit:  commit,
		CreatedBy:      configBundleCreator,
	})
}

func runConfigValidate(sourcePath, output string, stdout, stderr io.Writer) error {
	if output != "text" && output != "json" {
		return fmt.Errorf("--output = %q, want text or json", output)
	}
	result, err := planConfigFile(sourcePath)
	if err != nil {
		return err
	}
	// Only validate needs the sources present; add-node edits the file and
	// submits nothing.
	if err := configbundle.CheckSecretSources(sourcePath, os.LookupEnv); err != nil {
		return err
	}
	nodes := make([]configValidationNode, 0, len(result.Plan.Nodes))
	for _, node := range result.Plan.Nodes {
		nodes = append(nodes, configValidationNode{
			Name:         node.Name,
			ControlPlane: node.InstallManifest.Node.SystemRole == string(inventory.RoleControlPlane),
		})
	}
	report := configValidationReport{
		APIVersion:  configbundle.APIVersion,
		Kind:        "ClusterConfigValidation",
		Source:      sourcePath,
		ClusterName: result.ClusterName,
		Nodes:       nodes,
	}
	for _, selections := range result.SystemExtensionSelections {
		if len(selections) > 0 {
			report.ExtensionResolution = "requires-target-runtime"
			break
		}
	}
	if output == "text" {
		if _, err := fmt.Fprintf(stdout, "%s is valid for cluster %s (%d node(s))\n", sourcePath, report.ClusterName, len(report.Nodes)); err != nil {
			return err
		}
		if report.ExtensionResolution != "" {
			_, err := fmt.Fprintln(stdout, "Extension artifacts and compatibility are checked against the target runtime during installation or apply.")
			return err
		}
		return nil
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config validation report: %w", err)
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

func newConfigSchemaCommand(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "schema",
		Short: "Print the ClusterConfig JSON Schema",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			_ = stderr
			data, err := configbundle.SourceSchema()
			if err != nil {
				return err
			}
			_, err = stdout.Write(data)
			return err
		},
	}
}

type configBundleReport struct {
	APIVersion  string                            `json:"apiVersion"`
	Kind        string                            `json:"kind"`
	Output      string                            `json:"output"`
	ArchiveSize int64                             `json:"archiveSizeBytes"`
	Warnings    []configbundle.CompilationWarning `json:"warnings,omitempty"`
	Extensions  []extensionPlanEntry              `json:"extensions,omitempty"`
}

func newConfigBundleCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := configBundleOptions{}
	cmd := &cobra.Command{
		Use:   "bundle SOURCE --output PATH",
		Short: "Compile a cluster config into a Katl config bundle",
		Long: `Compile a cluster config into a Katl config bundle.

The command checks the provenance of every bundle: selection before it downloads
the extension, lists the verdicts and stores them in the bundle. An invalid
attestation stops it without writing the bundle.`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 {
				return fmt.Errorf("exactly one source config path is required")
			}
			opts.sourcePath = args[0]
			return nil
		},
		RunE: func(_ *cobra.Command, _ []string) error {
			return runConfigBundle(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.outputPath, "output", "", "bundle output path")
	cmd.Flags().StringVar(&opts.katlosImageURL, "katlos-image-url", "", "published KatlOS install image URL for PXE")
	cmd.Flags().StringVar(&opts.katlosImageMetadata, "katlos-image-metadata", "", "published KatlOS install image metadata JSON for PXE")
	return cmd
}

func runConfigBundle(ctx context.Context, opts configBundleOptions, stdout, stderr io.Writer) error {
	if strings.TrimSpace(opts.outputPath) == "" {
		return fmt.Errorf("--output is required")
	}
	katlosImage, err := loadKatlosImagePlanningInput(opts.katlosImageURL, opts.katlosImageMetadata)
	if err != nil {
		return err
	}
	managementIdentities, err := managementPlanningForSource(opts.sourcePath, stderr)
	if err != nil {
		return fmt.Errorf("prepare management access: %w", err)
	}
	result, err := configbundle.WriteArchive(opts.outputPath, configbundle.BuildRequest{
		Context:           ctx,
		SourcePath:        opts.sourcePath,
		KatlctlVersion:    version,
		KatlctlCommit:     commit,
		CreatedBy:         configBundleCreator,
		Planning:          configbundle.PlanningInputs{KatlosImage: katlosImage, ManagementIdentities: managementIdentities},
		ExtensionAdmitter: newExtensionAdmitter(ctx, stderr, nil),

		ResolveSystemExtension: fetchExtension,
	})
	if err != nil {
		return withTargetImageFlags(err)
	}
	report := configBundleReport{
		APIVersion:  configbundle.APIVersion,
		Kind:        "ConfigBundleReport",
		Output:      opts.outputPath,
		ArchiveSize: result.ArchiveSize,
		Warnings:    result.Warnings,
		Extensions:  compiledExtensionEntries(result.SystemExtensionReport),
	}
	if err := writeExtensionPlan(stderr, report.Extensions); err != nil {
		return err
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config bundle report: %w", err)
	}
	if _, err = stdout.Write(append(data, '\n')); err != nil {
		return err
	}
	return writeCompilationWarnings(stderr, result.Warnings)
}

// withTargetImageFlags says how to name the target version when a refusal is
// for want of it.
func withTargetImageFlags(err error) error {
	if !errors.Is(err, systemextensionbundle.ErrUnknownTargetVersion) {
		return err
	}
	return fmt.Errorf("%w; name the target KatlOS image with the --katlos-image-url and --katlos-image-metadata flags of 'katlctl config bundle'", err)
}

func loadKatlosImagePlanningInput(imageURL, metadataPath string) (manifest.KatlosImage, error) {
	imageURL = strings.TrimSpace(imageURL)
	metadataPath = strings.TrimSpace(metadataPath)
	if (imageURL == "") != (metadataPath == "") {
		return manifest.KatlosImage{}, fmt.Errorf("--katlos-image-url and --katlos-image-metadata must be used together")
	}
	if imageURL == "" {
		return manifest.KatlosImage{}, nil
	}
	parsedURL, err := url.Parse(imageURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return manifest.KatlosImage{}, fmt.Errorf("--katlos-image-url must be an http or https URL")
	}
	data, err := os.ReadFile(metadataPath)
	if err != nil {
		return manifest.KatlosImage{}, fmt.Errorf("read KatlOS image metadata: %w", err)
	}
	var metadata katlosImageArtifactMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return manifest.KatlosImage{}, fmt.Errorf("decode KatlOS image metadata: %w", err)
	}
	if metadata.APIVersion != "katl.dev/v1alpha1" || metadata.Kind != "KatlOSImageArtifact" || metadata.ImageRole != "install" || metadata.Format != "squashfs" {
		return manifest.KatlosImage{}, fmt.Errorf("KatlOS image metadata must describe a katl.dev/v1alpha1 install SquashFS")
	}
	if metadata.SizeBytes <= 0 {
		return manifest.KatlosImage{}, fmt.Errorf("KatlOS image metadata sizeBytes must be positive")
	}
	return manifest.KatlosImage{
		ExtensionRelease: metadata.ExtensionRelease,
		Flavour:          metadata.Flavour,
		URL:              imageURL,
		SHA256:           metadata.SHA256,
		SizeBytes:        uint64(metadata.SizeBytes),
		Version:          metadata.Version,
		Architecture:     metadata.Architecture,
		RuntimeInterface: metadata.RuntimeInterface,
		Role:             metadata.ImageRole,
	}, nil
}

func newConfigRenderNodeCommand(stdout, stderr io.Writer) *cobra.Command {
	opts := nodeConfigInputOptions{}
	mode := generation.ApplyModeAuto
	cmd := &cobra.Command{
		Use:   "render-node",
		Short: "Render one node's runtime configuration from cluster intent",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			data, err := renderNodeConfig(opts, mode, stderr)
			if err != nil {
				return err
			}
			_, err = stdout.Write(data)
			return err
		},
	}
	addNodeConfigInputFlags(cmd, &opts)
	cmd.Flags().StringVar(&mode, "mode", mode, "apply mode: auto, live, or next-boot")
	return cmd
}

func addNodeConfigInputFlags(cmd *cobra.Command, opts *nodeConfigInputOptions) {
	cmd.Flags().StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	cmd.Flags().StringVar(&opts.nodeName, "node", "", "node to select from cluster intent")
	cmd.Flags().StringVar(&opts.sourceID, "source-id", "", "runtime configuration source id; defaults to the cluster name")
	cmd.Flags().StringVar(&opts.desiredVersion, "desired-version", "", "monotonic unsigned runtime configuration version")
}

func renderNodeConfig(opts nodeConfigInputOptions, mode string, stderr io.Writer) ([]byte, error) {
	if strings.TrimSpace(opts.nodeName) == "" {
		return nil, fmt.Errorf("--node is required")
	}
	if strings.TrimSpace(opts.desiredVersion) == "" {
		return nil, fmt.Errorf("--desired-version is required")
	}
	ctx := context.Background()
	config, err := loadNodeConfiguration(ctx, opts.configPath, configbundle.PlanningInputs{Nodes: []string{opts.nodeName}}, newExtensionAdmitter(ctx, stderr, nil))
	if err != nil {
		return nil, err
	}
	render, ok := config.Nodes[opts.nodeName]
	if !ok {
		return nil, fmt.Errorf("node %q is not in the selected configuration", opts.nodeName)
	}
	if sourceID := strings.TrimSpace(opts.sourceID); sourceID != "" {
		render.SourceID = sourceID
	}
	render.DesiredVersion = opts.desiredVersion
	render.ApplyMode = mode
	render.ForThisRelease()
	if err := writeExtensionPlan(stderr, extensionPlanEntries(config.Extensions, opts.nodeName, render.ExtensionAdmission)); err != nil {
		return nil, err
	}
	return configapply.RenderNodeConfigurationChange(render)
}

func configApplySystemExtensionPayloads(payloads []configbundle.SystemExtensionPayload) []configapply.SystemExtensionPayload {
	out := make([]configapply.SystemExtensionPayload, 0, len(payloads))
	for _, payload := range payloads {
		out = append(out, configapply.SystemExtensionPayload{Ref: payload.Ref, Data: slices.Clone(payload.Data), BundleManifest: payload.BundleManifest})
	}
	return out
}

type configApplyOptions struct {
	endpoint                           string
	workstationConfig                  string
	contextName                        string
	nodeConfig                         nodeConfigInputOptions
	mode                               string
	candidateGeneration                string
	clientRequestID                    string
	actor                              string
	plan                               bool
	noWait                             bool
	waitTimeout                        time.Duration
	output                             string
	destructiveStorageAcknowledgements []string
	volumeRebinds                      []string
}

var configApplyNow = func() time.Time { return time.Now().UTC() }

func newConfigApplyCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := configApplyOptions{mode: generation.ApplyModeAuto, actor: "katlctl node apply", output: "text"}
	cmd := &cobra.Command{
		Use:   "apply [NODE]",
		Short: "Advanced: apply a rendered NodeConfigurationChange",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if len(args) == 1 {
				if err := selectHostNode(command, &opts.nodeConfig.nodeName, args); err != nil {
					return err
				}
			}
			return runConfigApply(ctx, opts, stdout, stderr)
		},
	}
	addConfigApplyFlags(cmd, &opts)

	validateOpts := configApplyOptions{mode: generation.ApplyModeAuto, actor: "katlctl node apply validate", plan: true, output: "json"}
	validateCmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate node configuration without accepting an operation",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runConfigApply(ctx, validateOpts, stdout, stderr)
		},
	}
	addConfigApplyFlags(validateCmd, &validateOpts)
	for _, name := range []string{"plan", "no-wait", "timeout", "client-request-id"} {
		if flag := validateCmd.Flags().Lookup(name); flag != nil {
			flag.Hidden = true
		}
	}
	validateCmd.Hidden = true
	cmd.AddCommand(validateCmd)
	statusCmd := newConfigApplyStatusCommand(ctx, stdout, stderr)
	statusCmd.Hidden = true
	cmd.AddCommand(statusCmd)
	return cmd
}

func addConfigApplyFlags(cmd *cobra.Command, opts *configApplyOptions) {
	if opts.waitTimeout == 0 {
		opts.waitTimeout = 30 * time.Minute
	}
	cmd.Flags().StringVar(&opts.endpoint, "endpoint", "", "node address override: IP, hostname, host:port, or tcp:// URL")
	cmd.Flags().StringVar(&opts.workstationConfig, "context-file", "", "workstation context file path")
	cmd.Flags().Lookup("context-file").Hidden = true
	cmd.Flags().StringVar(&opts.contextName, "context", "", "optional saved context created by 'katlctl context save'")
	addNodeConfigInputFlags(cmd, &opts.nodeConfig)
	cmd.Flags().StringVar(&opts.mode, "mode", opts.mode, "apply mode: auto, live, or next-boot")
	cmd.Flags().StringVar(&opts.candidateGeneration, "candidate-generation", "", "candidate generation id")
	for _, name := range []string{"desired-version", "candidate-generation"} {
		if flag := cmd.Flags().Lookup(name); flag != nil {
			flag.Hidden = true
		}
	}
	cmd.Flags().StringVar(&opts.clientRequestID, "client-request-id", "", "optional idempotency key for advanced retry control")
	cmd.Flags().Lookup("client-request-id").Hidden = true
	cmd.Flags().StringVar(&opts.actor, "actor", opts.actor, "operation actor")
	cmd.Flags().Lookup("actor").Hidden = true
	cmd.Flags().Lookup("source-id").Hidden = true
	cmd.Flags().BoolVar(&opts.plan, "plan", opts.plan, "validate and plan without accepting an operation")
	cmd.Flags().BoolVar(&opts.noWait, "no-wait", false, "return after the node accepts the operation")
	cmd.Flags().DurationVar(&opts.waitTimeout, "timeout", opts.waitTimeout, "overall operation wait timeout")
	addOutputFlag(cmd, &opts.output, "text", "text", "json")
	cmd.Flags().StringArrayVar(&opts.destructiveStorageAcknowledgements, "acknowledge-storage-wipe", nil, "deprecated: wipe intent is configured by wipe: true")
	_ = cmd.Flags().MarkHidden("acknowledge-storage-wipe")
	cmd.Flags().StringArrayVar(&opts.volumeRebinds, "rebind-volume", nil, "authorize replacing or erasing one bound volume as NODE/VOLUME (repeatable)")
}

func runConfigApply(ctx context.Context, opts configApplyOptions, stdout, stderr io.Writer) error {
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("--output = %q, want text or json", opts.output)
	}
	if opts.waitTimeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	acknowledgements, err := normalizeDestructiveStorageAcknowledgements(opts.destructiveStorageAcknowledgements)
	if err != nil {
		return err
	}
	rebinds, err := normalizeVolumeRebinds(opts.volumeRebinds)
	if err != nil {
		return err
	}
	requestID, err := clientRequestID(opts.clientRequestID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(opts.nodeConfig.configPath) == "" {
		return fmt.Errorf("--config is required")
	}
	targetConfig := opts.nodeConfig.configPath
	if !isRenderedNodeConfig(targetConfig) {
		return fmt.Errorf("ClusterConfig and bundles are applied with 'katlctl cluster apply --config %s --node %s'; use --plan to preview", targetConfig, opts.nodeConfig.nodeName)
	}
	targetConfig = ""
	target, err := resolveManagementTarget(ctx, managementTargetOptions{
		clusterConfigPath: targetConfig, configPath: opts.workstationConfig, contextName: opts.contextName,
		nodeName: opts.nodeConfig.nodeName, endpoint: opts.endpoint,
	})
	if err != nil {
		return err
	}
	ctx = withManagementTarget(ctx, target)
	if strings.TrimSpace(opts.nodeConfig.nodeName) == "" {
		opts.nodeConfig.nodeName = target.nodeName
	}
	if strings.TrimSpace(opts.candidateGeneration) == "" {
		opts.candidateGeneration = "config-" + strconv.FormatInt(configApplyNow().UnixNano(), 10)
	}
	configYAML, rendered, err := nodeConfigYAML(opts.nodeConfig, opts.mode, stderr)
	if err != nil {
		return err
	}
	if !rendered {
		if strings.TrimSpace(opts.nodeConfig.sourceID) != "" || strings.TrimSpace(opts.nodeConfig.desiredVersion) != "" {
			return fmt.Errorf("--source-id and --desired-version cannot be used with a pre-rendered NodeConfigurationChange")
		}
	}
	conn, err := dialKatlcAgent(ctx, target.endpoint.String())
	if err != nil {
		return err
	}
	defer conn.Close()
	status, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		return fmt.Errorf("read status from %s: %w", target.nodeName, err)
	}
	if err := bindManagementStatus(&target, status); err != nil {
		return err
	}
	result, err := conn.Client.ValidateConfig(ctx, &agentapi.ValidateConfigRequest{
		ApiVersion:                         operation.APIVersion,
		Kind:                               "ValidateConfigRequest",
		ClientRequestId:                    requestID,
		Actor:                              opts.actor,
		ExpectedEnrollmentId:               target.enrollmentID,
		ExpectedInventoryNodeName:          target.nodeName,
		ExpectedMachineId:                  target.machineID,
		ExpectedCurrentGenerationId:        status.GetCurrentGenerationId(),
		ApplyMode:                          opts.mode,
		CandidateGenerationId:              opts.candidateGeneration,
		NodeName:                           opts.nodeConfig.nodeName,
		ConfigYaml:                         string(configYAML),
		DestructiveStorageAcknowledgements: acknowledgements,
		VolumeRebinds:                      rebinds,
	})
	if err != nil {
		return configCompatibilityError(err)
	}
	if !result.Accepted {
		message := strings.Join(append([]string{result.FailureReason}, result.Diagnostics...), "\n")
		if explained := configCompatibilityDiagnostic(message); explained != message {
			result = proto.Clone(result).(*agentapi.ConfigValidationResult)
			result.FailureReason = explained
			if !opts.plan && opts.mode != generation.ApplyModeAuto {
				fmt.Fprintln(stderr, explained)
			}
		}
	}
	for _, warning := range result.GetWarnings() {
		fmt.Fprintf(stderr, "warning: %s: %s\n", opts.nodeConfig.nodeName, warning)
	}
	if opts.plan {
		if opts.output == "text" {
			if !result.Accepted {
				return fmt.Errorf("configuration for %s was rejected: %s", opts.nodeConfig.nodeName, firstNonEmpty(result.FailureReason, strings.Join(result.Diagnostics, "; ")))
			}
			if result.GetNoChanges() {
				fmt.Fprintf(stdout, "%s configuration already matches\n", opts.nodeConfig.nodeName)
				return nil
			}
			fmt.Fprintf(stdout, "%s configuration is valid; apply mode %s\n", opts.nodeConfig.nodeName, result.AcceptedApplyMode)
			for _, diagnostic := range result.Diagnostics {
				fmt.Fprintf(stdout, "- %s\n", diagnostic)
			}
			for _, line := range containerdRuntimeLines(containerdRuntimeReport(result.GetContainerdRuntimes())) {
				fmt.Fprintf(stdout, "- %s\n", line)
			}
			changes := configPlanChanges(result)
			if err := writeConfigPlanChanges(stdout, changes); err != nil {
				return err
			}
			if slices.ContainsFunc(changes, func(c configPlanChange) bool { return c.Step == 2 }) {
				_, err := fmt.Fprintf(stdout, "Step 2 is applied by 'katlctl cluster apply --config CLUSTER_CONFIG --node %s' after the reboot.\n", opts.nodeConfig.nodeName)
				return err
			}
			return nil
		}
		publicResult := proto.Clone(result).(*agentapi.ConfigValidationResult)
		publicResult.RequestDigest = ""
		return writeProtoJSON(stdout, "validation result", publicResult)
	}
	// Explicit modes retain a terminal operation receipt for rejected requests.
	if !result.Accepted && strings.TrimSpace(opts.mode) == generation.ApplyModeAuto {
		return fmt.Errorf("config validation rejected: %s", firstNonEmpty(result.FailureReason, strings.Join(result.Diagnostics, "; ")))
	}
	// A rendered change names no ClusterConfig, which is where the recovery
	// keys of a cluster are kept.
	if names := result.GetEncryptedVolumeCreations(); len(names) > 0 {
		return fmt.Errorf("%s: this change creates encrypted volume %s, whose recovery key katlctl keeps with the cluster's ClusterConfig; apply it with 'katlctl cluster apply --config CLUSTER_CONFIG --node %s'. Nothing was changed", opts.nodeConfig.nodeName, strings.Join(names, ", "), opts.nodeConfig.nodeName)
	}
	if result.Accepted {
		for _, diagnostic := range result.Diagnostics {
			fmt.Fprintf(stderr, "%s: %s\n", opts.nodeConfig.nodeName, diagnostic)
		}
		for _, line := range containerdRuntimeLines(containerdRuntimeReport(result.GetContainerdRuntimes())) {
			fmt.Fprintf(stderr, "%s: %s\n", opts.nodeConfig.nodeName, line)
		}
	}
	requestedMode := strings.TrimSpace(opts.mode)
	req := &agentapi.GenerationApplyRequest{
		ApiVersion:                         operation.APIVersion,
		Kind:                               "GenerationApplyRequest",
		ClientRequestId:                    requestID,
		Actor:                              opts.actor,
		ExpectedEnrollmentId:               target.enrollmentID,
		ExpectedInventoryNodeName:          target.nodeName,
		ExpectedMachineId:                  target.machineID,
		ExpectedCurrentGenerationId:        status.GetCurrentGenerationId(),
		CandidateGenerationId:              opts.candidateGeneration,
		NodeName:                           opts.nodeConfig.nodeName,
		ConfigYaml:                         string(configYAML),
		DestructiveStorageAcknowledgements: acknowledgements,
		VolumeRebinds:                      rebinds,
	}
	var accepted *agentapi.OperationAccepted
	switch requestedMode {
	case generation.ApplyModeLive:
		accepted, err = conn.Client.ApplyGeneration(ctx, req)
	case generation.ApplyModeNextBoot:
		accepted, err = conn.Client.StageGeneration(ctx, req)
	case generation.ApplyModeAuto:
		if result.GetNoChanges() {
			if len(result.Diagnostics) > 0 {
				return fmt.Errorf("%s configuration files match, but runtime state is not current: %s", opts.nodeConfig.nodeName, strings.Join(result.Diagnostics, "; "))
			}
			if opts.output == "json" {
				publicResult := proto.Clone(result).(*agentapi.ConfigValidationResult)
				publicResult.RequestDigest = ""
				return writeProtoJSON(stdout, "validation result", publicResult)
			}
			fmt.Fprintf(stdout, "%s configuration already matches\n", opts.nodeConfig.nodeName)
			return nil
		}
		operationKind, err := configApplyOperationKind(result.AcceptedApplyMode)
		if err != nil {
			return err
		}
		accepted, err = conn.Client.SubmitOperation(ctx, &agentapi.SubmitOperationRequest{
			ApiVersion:                  operation.APIVersion,
			Kind:                        "SubmitOperationRequest",
			ClientRequestId:             requestID,
			OperationKind:               operationKind,
			Actor:                       opts.actor,
			ExpectedEnrollmentId:        target.enrollmentID,
			ExpectedInventoryNodeName:   target.nodeName,
			ExpectedMachineId:           target.machineID,
			ExpectedCurrentGenerationId: status.GetCurrentGenerationId(),
			ConfigApply: &agentapi.ConfigApplyOperationRequest{
				CandidateGenerationId:              opts.candidateGeneration,
				ApplyMode:                          requestedMode,
				NodeName:                           opts.nodeConfig.nodeName,
				ConfigYaml:                         string(configYAML),
				DestructiveStorageAcknowledgements: acknowledgements,
				VolumeRebinds:                      rebinds,
			},
		})
	default:
		return fmt.Errorf("--mode must be %q, %q, or %q", generation.ApplyModeAuto, generation.ApplyModeLive, generation.ApplyModeNextBoot)
	}
	if err != nil {
		return err
	}
	if opts.noWait {
		return writeOperationAccepted(stdout, accepted)
	}
	terminal, err := waitAcceptedOperationStatus(ctx, conn.Client, accepted, opts.waitTimeout, stderr)
	if opts.output == "json" {
		if writeErr := writeMutationOperationStatus(stdout, terminal); writeErr != nil {
			return writeErr
		}
	} else if terminal != nil {
		fmt.Fprintf(stdout, "%s configuration result: %s (phase %s)\n", opts.nodeConfig.nodeName, terminal.GetResult(), terminal.GetPhase())
	}
	if err != nil {
		return err
	}
	return operationResultError(terminal)
}

func normalizeDestructiveStorageAcknowledgements(values []string) ([]string, error) {
	normalized := make([]string, len(values))
	for i, value := range values {
		normalized[i] = strings.TrimSpace(value)
	}
	sort.Strings(normalized)
	if err := disk.ValidateDestructiveVolumeAcknowledgementKeys(normalized); err != nil {
		return nil, fmt.Errorf("--acknowledge-storage-wipe: %w", err)
	}
	return normalized, nil
}

func normalizeVolumeRebinds(values []string) ([]string, error) {
	normalized := make([]string, len(values))
	for i, value := range values {
		normalized[i] = strings.TrimSpace(value)
	}
	sort.Strings(normalized)
	if err := disk.ValidateVolumeRebindKeys(normalized); err != nil {
		return nil, fmt.Errorf("--rebind-volume: %w", err)
	}
	return normalized, nil
}

func isRenderedNodeConfig(path string) bool {
	data, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return false
	}
	var identity struct {
		Kind string `yaml:"kind"`
	}
	return yaml.Unmarshal(data, &identity) == nil && identity.Kind == configapply.NodeConfigurationChangeKind
}

func nodeConfigYAML(opts nodeConfigInputOptions, mode string, stderr io.Writer) ([]byte, bool, error) {
	data, err := os.ReadFile(strings.TrimSpace(opts.configPath))
	if err != nil {
		return nil, false, fmt.Errorf("read --config %s: %w", opts.configPath, err)
	}
	var identity struct {
		Kind string `yaml:"kind"`
	}
	if err := yaml.Unmarshal(data, &identity); err == nil && identity.Kind == configapply.NodeConfigurationChangeKind {
		return data, false, nil
	}
	if strings.TrimSpace(opts.desiredVersion) == "" {
		opts.desiredVersion = strconv.FormatInt(configApplyNow().UnixNano(), 10)
	}
	rendered, err := renderNodeConfig(opts, mode, stderr)
	return rendered, true, err
}

func configApplyOperationKind(acceptedMode string) (string, error) {
	switch strings.TrimSpace(acceptedMode) {
	case generation.ApplyModeLive:
		return "generation-apply", nil
	case generation.ApplyModeNextBoot:
		return "generation-stage", nil
	default:
		return "", fmt.Errorf("config validation accepted unsupported apply mode %q", acceptedMode)
	}
}

type configApplyStatusOptions struct {
	root               string
	endpoint           string
	workstationConfig  string
	contextName        string
	nodeName           string
	generationID       string
	activeGeneration   string
	nextBootGeneration string
	output             string
}

func newConfigApplyStatusCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := configApplyStatusOptions{root: "/", output: "json"}
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Report config apply state",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runConfigApplyStatus(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.root, "root", "/", "runtime root to inspect")
	cmd.Flags().StringVar(&opts.endpoint, "endpoint", "", "katlc agent TCP endpoint host:port")
	cmd.Flags().StringVar(&opts.workstationConfig, "context-file", "", "workstation context file path")
	cmd.Flags().StringVar(&opts.contextName, "context", "", "katlctl context name")
	cmd.Flags().StringVar(&opts.nodeName, "node", "", "node name in the selected context")
	cmd.Flags().StringVar(&opts.generationID, "generation", "", "generation id to query from katlc agent")
	cmd.Flags().StringVar(&opts.activeGeneration, "active-generation", "", "active generation id")
	cmd.Flags().StringVar(&opts.nextBootGeneration, "next-boot-generation", "", "next boot generation id")
	cmd.Flags().StringVar(&opts.output, "output", "json", "output format: json")
	return cmd
}

func runConfigApplyStatus(ctx context.Context, opts configApplyStatusOptions, stdout, stderr io.Writer) error {
	_ = stderr
	if opts.output != "json" {
		return fmt.Errorf("--output = %q, want json", opts.output)
	}
	remote := strings.TrimSpace(opts.endpoint) != "" || strings.TrimSpace(opts.workstationConfig) != "" || strings.TrimSpace(opts.contextName) != "" || strings.TrimSpace(opts.nodeName) != ""
	if remote {
		target, err := resolveManagementTarget(ctx, managementTargetOptions{
			configPath: opts.workstationConfig, contextName: opts.contextName, nodeName: opts.nodeName,
			endpoint: opts.endpoint,
		})
		if err != nil {
			return err
		}
		ctx = withManagementTarget(ctx, target)
		conn, err := dialKatlcAgent(ctx, target.endpoint.String())
		if err != nil {
			return err
		}
		defer conn.Close()
		generationID := strings.TrimSpace(opts.generationID)
		if generationID == "" {
			status, err := conn.Client.GetNodeStatus(ctx, &agentapi.GetNodeStatusRequest{})
			if err != nil {
				return err
			}
			generationID = strings.TrimSpace(status.GetCurrentGenerationId())
			if generationID == "" {
				return fmt.Errorf("node %q did not report a current generation", target.nodeName)
			}
		}
		generation, err := conn.Client.GetGeneration(ctx, &agentapi.GetGenerationRequest{
			GenerationId:       generationID,
			IncludeConfigApply: true,
		})
		if err != nil {
			return err
		}
		return writeProtoJSON(stdout, "generation status", generation)
	}
	report, err := loadConfigApplyReport(opts.root, opts.activeGeneration, opts.nextBootGeneration)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config apply status: %w", err)
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

type configApplyReport struct {
	APIVersion           string                      `json:"apiVersion"`
	Kind                 string                      `json:"kind"`
	ActiveGenerationID   string                      `json:"activeGenerationID,omitempty"`
	NextBootGenerationID string                      `json:"nextBootGenerationID,omitempty"`
	Active               *configApplyGenerationState `json:"active,omitempty"`
	NextBoot             *configApplyGenerationState `json:"nextBoot,omitempty"`
}

type configApplyGenerationState struct {
	GenerationID          string                               `json:"generationID"`
	PreviousGenerationID  string                               `json:"previousGenerationID,omitempty"`
	RequestedApplyMode    string                               `json:"requestedApplyMode,omitempty"`
	AcceptedApplyMode     string                               `json:"acceptedApplyMode,omitempty"`
	ChangedDomains        []string                             `json:"changedDomains,omitempty"`
	Phase                 string                               `json:"phase,omitempty"`
	HealthState           string                               `json:"healthState,omitempty"`
	DomainActions         []generation.ConfigApplyDomainAction `json:"domainActions,omitempty"`
	DiagnosticArtifacts   []generation.DiagnosticArtifact      `json:"diagnosticArtifacts,omitempty"`
	RollbackTarget        string                               `json:"rollbackTargetGenerationID,omitempty"`
	RollbackResult        string                               `json:"rollbackResult,omitempty"`
	KubeadmActionRequired generation.KubeadmActionRequired     `json:"kubeadmActionRequired"`
	FailureReason         string                               `json:"failureReason,omitempty"`
}

func loadConfigApplyReport(root, activeGeneration, nextBootGeneration string) (configApplyReport, error) {
	activeGeneration = strings.TrimSpace(activeGeneration)
	nextBootGeneration = strings.TrimSpace(nextBootGeneration)
	if activeGeneration == "" && nextBootGeneration == "" {
		return configApplyReport{}, fmt.Errorf("--active-generation or --next-boot-generation is required")
	}
	report := configApplyReport{
		APIVersion:           generation.APIVersion,
		Kind:                 "ConfigApplyReport",
		ActiveGenerationID:   activeGeneration,
		NextBootGenerationID: nextBootGeneration,
	}
	if activeGeneration != "" {
		state, err := loadConfigApplyGenerationState(root, activeGeneration)
		if err != nil {
			return configApplyReport{}, fmt.Errorf("active generation %s: %w", activeGeneration, err)
		}
		report.Active = &state
	}
	if nextBootGeneration != "" {
		state, err := loadConfigApplyGenerationState(root, nextBootGeneration)
		if err != nil {
			return configApplyReport{}, fmt.Errorf("next-boot generation %s: %w", nextBootGeneration, err)
		}
		report.NextBoot = &state
	}
	return report, nil
}

func loadConfigApplyGenerationState(root, generationID string) (configApplyGenerationState, error) {
	metadataPath, err := generation.MetadataPath(root, generationID)
	if err != nil {
		return configApplyGenerationState{}, err
	}
	record, err := generation.ReadRecord(metadataPath)
	if err != nil {
		return configApplyGenerationState{}, err
	}
	state := configApplyGenerationState{
		GenerationID: generationID,
		HealthState:  record.HealthState,
	}
	if record.ConfigApply != nil {
		state.PreviousGenerationID = record.ConfigApply.PreviousGeneration
		state.RequestedApplyMode = record.ConfigApply.RequestedApplyMode
		state.AcceptedApplyMode = record.ConfigApply.AcceptedApplyMode
		state.ChangedDomains = slices.Clone(record.ConfigApply.ChangedDomains)
		state.KubeadmActionRequired = redactKubeadm(record.ConfigApply.Kubeadm)
	}
	statusPath, err := generation.ConfigApplyStatusPath(root, generationID)
	if err != nil {
		return configApplyGenerationState{}, err
	}
	status, err := generation.ReadConfigApplyStatus(statusPath)
	if err != nil {
		if os.IsNotExist(err) {
			return state, nil
		}
		return configApplyGenerationState{}, err
	}
	status = redactStatus(status)
	state.PreviousGenerationID = firstNonEmpty(status.PreviousGeneration, state.PreviousGenerationID)
	state.RequestedApplyMode = firstNonEmpty(status.RequestedApplyMode, state.RequestedApplyMode)
	state.AcceptedApplyMode = firstNonEmpty(status.AcceptedApplyMode, state.AcceptedApplyMode)
	if len(status.ChangedDomains) > 0 {
		state.ChangedDomains = slices.Clone(status.ChangedDomains)
	}
	state.Phase = status.Phase
	state.HealthState = firstNonEmpty(status.HealthState, state.HealthState)
	state.DomainActions = slices.Clone(status.DomainActions)
	state.DiagnosticArtifacts = slices.Clone(status.DiagnosticArtifacts)
	if status.Rollback != nil {
		state.RollbackTarget = status.Rollback.TargetGenerationID
		state.RollbackResult = status.Rollback.Result
	}
	state.KubeadmActionRequired = redactKubeadm(status.Kubeadm)
	state.FailureReason = generation.RedactConfigApplyMessage(status.FailureReason)
	return state, nil
}

func redactStatus(status generation.ConfigApplyStatus) generation.ConfigApplyStatus {
	status.FailureReason = generation.RedactConfigApplyMessage(status.FailureReason)
	status.Kubeadm = redactKubeadm(status.Kubeadm)
	for i := range status.DomainActions {
		status.DomainActions[i].Diagnostic = generation.RedactConfigApplyMessage(status.DomainActions[i].Diagnostic)
		for j := range status.DomainActions[i].Effects {
			status.DomainActions[i].Effects[j].Diagnostic = generation.RedactConfigApplyMessage(status.DomainActions[i].Effects[j].Diagnostic)
		}
	}
	for i := range status.DiagnosticArtifacts {
		status.DiagnosticArtifacts[i].Path = generation.RedactConfigApplyMessage(status.DiagnosticArtifacts[i].Path)
	}
	if status.Rollback != nil {
		status.Rollback.Reason = generation.RedactConfigApplyMessage(status.Rollback.Reason)
	}
	return status
}

func redactKubeadm(action generation.KubeadmActionRequired) generation.KubeadmActionRequired {
	action.Reason = generation.RedactConfigApplyMessage(action.Reason)
	return action
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

type clusterBootstrapOptions struct {
	output                                 string
	timeout                                time.Duration
	addresses                              addressOverrides
	configPath                             string
	inventoryPath                          string
	initNode                               string
	joinWorker                             string
	controlPlaneEndpoint                   string
	kubernetesBundle                       string
	kubernetesIdentity                     string
	kubeconfigOut                          string
	overwriteKubeconfig                    bool
	dryRun                                 bool
	bootstrapManifestPaths                 stringList
	bootstrapPreWaitValues                 stringList
	bootstrapWaitValues                    stringList
	bootstrapStableEndpoint                string
	bootstrapStableEndpointBeforeManifests bool
	verbose                                bool
}

func newClusterBootstrapCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	opts := clusterBootstrapOptions{kubeconfigOut: "kubeconfig", output: "text", timeout: 30 * time.Minute}
	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Bootstrap Kubernetes from a ClusterConfig or config bundle",
		Long: `Create Kubernetes on installed KatlOS nodes from the complete ClusterConfig.
Katl initializes the first control plane, joins the remaining nodes, and writes
an operator kubeconfig. Repeating the command resumes the same bootstrap.
Use --init-node to select the first control plane; otherwise Katl selects one.

Use --plan to inspect the bootstrap plan without accepting node operations.
Katl does not install a CNI or your workloads by default. Use --manifest for
optional ordered bootstrap manifests, or install your CNI and GitOps afterwards.
Use node join to add a node to an existing cluster, and cluster apply to change
configuration.

Wait expressions: api-ready, nodes-ready, resource-exists[:namespace]:kind/name,
condition[:namespace]:kind/name:Condition, rollout-status[:namespace]:kind/name,
or pods-ready[:namespace]:selector. --pre-wait runs before manifests and --wait
runs afterwards. These flags can be repeated.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runClusterBootstrap(ctx, opts, stdout, stderr)
		},
	}
	cmd.Flags().StringVar(&opts.inventoryPath, "inventory", "", "path to cluster bootstrap inventory")
	cmd.Flags().StringVar(&opts.configPath, "config", "", "ClusterConfig YAML or Katl config bundle")
	cmd.Flags().Lookup("inventory").Hidden = true
	cmd.Flags().StringVar(&opts.initNode, "init-node", "", "first control-plane node for kubeadm init")
	cmd.Flags().StringVar(&opts.joinWorker, "join-worker", "", "join one fresh worker to an already initialized cluster without rerunning kubeadm init")
	cmd.Flags().StringVar(&opts.controlPlaneEndpoint, "control-plane-endpoint", "", "control-plane endpoint host:port")
	cmd.Flags().StringVar(&opts.kubernetesBundle, "kubernetes-bundle", "", "Kubernetes OCI bundle image reference; an @sha256 manifest pin is optional")
	cmd.Flags().StringVar(&opts.kubernetesIdentity, "identity", "", "operator-held Kubernetes identity created by 'katlctl kubernetes identity create'")
	cmd.Flags().StringVar(&opts.kubeconfigOut, "kubeconfig-out", opts.kubeconfigOut, "operator kubeconfig output path")
	cmd.Flags().BoolVar(&opts.overwriteKubeconfig, "overwrite-kubeconfig", false, "overwrite different existing kubeconfig")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "validate and print the bootstrap plan without running kubeadm")
	cmd.Flags().BoolVar(&opts.dryRun, "plan", false, "validate and print the bootstrap plan without accepting node operations")
	_ = cmd.Flags().MarkHidden("dry-run")
	cmd.MarkFlagsMutuallyExclusive("plan", "dry-run")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "overall bootstrap and readiness timeout")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	for _, name := range []string{"control-plane-endpoint", "join-worker", "kubernetes-bundle"} {
		cmd.Flags().Lookup(name).Hidden = true
	}
	cmd.Flags().Var(&opts.addresses, "node-address", "node address override in node=address form")
	_ = cmd.Flags().MarkHidden("node-address")
	cmd.Flags().Var(&opts.bootstrapManifestPaths, "bootstrap-manifest", "ordered Kubernetes manifest file or bundle to apply after API readiness")
	cmd.Flags().Var(&opts.bootstrapPreWaitValues, "bootstrap-pre-wait", "pre-manifest wait: api-ready, nodes-ready, resource-exists[:namespace]:kind/name, condition[:namespace]:kind/name:Condition, rollout-status[:namespace]:kind/name, or pods-ready[:namespace]:selector")
	cmd.Flags().Var(&opts.bootstrapWaitValues, "bootstrap-wait", "post-bootstrap wait: api-ready, nodes-ready, resource-exists[:namespace]:kind/name, condition[:namespace]:kind/name:Condition, rollout-status[:namespace]:kind/name, or pods-ready[:namespace]:selector")
	cmd.Flags().StringVar(&opts.bootstrapStableEndpoint, "bootstrap-stable-endpoint", "", "stable API endpoint host:port to wait for before writing kubeconfig")
	cmd.Flags().BoolVar(&opts.bootstrapStableEndpointBeforeManifests, "bootstrap-stable-endpoint-before-manifests", false, "wait for stable API endpoint before applying bootstrap manifests")
	cmd.Flags().Var(&opts.bootstrapManifestPaths, "manifest", "Kubernetes manifest file or bundle to apply after API readiness (repeatable)")
	cmd.Flags().Var(&opts.bootstrapPreWaitValues, "pre-wait", "readiness condition before manifests; see command help (repeatable)")
	cmd.Flags().Var(&opts.bootstrapWaitValues, "wait", "readiness condition after manifests; see command help (repeatable)")
	for _, name := range []string{"bootstrap-manifest", "bootstrap-pre-wait", "bootstrap-wait"} {
		_ = cmd.Flags().MarkHidden(name)
	}
	cmd.Flags().BoolVarP(&opts.verbose, "verbose", "v", false, "show operation IDs and recovery details with bootstrap progress")
	return cmd
}

func runClusterBootstrap(ctx context.Context, opts clusterBootstrapOptions, stdout, stderr io.Writer) error {
	if opts.configPath != "" && len(opts.addresses.values) > 0 {
		return fmt.Errorf("--node-address is only supported with advanced inventory input; set management.address and, when distinct, kubernetes.address in ClusterConfig so readiness and bootstrap use the same addresses")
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
	var controlPlaneEndpoint inventory.HostPort
	if strings.TrimSpace(opts.controlPlaneEndpoint) != "" {
		parsed, err := inventory.ParseHostPort(opts.controlPlaneEndpoint)
		if err != nil {
			return fmt.Errorf("--control-plane-endpoint: %w", err)
		}
		controlPlaneEndpoint = parsed
	}
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()
	refreshed, err := refreshConfiguredManagement(ctx, opts.configPath, "", "", stderr)
	if err != nil {
		return err
	}
	ctx = refreshed
	inv, clusterName, err := bootstrapInventory(ctx, opts, stderr)
	if err != nil {
		return err
	}
	ctx, err = managementContextForCluster(ctx, opts.configPath, "", "")
	if err != nil {
		return err
	}
	if strings.TrimSpace(opts.kubernetesBundle) != "" {
		image, err := kubernetesbundle.ParseImageReference(opts.kubernetesBundle)
		if err != nil {
			return fmt.Errorf("--kubernetes-bundle: %w", err)
		}
		inv.KubernetesBundleSource = payloadbundle.Source(image)
		inv.KubernetesBundleRef = image.String()
	}
	if image, err := kubernetesbundle.ParseImageReference(inv.KubernetesBundleRef); err == nil {
		if payloadbundle.ManifestDigest(image) == "" {
			selection, err := kubernetescompat.ResolveImage(ctx, image, kubernetescompat.Request{KubernetesVersion: inv.KubernetesVersion})
			if err != nil {
				return fmt.Errorf("resolve Kubernetes bundle: %w", err)
			}
			inv.KubernetesBundleRef = selection.Bundle
		} else {
			inv.KubernetesBundleRef = image.Name() + "@" + payloadbundle.ManifestDigest(image)
		}
	}
	bootstrap, err := parseUserBootstrap(opts.bootstrapManifestPaths.values, opts.bootstrapPreWaitValues.values, opts.bootstrapWaitValues.values, opts.bootstrapStableEndpoint, opts.bootstrapStableEndpointBeforeManifests)
	if err != nil {
		return err
	}
	request := cluster.Request{
		Inventory:            inv,
		InitNode:             opts.initNode,
		AddressOverrides:     opts.addresses.values,
		ControlPlaneEndpoint: controlPlaneEndpoint,
		KubeconfigOut:        opts.kubeconfigOut,
		OverwriteKubeconfig:  opts.overwriteKubeconfig,
		DryRun:               opts.dryRun,
		Bootstrap:            bootstrap,
		ClusterName:          clusterName,
	}
	if strings.TrimSpace(opts.kubernetesIdentity) != "" {
		bundle, data, err := readKubernetesIdentityFile(opts.kubernetesIdentity)
		if err != nil {
			return err
		}
		if clusterName == "" {
			// --inventory is a hidden VM-test interface. Public config input always
			// supplies the authoritative cluster name for this check.
			clusterName = bundle.ClusterName
			request.ClusterName = clusterName
		} else if bundle.ClusterName != clusterName {
			return fmt.Errorf("Kubernetes identity belongs to cluster %q, but config names cluster %q; select the matching identity", bundle.ClusterName, clusterName)
		}
		info, err := kubernetesidentity.Validate(bundle, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("validate Kubernetes identity: %w", err)
		}
		request.KubernetesIdentity = data
		request.KubernetesIdentityFingerprint = info.Fingerprint
	}
	if strings.TrimSpace(opts.joinWorker) != "" {
		deps := agentBootstrapDependencies(clusterName)
		deps.Progress = bootstrapProgressWriter(stderr, opts.verbose)
		result, err := runAgentWorkerJoin(ctx, request, strings.TrimSpace(opts.joinWorker), deps)
		if outputErr := writeBootstrapResult(stdout, opts.output, result); outputErr != nil && err == nil {
			return outputErr
		}
		return explainKubeconfigExists(err, opts.kubeconfigOut)
	}
	deps := agentBootstrapDependencies(clusterName)
	deps.Progress = bootstrapProgressWriter(stderr, opts.verbose)
	result, err := runAgentBootstrap(ctx, request, deps)
	if outputErr := writeBootstrapResult(stdout, opts.output, result); outputErr != nil && err == nil {
		return outputErr
	}
	return explainKubeconfigExists(err, opts.kubeconfigOut)
}

// explainKubeconfigExists names the flag that replaces the existing kubeconfig.
// Bootstrap resumes from the failed kubeconfig phase when it is rerun.
func explainKubeconfigExists(err error, path string) error {
	if !errors.Is(err, kubeconfig.ErrExists) {
		return err
	}
	return fmt.Errorf("%w at %s; rerun the same command with --overwrite-kubeconfig to replace it, or set --kubeconfig-out to another path", err, path)
}

func writeBootstrapResult(stdout io.Writer, format string, result cluster.Result) error {
	if format == "json" {
		return writeJSON(stdout, struct {
			Plan       bool            `json:"plan"`
			InitNode   string          `json:"initNode,omitempty"`
			Phases     []cluster.Phase `json:"phases"`
			Kubeconfig string          `json:"kubeconfig,omitempty"`
			NextAction string          `json:"nextAction,omitempty"`
		}{result.DryRun, result.Plan.InitNode, result.Phases, result.Kubeconfig.Path, result.NextStep})
	}
	printBootstrapResult(stdout, result)
	if result.Kubeconfig.Path != "" {
		_, err := fmt.Fprintln(stdout, "Katl does not install a CNI or workloads by default; install your CNI and GitOps if you have not supplied bootstrap manifests.")
		return err
	}
	return nil
}

func bootstrapProgressWriter(stderr io.Writer, verbose bool) func(cluster.AgentBootstrapProgress) {
	last := ""
	return func(progress cluster.AgentBootstrapProgress) {
		if !verbose {
			message := firstNonEmpty(progress.Node, "Bootstrap") + ": " + progress.Phase
			if progress.Terminal {
				message += " (" + fallbackText(progress.Result, "completed") + ")"
			}
			if message != last {
				fmt.Fprintln(stderr, message)
				last = message
			}
			if progress.Terminal && progress.Result != "succeeded" && progress.NextAction != "" {
				fmt.Fprintln(stderr, "Next: "+progress.NextAction)
			}
			return
		}
		fmt.Fprint(stderr, "katlctl cluster bootstrap")
		if progress.Node != "" {
			fmt.Fprintf(stderr, " node=%s", progress.Node)
		}
		if progress.Kind != "" {
			fmt.Fprintf(stderr, " operation=%s", progress.Kind)
		}
		fmt.Fprintf(stderr, " phase=%s", progress.Phase)
		if progress.Terminal {
			fmt.Fprintf(stderr, " result=%s", fallbackText(progress.Result, "completed"))
		}
		if verbose && progress.OperationID != "" {
			fmt.Fprintf(stderr, " operation-id=%s", progress.OperationID)
		}
		if verbose && progress.NextAction != "" {
			fmt.Fprintf(stderr, " next=%q", progress.NextAction)
		}
		fmt.Fprintln(stderr)
	}
}

func fallbackText(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func bootstrapInventory(ctx context.Context, opts clusterBootstrapOptions, stderr io.Writer) (inventory.Inventory, string, error) {
	configPath := strings.TrimSpace(opts.configPath)
	inventoryPath := strings.TrimSpace(opts.inventoryPath)
	inputs := 0
	for _, value := range []string{configPath, inventoryPath} {
		if value != "" {
			inputs++
		}
	}
	if inputs != 1 {
		if inputs == 0 {
			return inventory.Inventory{}, "", fmt.Errorf("--config is required; use --config ./cluster.yaml")
		}
		return inventory.Inventory{}, "", fmt.Errorf("exactly one of --config or --inventory is required")
	}
	if inventoryPath != "" {
		inv, err := loadInventory(inventoryPath)
		return inv, "", err
	}
	if strings.TrimSpace(opts.controlPlaneEndpoint) != "" {
		return inventory.Inventory{}, "", fmt.Errorf("--control-plane-endpoint conflicts with the endpoint embedded in the cluster config")
	}
	config, err := loadNodeConfiguration(ctx, configPath, configbundle.PlanningInputs{KubernetesBundle: opts.kubernetesBundle}, nil)
	if err != nil {
		return inventory.Inventory{}, "", err
	}
	if !config.Source && strings.TrimSpace(opts.kubernetesBundle) != "" {
		return inventory.Inventory{}, "", fmt.Errorf("--kubernetes-bundle conflicts with the selection embedded in the compiled config bundle")
	}
	inv := config.Inventory
	clusterName := config.ClusterName
	if inv.ControlPlaneEndpointDerived {
		fmt.Fprintf(stderr, "warning: control-plane endpoint %s is derived from the control plane's address; set spec.controlPlaneEndpoint to a stable VIP or DNS name before bootstrap, because changing the endpoint afterwards is not supported\n", inv.ControlPlaneEndpoint)
	}
	for index := range inv.Nodes {
		enrolled, ok := enrolledTarget(ctx, "", "", clusterName, inv.Nodes[index].Name)
		if !ok {
			return inventory.Inventory{}, "", fmt.Errorf("node %q is not enrolled on this workstation; run %s before bootstrap planning", inv.Nodes[index].Name, contextSaveInvocation(configPath))
		}
		inv.Nodes[index].Address = enrolled.endpoint.ManagementAddress()
		inv.Nodes[index].EnrollmentID = enrolled.enrollmentID
		inv.Nodes[index].MachineID = enrolled.machineID
	}
	return inv, clusterName, nil
}

func managementAgentConnector(clusterName string) cluster.TCPAgentConnector {
	return cluster.TCPAgentConnector{CredentialsForNode: func(node inventory.PlannedNode) (managementidentity.ClientCredentials, error) {
		if strings.TrimSpace(clusterName) != "" {
			if target, ok := enrolledTarget(context.Background(), "", "", clusterName, node.Name); ok && target.credentials != nil {
				return *target.credentials, nil
			}
			return managementClientForCluster(clusterName)
		}
		identity, err := managementDialForEndpoint(node.ManagementEndpoint().String())
		if err != nil {
			return managementidentity.ClientCredentials{}, err
		}
		return *identity.credentials, nil
	}}
}

func agentBootstrapDependencies(clusterName ...string) cluster.AgentBootstrapDependencies {
	selectedCluster := ""
	if len(clusterName) > 0 {
		selectedCluster = clusterName[0]
	}
	return cluster.AgentBootstrapDependencies{
		Connector:       managementAgentConnector(selectedCluster),
		Actor:           "katlctl cluster bootstrap",
		BootstrapRunner: cluster.KubectlBootstrapRunner{},
	}
}

type katlcAgentConnection struct {
	Client agentapi.KatlcAgentClient
	Close  func() error
}

var dialKatlcAgentWithTransport = dialKatlcAgentGRPC

type managementDialIdentity struct {
	nodeName    string
	credentials *managementidentity.ClientCredentials
}

type managementDialIdentityKey struct{}

func withManagementDial(ctx context.Context, nodeName string, credentials *managementidentity.ClientCredentials) context.Context {
	if credentials != nil {
		ctx = transport.WithClientCredentials(ctx, *credentials)
	}
	return context.WithValue(ctx, managementDialIdentityKey{}, managementDialIdentity{nodeName: strings.TrimSpace(nodeName), credentials: credentials})
}

func withManagementTarget(ctx context.Context, target managementTarget) context.Context {
	return withManagementDial(ctx, target.nodeName, target.credentials)
}

func dialKatlcAgentTCP(ctx context.Context, endpoint string) (katlcAgentConnection, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return katlcAgentConnection{}, fmt.Errorf("katlc agent endpoint is required")
	}
	identity, ok := ctx.Value(managementDialIdentityKey{}).(managementDialIdentity)
	if !ok || strings.TrimSpace(identity.nodeName) == "" || identity.credentials == nil {
		resolved, err := managementDialForEndpoint(endpoint)
		if err != nil {
			return katlcAgentConnection{}, managementCredentialError{err}
		}
		identity = resolved
	}
	transportCredentials, err := transport.ClientCredentialsForNode(*identity.credentials, identity.nodeName)
	if err != nil {
		return katlcAgentConnection{}, managementCredentialError{fmt.Errorf("management credentials for node %q: %w", identity.nodeName, err)}
	}
	return dialKatlcAgentWithTransport(ctx, identity.nodeName, endpoint, transportCredentials)
}

func dialKatlcAgentGRPC(ctx context.Context, node, endpoint string, creds credentials.TransportCredentials) (katlcAgentConnection, error) {
	options := append(katlcAgentDialOptions(), transport.ManagementDialOptions(ctx, node, endpoint, creds)...)
	conn, err := grpc.DialContext(ctx, endpoint, options...)
	if err != nil {
		return katlcAgentConnection{}, err
	}
	return katlcAgentConnection{
		Client: agentapi.NewKatlcAgentClient(conn),
		Close:  conn.Close,
	}, nil
}

func katlcAgentDialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(agentapi.MaxMessageBytes),
			grpc.MaxCallSendMsgSize(agentapi.MaxMessageBytes),
		),
	}
}

func printBootstrapResult(stdout io.Writer, result cluster.Result) {
	if len(result.Plan.Nodes) > 0 {
		fmt.Fprintf(stdout, "katlctl cluster bootstrap init-node=%s\n", result.Plan.InitNode)
		for _, override := range result.Plan.AddressOverrides {
			fmt.Fprintf(stdout, "katlctl cluster bootstrap address-override node=%s before=%s after=%s\n", override.Node, override.Before, override.Address)
		}
	}
	for _, phase := range result.Phases {
		if phase.Node != "" {
			fmt.Fprintf(stdout, "phase=%s node=%s status=%s\n", phase.Name, phase.Node, phase.Status)
			continue
		}
		fmt.Fprintf(stdout, "phase=%s status=%s\n", phase.Name, phase.Status)
	}
	if result.NextStep != "" {
		fmt.Fprintf(stdout, "next: %s\n", result.NextStep)
	}
}

func loadInventory(path string) (inventory.Inventory, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return inventory.Inventory{}, fmt.Errorf("read inventory: %w", err)
	}
	var doc inventoryDocument
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return inventory.Inventory{}, fmt.Errorf("decode inventory: %w", err)
	}
	if strings.TrimSpace(doc.KubernetesBundle) != "" {
		if _, err := kubernetesbundle.ParseImageReference(doc.KubernetesBundle); err != nil {
			return inventory.Inventory{}, fmt.Errorf("decode inventory kubernetesBundle: %w", err)
		}
	}
	return doc.inventory()
}

type inventoryDocument struct {
	ControlPlaneEndpoint string               `yaml:"controlPlaneEndpoint"`
	KubernetesVersion    string               `yaml:"kubernetesVersion"`
	KubernetesBundle     string               `yaml:"kubernetesBundle"`
	Bootstrap            *inventory.Bootstrap `yaml:"bootstrap"`
	Nodes                []nodeDocument       `yaml:"nodes"`
}

type nodeDocument struct {
	Name              string                `yaml:"name"`
	Address           string                `yaml:"address"`
	KubernetesAddress string                `yaml:"kubernetesAddress"`
	SystemRole        inventory.SystemRole  `yaml:"systemRole"`
	Access            accessDocument        `yaml:"access"`
	KubeadmConfig     kubeadmConfigDocument `yaml:"kubeadmConfig"`
	KubernetesVersion string                `yaml:"kubernetesVersion"`
	EnrollmentID      string                `yaml:"enrollmentID"`
	MachineID         string                `yaml:"machineID"`
}

type accessDocument struct {
	Method        string `yaml:"method"`
	User          string `yaml:"user"`
	CredentialRef string `yaml:"credentialRef"`
}

type kubeadmConfigDocument struct {
	Ref    string                  `yaml:"ref"`
	Path   string                  `yaml:"path"`
	Intent inventory.KubeadmIntent `yaml:"intent"`
}

// inventory parses the document, the boundary for the addresses it carries
// as text. It decodes them as recorded values, so an inventory file that an
// earlier release accepted still loads.
func (d inventoryDocument) inventory() (inventory.Inventory, error) {
	var controlPlaneEndpoint inventory.HostPort
	if strings.TrimSpace(d.ControlPlaneEndpoint) != "" {
		parsed, err := inventory.DecodeHostPort(d.ControlPlaneEndpoint)
		if err != nil {
			return inventory.Inventory{}, fmt.Errorf("decode inventory controlPlaneEndpoint: %w", err)
		}
		controlPlaneEndpoint = parsed
	}
	nodes := make([]inventory.Node, 0, len(d.Nodes))
	for _, node := range d.Nodes {
		address := inventory.DecodeManagementAddress(node.Address)
		kubernetesAddress, err := inventory.ParseKubernetesAddress(node.KubernetesAddress)
		if err != nil {
			return inventory.Inventory{}, fmt.Errorf("decode inventory node %q kubernetesAddress: %w", node.Name, err)
		}
		nodes = append(nodes, inventory.Node{
			Name:              node.Name,
			Address:           address,
			KubernetesAddress: kubernetesAddress,
			SystemRole:        node.SystemRole,
			Access: inventory.Access{
				Method:        node.Access.Method,
				User:          node.Access.User,
				CredentialRef: node.Access.CredentialRef,
			},
			KubeadmConfig: inventory.KubeadmConfig{
				Ref:    node.KubeadmConfig.Ref,
				Path:   node.KubeadmConfig.Path,
				Intent: node.KubeadmConfig.Intent,
			},
			KubernetesVersion: node.KubernetesVersion,
			EnrollmentID:      node.EnrollmentID,
			MachineID:         node.MachineID,
		})
	}
	result := inventory.Inventory{
		ControlPlaneEndpoint: controlPlaneEndpoint,
		KubernetesVersion:    d.KubernetesVersion,
		Bootstrap:            d.Bootstrap,
		Nodes:                nodes,
	}
	if image, err := kubernetesbundle.ParseImageReference(d.KubernetesBundle); err == nil {
		result.KubernetesBundleSource = payloadbundle.Source(image)
		result.KubernetesBundleRef = image.String()
	}
	return result, nil
}

type addressOverrides struct {
	values map[string]inventory.ManagementAddress
}

func (o *addressOverrides) String() string {
	if o == nil || len(o.values) == 0 {
		return ""
	}
	return fmt.Sprint(o.values)
}

func (o *addressOverrides) Set(value string) error {
	name, address, ok := strings.Cut(value, "=")
	if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(address) == "" {
		return fmt.Errorf("--node-address requires node=address")
	}
	parsed, err := inventory.ParseManagementAddress(address)
	if err != nil {
		return fmt.Errorf("--node-address %s: %w", strings.TrimSpace(name), err)
	}
	if o.values == nil {
		o.values = make(map[string]inventory.ManagementAddress)
	}
	o.values[strings.TrimSpace(name)] = parsed
	return nil
}

func (o *addressOverrides) Type() string {
	return "node=address"
}

type stringList struct {
	values []string
}

func (l *stringList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(l.values, ",")
}

func (l *stringList) Set(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("value is required")
	}
	l.values = append(l.values, value)
	return nil
}

func (l *stringList) Type() string {
	return "string"
}

func parseUserBootstrap(manifestPaths, preWaitValues, waitValues []string, stableEndpoint string, stableEndpointBeforeManifests bool) (cluster.UserBootstrap, error) {
	bootstrap := cluster.UserBootstrap{
		StableEndpoint:                strings.TrimSpace(stableEndpoint),
		StableEndpointBeforeManifests: stableEndpointBeforeManifests,
	}
	for _, path := range manifestPaths {
		path = strings.TrimSpace(path)
		if path == "" {
			return cluster.UserBootstrap{}, fmt.Errorf("bootstrap manifest path is required")
		}
		bootstrap.Manifests = append(bootstrap.Manifests, cluster.BootstrapManifest{Path: path})
	}
	for _, value := range preWaitValues {
		wait, err := parseBootstrapWait(value)
		if err != nil {
			return cluster.UserBootstrap{}, err
		}
		bootstrap.PreWaits = append(bootstrap.PreWaits, wait)
	}
	for _, value := range waitValues {
		wait, err := parseBootstrapWait(value)
		if err != nil {
			return cluster.UserBootstrap{}, err
		}
		bootstrap.Waits = append(bootstrap.Waits, wait)
	}
	return bootstrap, nil
}

func parseBootstrapWait(value string) (cluster.BootstrapWait, error) {
	value = strings.TrimSpace(value)
	parts := strings.Split(value, ":")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	switch parts[0] {
	case cluster.BootstrapWaitAPIReady, cluster.BootstrapWaitNodesReady:
		if len(parts) != 1 {
			return cluster.BootstrapWait{}, fmt.Errorf("bootstrap wait %q does not accept arguments", parts[0])
		}
		return cluster.ValidateBootstrapWait(cluster.BootstrapWait{Kind: parts[0]})
	case cluster.BootstrapWaitResourceExists:
		namespace, name, err := parseWaitResource(parts[1:])
		if err != nil {
			return cluster.BootstrapWait{}, fmt.Errorf("bootstrap wait resource-exists: %w", err)
		}
		return cluster.ValidateBootstrapWait(cluster.BootstrapWait{Kind: parts[0], Namespace: namespace, Name: name})
	case cluster.BootstrapWaitRolloutStatus:
		namespace, name, err := parseWaitResource(parts[1:])
		if err != nil {
			return cluster.BootstrapWait{}, fmt.Errorf("bootstrap wait rollout-status: %w", err)
		}
		return cluster.ValidateBootstrapWait(cluster.BootstrapWait{Kind: parts[0], Namespace: namespace, Name: name})
	case cluster.BootstrapWaitPodsReady:
		namespace, selector, err := parseWaitSelector(parts[1:])
		if err != nil {
			return cluster.BootstrapWait{}, fmt.Errorf("bootstrap wait pods-ready: %w", err)
		}
		return cluster.ValidateBootstrapWait(cluster.BootstrapWait{Kind: parts[0], Namespace: namespace, Selector: selector})
	case cluster.BootstrapWaitCondition:
		if len(parts) != 3 && len(parts) != 4 {
			return cluster.BootstrapWait{}, fmt.Errorf("bootstrap wait condition requires condition[:namespace]:kind/name:Condition")
		}
		namespace := ""
		name := parts[1]
		condition := parts[2]
		if len(parts) == 4 {
			namespace = parts[1]
			name = parts[2]
			condition = parts[3]
		}
		if strings.TrimSpace(name) == "" || strings.TrimSpace(condition) == "" {
			return cluster.BootstrapWait{}, fmt.Errorf("bootstrap wait condition requires kind/name and Condition")
		}
		if err := validateWaitResourceTarget(name); err != nil {
			return cluster.BootstrapWait{}, fmt.Errorf("bootstrap wait condition: %w", err)
		}
		return cluster.ValidateBootstrapWait(cluster.BootstrapWait{Kind: parts[0], Namespace: namespace, Name: name, Condition: condition})
	default:
		return cluster.BootstrapWait{}, fmt.Errorf("unsupported bootstrap wait %q", value)
	}
}

func parseWaitSelector(parts []string) (string, string, error) {
	switch len(parts) {
	case 1:
		if strings.TrimSpace(parts[0]) == "" {
			return "", "", fmt.Errorf("selector is required")
		}
		return "", parts[0], nil
	case 2:
		if strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return "", "", fmt.Errorf("namespace and selector are required")
		}
		return parts[0], parts[1], nil
	default:
		return "", "", fmt.Errorf("requires pods-ready[:namespace]:selector")
	}
}

func parseWaitResource(parts []string) (string, string, error) {
	switch len(parts) {
	case 1:
		if strings.TrimSpace(parts[0]) == "" {
			return "", "", fmt.Errorf("kind/name is required")
		}
		if err := validateWaitResourceTarget(parts[0]); err != nil {
			return "", "", err
		}
		return "", parts[0], nil
	case 2:
		if strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return "", "", fmt.Errorf("namespace and kind/name are required")
		}
		if err := validateWaitResourceTarget(parts[1]); err != nil {
			return "", "", err
		}
		return parts[0], parts[1], nil
	default:
		return "", "", fmt.Errorf("requires resource-exists[:namespace]:kind/name")
	}
}

func validateWaitResourceTarget(name string) error {
	kind, resource, ok := strings.Cut(strings.TrimSpace(name), "/")
	if !ok || strings.TrimSpace(kind) == "" || strings.TrimSpace(resource) == "" || strings.Contains(resource, "/") {
		return fmt.Errorf("target must be kind/name")
	}
	return nil
}
