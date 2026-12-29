package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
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

// installKey is the recovery key one install encrypts a node's state with.
type installKey struct {
	store  recoverykey.Store
	file   string
	volume recoverykey.Volume
	key    recoverykey.Key
}

// saveInstallKey returns the key to install node with. It is on stable storage
// before it is returned, so that no node can ever hold a volume whose recovery
// key the workstation does not have. A retried install gets the same key.
func saveInstallKey(configPath, node string, stderr io.Writer) (installKey, error) {
	store, cluster, file, err := recoveryKeys(configPath)
	if err != nil {
		return installKey{}, fmt.Errorf("node %s requests encrypted state: %w", node, err)
	}
	volume := recoverykey.Volume{Cluster: cluster, Node: node, Name: recoverykey.StateVolume}
	entry, err := store.Pending(volume)
	if err != nil {
		return installKey{}, fmt.Errorf("save the recovery key of node %s; nothing was sent to the node: %w", node, err)
	}
	if _, err := fmt.Fprintf(stderr, "%s: recovery key for state saved to %s\n%*sBack this file up. Without it, state cannot be read if the TPM or motherboard is replaced.\n", node, file, len(node)+2, ""); err != nil {
		return installKey{}, err
	}
	return installKey{store: store, file: file, volume: volume, key: entry.Key}, nil
}

// record marks the key as opening the node's state once the installer reports
// that it proved so. Without that report the key stays pending, which a later
// credential change resolves.
func (k installKey) record(volumes []installstatus.EncryptedVolume, stderr io.Writer) {
	index := slices.IndexFunc(volumes, func(volume installstatus.EncryptedVolume) bool {
		return volume.Name == k.volume.Name && slices.Contains(volume.Proved, installstatus.ProvedRecoveryKey)
	})
	if index < 0 {
		return
	}
	entries, err := volumeKeys(k.store, k.volume)
	if err == nil {
		// The install made the volume anew, so earlier keys no longer open it.
		err = k.store.Confirm(k.volume, volumes[index].LUKSUUID, []recoverykey.Key{k.key}, keysInState(entries, recoverykey.Active))
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: the recovery key of node %s stays recorded as pending in %s and still opens its state: %v\n", k.volume.Node, k.file, err)
	}
	if slices.Contains(volumes[index].Proved, installstatus.ProvedTPM2) {
		fmt.Fprintf(stderr, "%s: state encrypted (LUKS2, TPM2 + recovery key)\n", k.volume.Node)
	}
}
