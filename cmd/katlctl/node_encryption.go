package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/recoverykey"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Changing a credential derives keys, which takes seconds each.
const encryptionTimeout = 5 * time.Minute

type nodeEncryptionOptions struct {
	target  managementTargetOptions
	timeout time.Duration
	volume  string
	output  string
}

func newNodeEncryptionCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	command := &cobra.Command{
		Use:   "encryption",
		Short: "Inspect and change how a node's encrypted storage is unlocked",
		Long: `Inspect and change how a node's encrypted storage is unlocked.

A node unlocks with its TPM. A recovery key, typed at the console, unlocks it
when the TPM cannot. katlctl keeps recovery keys in recovery-keys.yaml beside
the cluster's management identity, so changing or printing them needs the
ClusterConfig.`,
	}

	status := nodeEncryptionOptions{timeout: defaultManagementTimeout, output: hostOutputText}
	statusCommand := nodeEncryptionSubcommand(&status, "status [NODE]", "Show whether storage is encrypted and what can unlock it", "katlctl node encryption status cp-1 --config cluster.yaml", func() error {
		return runEncryptionStatus(ctx, status, stdout)
	})
	addOutputFlag(statusCommand, &status.output, status.output, "text", "json")

	key := nodeEncryptionOptions{volume: recoverykey.StateVolume}
	keyCommand := &cobra.Command{
		Use:     "recovery-key [NODE]",
		Short:   "Print the saved recovery keys of a node's volume",
		Example: "katlctl node encryption recovery-key cp-1 --config cluster.yaml",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if err := selectHostNode(command, &key.target.nodeName, args); err != nil {
				return err
			}
			return runRecoveryKey(key, stdout)
		},
	}
	keyCommand.Flags().StringVar(&key.target.clusterConfigPath, "config", "", "ClusterConfig YAML or compiled Katl config bundle")
	keyCommand.Flags().StringVar(&key.target.nodeName, "node", "", "node name from --config; optional for one node")
	keyCommand.Flags().StringVar(&key.volume, "volume", key.volume, "encrypted volume")

	enroll := nodeEncryptionOptions{timeout: encryptionTimeout, volume: recoverykey.StateVolume}
	enrollCommand := nodeEncryptionSubcommand(&enroll, "enroll-tpm [NODE]", "Replace a TPM credential that no longer unlocks", "katlctl node encryption enroll-tpm cp-1 --config cluster.yaml", func() error {
		return runEnrollTPM(ctx, enroll, stdout, stderr)
	})

	rotate := nodeEncryptionOptions{timeout: encryptionTimeout, volume: recoverykey.StateVolume}
	rotateCommand := nodeEncryptionSubcommand(&rotate, "rotate-recovery-key [NODE]", "Replace the recovery key of a node's volume", "katlctl node encryption rotate-recovery-key cp-1 --config cluster.yaml", func() error {
		return runRotateRecoveryKey(ctx, rotate, stdout, stderr)
	})
	rotateCommand.Flags().StringVar(&rotate.volume, "volume", rotate.volume, "encrypted volume")

	command.AddCommand(statusCommand, keyCommand, enrollCommand, rotateCommand)
	return command
}

func nodeEncryptionSubcommand(opts *nodeEncryptionOptions, use, short, example string, run func() error) *cobra.Command {
	command := &cobra.Command{
		Use:     use,
		Short:   short,
		Example: example,
		Args:    cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if err := selectHostNode(command, &opts.target.nodeName, args); err != nil {
				return err
			}
			return run()
		},
	}
	addManagementTargetFlags(command, &opts.target)
	command.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "management request timeout")
	return command
}

func runEncryptionStatus(ctx context.Context, opts nodeEncryptionOptions, stdout io.Writer) error {
	if err := validateHostOutput(opts.output); err != nil {
		return err
	}
	session, err := openManagementSession(ctx, opts.target, opts.timeout)
	if err != nil {
		return err
	}
	defer session.close()
	node := hostTargetName(session.target)
	observed, err := session.client.GetNodeStatus(session.ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		return fmt.Errorf("read status from %s: %w", node, err)
	}
	encryption := observed.GetStateEncryption()
	report := struct {
		Node        string   `json:"node"`
		Volume      string   `json:"volume"`
		Requested   string   `json:"requested,omitempty"`
		Actual      string   `json:"actual,omitempty"`
		State       string   `json:"state,omitempty"`
		Credentials []string `json:"credentials,omitempty"`
		LUKSUUID    string   `json:"luksUUID,omitempty"`
		Diagnostic  string   `json:"diagnostic,omitempty"`
	}{
		Node: node, Volume: recoverykey.StateVolume,
		Requested: encryption.GetRequestedType(), Actual: encryption.GetActualType(), State: encryption.GetState(),
		Credentials: encryption.GetCredentialTypes(), LUKSUUID: encryption.GetLuksUuid(), Diagnostic: encryption.GetDiagnostic(),
	}
	if encryption == nil {
		report.Diagnostic = "the node records no requested state encryption"
	}
	if opts.output == hostOutputJSON {
		return writeJSON(stdout, report)
	}
	table := newTable(stdout)
	table.row("NODE", "VOLUME", "REQUESTED", "ACTUAL", "STATE", "CREDENTIALS", "LUKS UUID")
	table.row(report.Node, report.Volume, cmp.Or(report.Requested, "-"), cmp.Or(report.Actual, "-"), cmp.Or(report.State, "-"), cmp.Or(strings.Join(report.Credentials, ","), "-"), cmp.Or(report.LUKSUUID, "-"))
	if err := table.flush(); err != nil {
		return err
	}
	if report.Diagnostic != "" {
		_, err = fmt.Fprintf(stdout, "%s\n", report.Diagnostic)
	}
	return err
}

// recoveryKeys opens the recovery key file of the cluster that the
// configuration at path describes, which is kept beside its management
// identity.
func recoveryKeys(path string) (recoverykey.Store, string, string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return recoverykey.Store{}, "", "", fmt.Errorf("--config is required: it says where the cluster's recovery keys are kept")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return recoverykey.Store{}, "", "", fmt.Errorf("read --config %s: %w", path, err)
	}
	var cluster, identity string
	if source, sourceErr := configbundle.DecodeSource(bytes.NewReader(data)); sourceErr == nil {
		cluster = strings.TrimSpace(source.Metadata.Name)
		identity, err = managementIdentitySourcePath(path, source)
	} else {
		bundle, bundleErr := configbundle.ReadBundle(bytes.NewReader(data), "")
		if bundleErr != nil {
			return recoverykey.Store{}, "", "", fmt.Errorf("read --config %s as ClusterConfig YAML or Katl config bundle: YAML: %v; bundle: %w", path, sourceErr, bundleErr)
		}
		cluster = strings.TrimSpace(bundle.Manifest.ClusterName)
		identity, err = managementIdentityPath(cluster)
	}
	if err != nil {
		return recoverykey.Store{}, "", "", err
	}
	file := filepath.Join(filepath.Dir(identity), recoverykey.FileName)
	return recoverykey.Open(file), cluster, file, nil
}

// volumeKeys returns the saved keys of volume, oldest first.
func volumeKeys(store recoverykey.Store, volume recoverykey.Volume) ([]recoverykey.Entry, error) {
	entries, err := store.Entries()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(entries, func(entry recoverykey.Entry) bool { return entry.Volume != volume }), nil
}

func keysInState(entries []recoverykey.Entry, states ...recoverykey.State) []recoverykey.Key {
	var keys []recoverykey.Key
	for _, entry := range entries {
		if slices.Contains(states, entry.State) {
			keys = append(keys, entry.Key)
		}
	}
	return keys
}

func runRecoveryKey(opts nodeEncryptionOptions, stdout io.Writer) error {
	store, cluster, file, err := recoveryKeys(opts.target.clusterConfigPath)
	if err != nil {
		return err
	}
	node := strings.TrimSpace(opts.target.nodeName)
	if node == "" {
		inventory, err := readManagementInventory(opts.target.clusterConfigPath)
		if err != nil {
			return err
		}
		if len(inventory.Nodes) != 1 {
			return fmt.Errorf("select a node with NODE or --node")
		}
		node = inventory.Nodes[0].Name
	}
	entries, err := volumeKeys(store, recoverykey.Volume{Cluster: cluster, Node: node, Name: opts.volume})
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fmt.Errorf("no recovery key of volume %q of node %q is saved in %s", opts.volume, node, file)
	}
	// A superseded key opens only a drive removed earlier, so it comes last.
	slices.SortStableFunc(entries, func(a, b recoverykey.Entry) int {
		rank := func(entry recoverykey.Entry) int {
			if entry.State == recoverykey.Superseded {
				return 1
			}
			return 0
		}
		return cmp.Or(cmp.Compare(rank(a), rank(b)), b.CreatedAt.Compare(a.CreatedAt))
	})
	table := newTable(stdout)
	table.row("STATE", "CREATED", "LUKS UUID", "RECOVERY KEY")
	for _, entry := range entries {
		table.row(string(entry.State), entry.CreatedAt.UTC().Format(time.RFC3339), cmp.Or(entry.LUKSUUID, "-"), string(entry.Key.Secret()))
	}
	if err := table.flush(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "Try each active and pending key at the console. Saved in %s.\n", file)
	return err
}

// credentialSession is a connection to a node whose encrypted volume a command
// is about to change.
type credentialSession struct {
	*managementSession
	store    recoverykey.Store
	file     string
	volume   recoverykey.Volume
	observed *agentapi.NodeStatus
}

func openCredentialSession(ctx context.Context, opts nodeEncryptionOptions, stderr io.Writer) (credentialSession, error) {
	var session credentialSession
	store, cluster, file, err := recoveryKeys(opts.target.clusterConfigPath)
	if err != nil {
		return session, err
	}
	if opts.volume != recoverykey.StateVolume {
		return session, fmt.Errorf("--volume %q: only the %q volume can be encrypted", opts.volume, recoverykey.StateVolume)
	}
	connection, err := openManagementSession(ctx, opts.target, opts.timeout)
	if err != nil {
		return session, err
	}
	node := hostTargetName(connection.target)
	observed, err := connection.client.GetNodeStatus(connection.ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		connection.close()
		return session, fmt.Errorf("read status from %s: %w", node, err)
	}
	if err := bindManagementStatus(&connection.target, observed); err != nil {
		connection.close()
		return session, err
	}
	if observed.GetStateEncryption().GetActualType() != "luks2" {
		connection.close()
		return session, fmt.Errorf("state on %s is not reported as encrypted; see 'katlctl node encryption status %s'", node, node)
	}
	if credentials := connection.target.credentials; credentials != nil && credentials.Authentication == managementidentity.TrustedNetwork {
		if _, err := fmt.Fprintln(stderr, "warning: trusted-network mode sends recovery keys unencrypted over the management network"); err != nil {
			connection.close()
			return session, err
		}
	}
	return credentialSession{
		managementSession: connection, store: store, file: file, observed: observed,
		volume: recoverykey.Volume{Cluster: cluster, Node: connection.target.nodeName, Name: opts.volume},
	}, nil
}

func (s credentialSession) request(keys []recoverykey.Key) *agentapi.VolumeRecoveryKeys {
	request := &agentapi.VolumeRecoveryKeys{Volume: s.volume.Name}
	for _, key := range keys {
		request.Keys = append(request.Keys, string(key.Secret()))
	}
	return request
}

func credentialChangeError(node string, err error) error {
	if status.Code(err) == codes.Unimplemented {
		return fmt.Errorf("the KatlOS release on %s cannot change encryption credentials; upgrade it with 'katlctl node upgrade'", node)
	}
	return err
}

func runEnrollTPM(ctx context.Context, opts nodeEncryptionOptions, stdout, stderr io.Writer) error {
	session, err := openCredentialSession(ctx, opts, stderr)
	if err != nil {
		return err
	}
	defer session.close()
	node := session.volume.Node
	entries, err := volumeKeys(session.store, session.volume)
	if err != nil {
		return err
	}

	var sent, opening []recoverykey.Key
	var reply *agentapi.StorageCredentialsResult
	// A superseded key is sent only when no other one opens the volume.
	for round, keys := range [][]recoverykey.Key{
		keysInState(entries, recoverykey.Active, recoverykey.Pending),
		keysInState(entries, recoverykey.Superseded),
	} {
		if round > 0 && (reply.GetTpmUnlocks() || len(keys) == 0) {
			break
		}
		reply, err = session.client.EnrollStorageTPM(session.ctx, &agentapi.EnrollStorageTPMRequest{
			ExpectedEnrollmentId: session.observed.GetEnrollmentId(), ExpectedInventoryNodeName: session.observed.GetInventoryNodeName(),
			ExpectedMachineId: session.observed.GetMachineId(), ExpectedCurrentGenerationId: session.observed.GetCurrentGenerationId(),
			Volume: session.request(keys),
		})
		if err != nil {
			return fmt.Errorf("enroll the TPM on %s: %w; rerun the command to complete it", node, credentialChangeError(node, err))
		}
		for _, index := range reply.GetOpeningKeys() {
			if int(index) >= len(keys) {
				return fmt.Errorf("node %s reported a key that was not sent", node)
			}
			opening = append(opening, keys[index])
		}
		sent = append(sent, keys...)
	}
	if len(opening) > 0 {
		closed := slices.DeleteFunc(slices.Clone(sent), func(key recoverykey.Key) bool { return slices.ContainsFunc(opening, key.Equal) })
		if err := session.store.Confirm(session.volume, reply.GetLuksUuid(), opening, closed); err != nil {
			return err
		}
	}
	switch {
	case !reply.GetTpmUnlocks():
		return fmt.Errorf("no recovery key saved in %s opens %s on %s, so its TPM credential was not replaced and nothing was removed%s", session.file, session.volume.Name, node, diagnosticSuffix(reply.GetDiagnostic()))
	case reply.GetChanged():
		_, err = fmt.Fprintf(stdout, "Enrolled the TPM for %s on %s. It unlocks without a recovery key from the next boot.\n", session.volume.Name, node)
	default:
		_, err = fmt.Fprintf(stdout, "The TPM already unlocks %s on %s; nothing changed.\n", session.volume.Name, node)
	}
	return err
}

func runRotateRecoveryKey(ctx context.Context, opts nodeEncryptionOptions, stdout, stderr io.Writer) error {
	session, err := openCredentialSession(ctx, opts, stderr)
	if err != nil {
		return err
	}
	defer session.close()
	node := session.volume.Node
	entries, err := volumeKeys(session.store, session.volume)
	if err != nil {
		return err
	}
	interrupted := len(keysInState(entries, recoverykey.Pending)) > 0

	// The new key is saved before the node can enroll it.
	pending, err := session.store.Pending(session.volume)
	if err != nil {
		return fmt.Errorf("save the new recovery key: %w", err)
	}
	if interrupted {
		if _, err := fmt.Fprintf(stderr, "Completing the earlier change of %s on %s with the pending key saved in %s; no new key was made.\n", session.volume.Name, node, session.file); err != nil {
			return err
		}
	}
	unfinished := func(cause error) error {
		return fmt.Errorf("rotate the recovery key of %s on %s: %w; the new key is saved as pending in %s and may already open the volume; 'katlctl node encryption recovery-key %s' prints it, and rerunning this command completes the change", session.volume.Name, node, cause, session.file, node)
	}

	var reply *agentapi.StorageCredentialsResult
	for round, keys := range [][]recoverykey.Key{
		keysInState(entries, recoverykey.Active),
		keysInState(entries, recoverykey.Superseded),
	} {
		if round > 0 && (reply.GetChanged() || len(keys) == 0) {
			break
		}
		reply, err = session.client.RotateRecoveryKey(session.ctx, &agentapi.RotateRecoveryKeyRequest{
			ExpectedEnrollmentId: session.observed.GetEnrollmentId(), ExpectedInventoryNodeName: session.observed.GetInventoryNodeName(),
			ExpectedMachineId: session.observed.GetMachineId(), ExpectedCurrentGenerationId: session.observed.GetCurrentGenerationId(),
			Volume: session.request(keys), NewKey: string(pending.Key.Secret()),
		})
		if err != nil {
			return unfinished(credentialChangeError(node, err))
		}
	}
	if !reply.GetChanged() {
		return unfinished(fmt.Errorf("neither the TPM nor a saved key opens the volume, and nothing was removed%s", diagnosticSuffix(reply.GetDiagnostic())))
	}
	if err := session.store.Confirm(session.volume, reply.GetLuksUuid(), []recoverykey.Key{pending.Key}, keysInState(entries, recoverykey.Active)); err != nil {
		return unfinished(err)
	}
	_, err = fmt.Fprintf(stdout, "Rotated the recovery key of %s on %s. The new key is saved in %s; earlier keys no longer open the volume.\n", session.volume.Name, node, session.file)
	return err
}

func diagnosticSuffix(diagnostic string) string {
	if diagnostic == "" {
		return ""
	}
	return ": " + diagnostic
}
