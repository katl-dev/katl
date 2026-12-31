package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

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
the cluster's management identity, or beside the ClusterConfig of a
trusted-network cluster, so changing or printing them needs the ClusterConfig.
A config bundle does not say where they are.`,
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
	keyCommand.Flags().StringVar(&key.target.clusterConfigPath, "config", "", "ClusterConfig YAML; it says where the cluster's recovery keys are kept")
	keyCommand.Flags().StringVar(&key.target.nodeName, "node", "", "node name from --config; optional for one node")
	keyCommand.Flags().StringVar(&key.volume, "volume", key.volume, "state or an encrypted data volume")

	enroll := nodeEncryptionOptions{timeout: encryptionTimeout, volume: recoverykey.StateVolume}
	enrollCommand := nodeEncryptionSubcommand(&enroll, "enroll-tpm [NODE]", "Replace TPM credentials that no longer unlock, and mount locked volumes", "katlctl node encryption enroll-tpm cp-1 --config cluster.yaml", func() error {
		return runEnrollTPM(ctx, enroll, stdout, stderr)
	})

	rotate := nodeEncryptionOptions{timeout: encryptionTimeout, volume: recoverykey.StateVolume}
	rotateCommand := nodeEncryptionSubcommand(&rotate, "rotate-recovery-key [NODE]", "Replace the recovery key of a node's volume", "katlctl node encryption rotate-recovery-key cp-1 --config cluster.yaml", func() error {
		return runRotateRecoveryKey(ctx, rotate, stdout, stderr)
	})
	rotateCommand.Flags().StringVar(&rotate.volume, "volume", rotate.volume, "state or an encrypted data volume")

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
	state := encryptionReport(recoverykey.StateVolume, observed.GetStateEncryption())
	if observed.GetStateEncryption() == nil {
		state.Diagnostic = "the node records no requested state encryption"
	}
	volumes := []volumeEncryptionReport{state}
	for _, volume := range observed.GetVolumes() {
		if encryption := volume.GetEncryption(); encryption != nil {
			volumes = append(volumes, encryptionReport(volume.GetName(), encryption))
		}
	}
	if opts.output == hostOutputJSON {
		return writeJSON(stdout, struct {
			Node    string                   `json:"node"`
			Volumes []volumeEncryptionReport `json:"volumes"`
		}{node, volumes})
	}
	table := newTable(stdout)
	table.row("NODE", "VOLUME", "REQUESTED", "ACTUAL", "STATE", "CREDENTIALS", "LUKS UUID")
	for _, volume := range volumes {
		table.row(node, volume.Volume, cmp.Or(volume.Requested, "-"), cmp.Or(volume.Actual, "-"), cmp.Or(volume.State, "-"), cmp.Or(strings.Join(volume.Credentials, ","), "-"), cmp.Or(volume.LUKSUUID, "-"))
	}
	if err := table.flush(); err != nil {
		return err
	}
	for _, volume := range volumes {
		if volume.Diagnostic == "" {
			continue
		}
		if _, err := fmt.Fprintf(stdout, "%s: %s\n", volume.Volume, volume.Diagnostic); err != nil {
			return err
		}
	}
	return nil
}

type volumeEncryptionReport struct {
	Volume      string   `json:"volume"`
	Requested   string   `json:"requested,omitempty"`
	Actual      string   `json:"actual,omitempty"`
	State       string   `json:"state,omitempty"`
	Credentials []string `json:"credentials,omitempty"`
	LUKSUUID    string   `json:"luksUUID,omitempty"`
	Diagnostic  string   `json:"diagnostic,omitempty"`
}

func encryptionReport(volume string, encryption *agentapi.EncryptionStatus) volumeEncryptionReport {
	return volumeEncryptionReport{
		Volume: volume, Requested: encryption.GetRequestedType(), Actual: encryption.GetActualType(), State: encryption.GetState(),
		Credentials: encryption.GetCredentialTypes(), LUKSUUID: encryption.GetLuksUuid(), Diagnostic: encryption.GetDiagnostic(),
	}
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

// credentialSession is a connection to a node whose encrypted volumes a command
// is about to change.
type credentialSession struct {
	*managementSession
	store    recoverykey.Store
	file     string
	cluster  string
	node     string
	observed *agentapi.NodeStatus
}

const trustedNetworkKeyWarning = "warning: trusted-network mode sends recovery keys unencrypted over the management network"

func openCredentialSession(ctx context.Context, opts nodeEncryptionOptions) (credentialSession, error) {
	var session credentialSession
	store, cluster, file, err := recoveryKeys(opts.target.clusterConfigPath)
	if err != nil {
		return session, err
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
	return credentialSession{
		managementSession: connection, store: store, file: file, observed: observed,
		cluster: cluster, node: connection.target.nodeName,
	}, nil
}

// encrypted names the volumes the node reports as encrypted, state first.
func (s credentialSession) encrypted() []string {
	var names []string
	if s.observed.GetStateEncryption().GetActualType() == "luks2" {
		names = append(names, recoverykey.StateVolume)
	}
	for _, volume := range s.observed.GetVolumes() {
		if volume.GetEncryption().GetActualType() == "luks2" {
			names = append(names, volume.GetName())
		}
	}
	return names
}

// warnUnencryptedKeys says so before a key crosses the network unencrypted.
func (s credentialSession) warnUnencryptedKeys(stderr io.Writer) error {
	if credentials := s.target.credentials; credentials != nil && credentials.Authentication == managementidentity.TrustedNetwork {
		_, err := fmt.Fprintln(stderr, trustedNetworkKeyWarning)
		return err
	}
	return nil
}

func (s credentialSession) volume(name string) recoverykey.Volume {
	return recoverykey.Volume{Cluster: s.cluster, Node: s.node, Name: name}
}

func (s credentialSession) request(volume string, keys []recoverykey.Key) *agentapi.VolumeRecoveryKeys {
	request := &agentapi.VolumeRecoveryKeys{Volume: volume}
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
	session, err := openCredentialSession(ctx, opts)
	if err != nil {
		return err
	}
	defer session.close()
	node := session.node
	volumes := session.encrypted()
	// A volume that should be encrypted and cannot be read is not enrolled.
	var failures []error
	for _, volume := range session.observed.GetVolumes() {
		if encryption := volume.GetEncryption(); encryption.GetRequestedType() == "luks2" && encryption.GetActualType() != "luks2" {
			failures = append(failures, fmt.Errorf("the TPM credential of %s on %s was not checked: %s", volume.GetName(), node, cmp.Or(encryption.GetDiagnostic(), "it is "+encryption.GetState())))
		}
	}
	if len(volumes) == 0 {
		if len(failures) > 0 {
			return errors.Join(failures...)
		}
		return fmt.Errorf("nothing on %s is reported as encrypted; see 'katlctl node encryption status %s'", node, node)
	}
	if err := session.warnUnencryptedKeys(stderr); err != nil {
		return err
	}
	// One volume that cannot be enrolled leaves the others to be.
	for _, volume := range volumes {
		failures = append(failures, enrollVolume(session, volume, stdout))
	}
	return errors.Join(failures...)
}

func enrollVolume(session credentialSession, name string, stdout io.Writer) error {
	node, volume := session.node, session.volume(name)
	entries, err := volumeKeys(session.store, volume)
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
			Volume: session.request(name, keys),
		})
		if err != nil {
			return fmt.Errorf("enroll the TPM for %s on %s: %w; rerun the command to complete it", name, node, credentialChangeError(node, err))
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
		if err := session.store.Confirm(volume, reply.GetLuksUuid(), opening, closed); err != nil {
			return err
		}
	}
	switch {
	case !reply.GetTpmUnlocks():
		return fmt.Errorf("no recovery key saved in %s opens %s on %s, so its TPM credential was not replaced and nothing was removed%s", session.file, name, node, diagnosticSuffix(reply.GetDiagnostic()))
	case reply.GetChanged():
		_, err = fmt.Fprintf(stdout, "Enrolled the TPM for %s on %s. It unlocks without a recovery key from the next boot.\n", name, node)
	default:
		_, err = fmt.Fprintf(stdout, "The TPM already unlocks %s on %s; nothing changed.\n", name, node)
	}
	// With the TPM working, a diagnostic says the volume did not mount.
	if err == nil && reply.GetDiagnostic() != "" {
		err = fmt.Errorf("the TPM unlocks %s on %s, but %s", name, node, reply.GetDiagnostic())
	}
	// Containers keep the directory they were created with, so mounting the
	// volume does not reach those that started while it was locked.
	if err == nil && session.lockedAtStart(name) {
		_, err = fmt.Fprintf(stdout, "%s was locked and is now mounted on %s. Pods that started while it was locked still see the empty directory beneath it; delete them so they are recreated on the volume.\n", name, node)
	}
	return err
}

// lockedAtStart reports whether a data volume was locked, and so unmounted,
// when the command connected.
func (s credentialSession) lockedAtStart(name string) bool {
	return slices.ContainsFunc(s.observed.GetVolumes(), func(volume *agentapi.VolumeStatus) bool {
		return volume.GetName() == name && volume.GetEncryption().GetState() == "locked"
	})
}

func runRotateRecoveryKey(ctx context.Context, opts nodeEncryptionOptions, stdout, stderr io.Writer) error {
	session, err := openCredentialSession(ctx, opts)
	if err != nil {
		return err
	}
	defer session.close()
	node, volume := session.node, session.volume(opts.volume)
	if !slices.Contains(session.encrypted(), volume.Name) {
		return fmt.Errorf("%s on %s is not reported as encrypted; see 'katlctl node encryption status %s'", volume.Name, node, node)
	}
	if err := session.warnUnencryptedKeys(stderr); err != nil {
		return err
	}
	entries, err := volumeKeys(session.store, volume)
	if err != nil {
		return err
	}
	interrupted := len(keysInState(entries, recoverykey.Pending)) > 0

	// The new key is saved before the node can enroll it.
	pending, err := session.store.Pending(volume)
	if err != nil {
		return fmt.Errorf("save the new recovery key: %w", err)
	}
	if interrupted {
		if _, err := fmt.Fprintf(stderr, "Completing the earlier change of %s on %s with the pending key saved in %s; no new key was made.\n", volume.Name, node, session.file); err != nil {
			return err
		}
	}
	unfinished := func(cause error) error {
		return fmt.Errorf("rotate the recovery key of %s on %s: %w; the new key is saved as pending in %s and may already open the volume; 'katlctl node encryption recovery-key %s%s' prints it, and rerunning this command completes the change", volume.Name, node, cause, session.file, node, volumeFlag(volume.Name))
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
			Volume: session.request(volume.Name, keys), NewKey: string(pending.Key.Secret()),
		})
		if err != nil {
			return unfinished(credentialChangeError(node, err))
		}
	}
	if !reply.GetChanged() {
		return unfinished(fmt.Errorf("neither the TPM nor a saved key opens the volume, and nothing was removed%s", diagnosticSuffix(reply.GetDiagnostic())))
	}
	if err := session.store.Confirm(volume, reply.GetLuksUuid(), []recoverykey.Key{pending.Key}, keysInState(entries, recoverykey.Active)); err != nil {
		return unfinished(err)
	}
	_, err = fmt.Fprintf(stdout, "Rotated the recovery key of %s on %s. The new key is saved in %s; earlier keys no longer open the volume.\n", volume.Name, node, session.file)
	return err
}

// volumeFlag selects volume in a command that defaults to state.
func volumeFlag(volume string) string {
	if volume == recoverykey.StateVolume {
		return ""
	}
	return " --volume " + volume
}

func diagnosticSuffix(diagnostic string) string {
	if diagnostic == "" {
		return ""
	}
	return ": " + diagnostic
}
