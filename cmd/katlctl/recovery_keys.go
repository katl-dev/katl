package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/recoverykey"
)

// recoveryKeys opens the recovery key file of the cluster that the
// ClusterConfig at path describes, and returns the cluster name and the file's
// path. It alone says where a cluster's keys are kept: beside the management
// identity, or, for a trusted-network cluster that names none, beside the
// ClusterConfig. A config bundle records neither place, so it is refused rather
// than resolved to a second file.
func recoveryKeys(path string) (recoverykey.Store, string, string, error) {
	fail := func(err error) (recoverykey.Store, string, string, error) {
		return recoverykey.Store{}, "", "", err
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return fail(fmt.Errorf("--config is required: it says where the cluster's recovery keys are kept"))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fail(fmt.Errorf("read --config %s: %w", path, err))
	}
	source, err := configbundle.DecodeSource(bytes.NewReader(data))
	if err != nil {
		if _, bundleErr := configbundle.ReadBundle(bytes.NewReader(data), ""); bundleErr == nil {
			return fail(fmt.Errorf("--config %s is a config bundle, which does not say where the cluster keeps its recovery keys; pass the ClusterConfig it was compiled from with --config", path))
		}
		return fail(fmt.Errorf("read --config %s as ClusterConfig YAML: %w", path, err))
	}
	authentication, err := source.ManagementAuthentication()
	if err != nil {
		return fail(err)
	}
	identity, err := managementIdentitySourcePath(path, source)
	if err != nil {
		return fail(err)
	}
	dir := filepath.Dir(identity)
	if authentication == managementidentity.TrustedNetwork && strings.TrimSpace(source.Spec.ManagementIdentity) == "" {
		dir = filepath.Dir(path)
	}
	file := filepath.Join(dir, recoverykey.FileName)
	return recoverykey.Open(file), strings.TrimSpace(source.Metadata.Name), file, nil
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

// newVolumeKey is the recovery key of a volume a node is about to create.
type newVolumeKey struct {
	store  recoverykey.Store
	file   string
	volume recoverykey.Volume
	key    recoverykey.Key
}

// saveVolumeKeys returns a key for each of node's volumes that is to be created
// encrypted. Each is on stable storage before it is returned, so that no node
// can ever hold a volume whose recovery key the workstation does not have. A
// retried command gets the same keys.
func saveVolumeKeys(configPath, node string, names []string, stderr io.Writer) ([]newVolumeKey, error) {
	if len(names) == 0 {
		return nil, nil
	}
	store, cluster, file, err := recoveryKeys(configPath)
	if err != nil {
		return nil, fmt.Errorf("node %s requests encrypted storage: %w", node, err)
	}
	keys := make([]newVolumeKey, 0, len(names))
	for _, name := range names {
		volume := recoverykey.Volume{Cluster: cluster, Node: node, Name: name}
		entry, err := store.Pending(volume)
		if err != nil {
			return nil, fmt.Errorf("save the recovery key of %s on node %s; nothing was sent to the node: %w", name, node, err)
		}
		if _, err := fmt.Fprintf(stderr, "%s: recovery key for %s saved to %s\n%*sBack this file up. Without it, %s cannot be read if the TPM or motherboard is replaced.\n", node, name, file, len(node)+2, "", name); err != nil {
			return nil, err
		}
		keys = append(keys, newVolumeKey{store: store, file: file, volume: volume, key: entry.Key})
	}
	return keys, nil
}

// requestKeys is the form keys are sent to a node in.
func requestKeys(keys []newVolumeKey) map[string]string {
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		out[key.volume.Name] = string(key.key.Secret())
	}
	return out
}

// stageVolumeKeys sends keys to the node that is about to create their volumes
// and returns the reference the apply request names them by, or an empty one
// when there are no keys. The keys travel in this request alone, and no error
// quotes them.
func stageVolumeKeys(ctx context.Context, client agentapi.KatlcAgentClient, request *agentapi.StageRecoveryKeysRequest, keys []newVolumeKey, stderr io.Writer) (string, error) {
	if len(keys) == 0 {
		return "", nil
	}
	node := request.GetExpectedInventoryNodeName()
	if identity, ok := ctx.Value(managementDialIdentityKey{}).(managementDialIdentity); ok && identity.credentials != nil && identity.credentials.Authentication == managementidentity.TrustedNetwork {
		if _, err := fmt.Fprintln(stderr, trustedNetworkKeyWarning); err != nil {
			return "", err
		}
	}
	request.RecoveryKeys = requestKeys(keys)
	staged, err := client.StageRecoveryKeys(ctx, request)
	if err != nil {
		return "", fmt.Errorf("send recovery keys to %s; no volume was changed: %w", node, err)
	}
	if staged.GetReference() == "" {
		return "", fmt.Errorf("send recovery keys to %s: the node returned no reference; no volume was changed", node)
	}
	return staged.GetReference(), nil
}

// appliedVolumes adapts an operation result, which names a created volume only
// after both its recovery key and the TPM opened it.
func appliedVolumes(volumes []*agentapi.EncryptedVolume) []installstatus.EncryptedVolume {
	out := make([]installstatus.EncryptedVolume, 0, len(volumes))
	for _, volume := range volumes {
		out = append(out, installstatus.EncryptedVolume{
			Name: volume.GetName(), LUKSUUID: volume.GetLuksUuid(),
			Proved: []string{installstatus.ProvedRecoveryKey, installstatus.ProvedTPM2},
		})
	}
	return out
}

// recordVolumeKeys records each key the node reports as opening its new volume.
func recordVolumeKeys(keys []newVolumeKey, volumes []installstatus.EncryptedVolume, stderr io.Writer) {
	for _, key := range keys {
		key.record(volumes, stderr)
	}
}

// record marks the key as opening the volume once the node reports that it
// proved so. Without that report the key stays pending, which a later
// credential change resolves.
func (k newVolumeKey) record(volumes []installstatus.EncryptedVolume, stderr io.Writer) {
	index := slices.IndexFunc(volumes, func(volume installstatus.EncryptedVolume) bool {
		return volume.Name == k.volume.Name && slices.Contains(volume.Proved, installstatus.ProvedRecoveryKey)
	})
	if index < 0 {
		return
	}
	entries, err := volumeKeys(k.store, k.volume)
	if err == nil {
		// The volume was made anew, so earlier keys no longer open it.
		err = k.store.Confirm(k.volume, volumes[index].LUKSUUID, []recoverykey.Key{k.key}, keysInState(entries, recoverykey.Active))
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: the recovery key of %s on node %s stays recorded as pending in %s and still opens it: %v\n", k.volume.Name, k.volume.Node, k.file, err)
	}
	if slices.Contains(volumes[index].Proved, installstatus.ProvedTPM2) {
		fmt.Fprintf(stderr, "%s: %s encrypted (LUKS2, TPM2 + recovery key)\n", k.volume.Node, k.volume.Name)
	}
}
