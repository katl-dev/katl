package recoverykey

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/secretfile"
	"gopkg.in/yaml.v3"
)

// FileName is the recovery key file kept beside a cluster's management identity.
const FileName = "recovery-keys.yaml"

const (
	apiVersion = "katl.dev/v1alpha1"
	kind       = "RecoveryKeys"
	fileKind   = "recovery key file"
)

// State says which of a volume's saved keys unlocks it.
type State string

const (
	// Pending is saved and may have been sent to a node, but no volume is known
	// to use it yet.
	Pending State = "pending"
	// Active unlocks the volume.
	Active State = "active"
	// Superseded was replaced. A drive removed earlier may still need it.
	Superseded State = "superseded"
)

// Volume names an encrypted volume of one node.
type Volume struct {
	Cluster string
	Node    string
	Name    string
}

// Entry is one saved recovery key.
type Entry struct {
	Volume    Volume
	Key       Key
	LUKSUUID  string
	CreatedAt time.Time
	State     State
}

// Store is a recovery key file. It never removes or changes a saved key. The
// file may be SOPS encrypted, and then stays encrypted when written.
type Store struct {
	path string
}

// Open returns the store at path. The file is created by the first Pending.
func Open(path string) Store { return Store{path: path} }

// Entries returns every saved key, oldest first. A missing file has none.
func (s Store) Entries() ([]Entry, error) {
	entries, _, err := s.read()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

// Pending returns the key to send to a node for a new volume. It is on stable
// storage when Pending returns. Until Activate, every call returns the same key,
// so a retried request cannot leave a volume with a key that was replaced.
func (s Store) Pending(volume Volume) (Entry, error) {
	if volume.Cluster == "" || volume.Node == "" || volume.Name == "" {
		return Entry{}, fmt.Errorf("recovery key cluster, node and volume are required")
	}
	var pending Entry
	err := s.update(func(entries []Entry) ([]Entry, error) {
		for _, entry := range entries {
			if entry.Volume == volume && entry.State == Pending {
				pending = entry
				return nil, nil
			}
		}
		key, err := newKey()
		if err != nil {
			return nil, err
		}
		pending = Entry{Volume: volume, Key: key, CreatedAt: time.Now().UTC(), State: Pending}
		return append(entries, pending), nil
	})
	if err != nil {
		return Entry{}, err
	}
	return pending, nil
}

// Activate records that key now unlocks volume, whose LUKS UUID is luksUUID,
// and supersedes the key that did before. Repeating it changes nothing.
func (s Store) Activate(volume Volume, key Key, luksUUID string) error {
	if luksUUID == "" {
		return fmt.Errorf("LUKS UUID is required to activate a recovery key")
	}
	return s.update(func(entries []Entry) ([]Entry, error) {
		index := -1
		for i, entry := range entries {
			if entry.Volume == volume && entry.Key.Equal(key) {
				index = i
			}
		}
		if index < 0 {
			return nil, fmt.Errorf("recovery key for volume %q of node %q is not saved in %s", volume.Name, volume.Node, s.path)
		}
		switch entry := entries[index]; {
		case entry.State == Active && entry.LUKSUUID == luksUUID:
			return nil, nil
		case entry.State != Pending:
			return nil, fmt.Errorf("recovery key for volume %q of node %q is %s, not pending", volume.Name, volume.Node, entry.State)
		}
		for i := range entries {
			if entries[i].Volume == volume && entries[i].State == Active {
				entries[i].State = Superseded
			}
		}
		entries[index].State = Active
		entries[index].LUKSUUID = luksUUID
		return entries, nil
	})
}

// update applies change to the saved entries and durably writes what it
// returns. A nil result leaves the file as it is.
func (s Store) update(change func([]Entry) ([]Entry, error)) error {
	path, err := filepath.Abs(s.path)
	if err != nil {
		return err
	}
	// Write the file a symbolic link names, not the link, and lock beside it.
	switch resolved, err := filepath.EvalSymlinks(path); {
	case err == nil:
		path = resolved
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("resolve recovery key file %s: %w", s.path, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create recovery key directory: %w", err)
	}

	// Concurrent katlctl runs would each write the file without the other's new
	// key. The directory is locked because the file itself is replaced.
	lock, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("lock recovery key directory: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock recovery key directory: %w", err)
	}

	entries, encrypted, err := s.read()
	exists := !errors.Is(err, os.ErrNotExist)
	if err != nil && exists {
		return err
	}
	changed, err := change(entries)
	if err != nil {
		return err
	}
	if changed == nil {
		// An interrupted earlier write may have left the file only in cache.
		return persistedrecord.SyncFile(path)
	}
	data, err := marshal(changed)
	if err != nil {
		return err
	}

	if !exists {
		if err := secretfile.Create(path, data); err != nil {
			return fmt.Errorf("save recovery key file %s: %w", path, err)
		}
		return nil
	}
	if encrypted {
		// The creation rules and filename are those of the path the operator
		// uses, which is where sops last encrypted it.
		if data, err = encrypt(s.path, data, changed); err != nil {
			return err
		}
	}
	if err := secretfile.Replace(path, data); err != nil {
		return fmt.Errorf("save recovery key file %s: %w", s.path, err)
	}
	return nil
}

// encrypt returns SOPS ciphertext of plaintext after proving that it shows no
// key and that this workstation can decrypt it again. Creation rules that fail
// either would lose or expose a key, so the file is then left as it was.
func encrypt(path string, plaintext []byte, entries []Entry) ([]byte, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	ciphertext, err := secretfile.Encrypt(filepath.Dir(path), path, plaintext)
	if err != nil {
		return nil, fmt.Errorf("encrypt recovery key file %s with SOPS: %w; add a .sops.yaml creation rule that matches it, or decrypt the file", path, err)
	}
	for _, entry := range entries {
		if bytes.Contains(ciphertext, entry.Key.Secret()) {
			return nil, fmt.Errorf("SOPS creation rules leave a recovery key in %s unencrypted", path)
		}
	}

	candidate, err := os.CreateTemp(filepath.Dir(path), ".recovery-keys-*.tmp")
	if err != nil {
		return nil, err
	}
	defer os.Remove(candidate.Name())
	_, writeErr := candidate.Write(ciphertext)
	if err := errors.Join(writeErr, candidate.Close()); err != nil {
		return nil, err
	}
	decrypted, err := secretfile.Decrypt(candidate.Name())
	if err != nil {
		return nil, fmt.Errorf("decrypt the new %s with SOPS: %w; the .sops.yaml creation rule must include a key this workstation holds", path, err)
	}
	loaded, err := parse(decrypted)
	if err != nil || len(loaded) != len(entries) {
		return nil, fmt.Errorf("SOPS changed the content of %s", path)
	}
	for i, entry := range entries {
		if loaded[i].Volume != entry.Volume || !loaded[i].Key.Equal(entry.Key) || loaded[i].State != entry.State || loaded[i].LUKSUUID != entry.LUKSUUID {
			return nil, fmt.Errorf("SOPS changed the content of %s", path)
		}
	}
	return ciphertext, nil
}

func (s Store) read() ([]Entry, bool, error) {
	data, encrypted, err := secretfile.Read(fileKind, s.path)
	if err != nil {
		return nil, false, err
	}
	entries, err := parse(data)
	if err != nil {
		return nil, false, fmt.Errorf("%s %s: %w", fileKind, s.path, err)
	}
	return entries, encrypted, nil
}

type document struct {
	APIVersion string          `yaml:"apiVersion"`
	Kind       string          `yaml:"kind"`
	Keys       []documentEntry `yaml:"keys"`
}

type documentEntry struct {
	Cluster   string    `yaml:"cluster"`
	Node      string    `yaml:"node"`
	Volume    string    `yaml:"volume"`
	Key       string    `yaml:"key"`
	LUKSUUID  string    `yaml:"luksUUID,omitempty"`
	CreatedAt time.Time `yaml:"createdAt"`
	State     State     `yaml:"state"`
}

func marshal(entries []Entry) ([]byte, error) {
	file := document{APIVersion: apiVersion, Kind: kind}
	for _, entry := range entries {
		file.Keys = append(file.Keys, documentEntry{
			Cluster: entry.Volume.Cluster, Node: entry.Volume.Node, Volume: entry.Volume.Name,
			Key: string(entry.Key.Secret()), LUKSUUID: entry.LUKSUUID,
			CreatedAt: entry.CreatedAt, State: entry.State,
		})
	}
	data, err := yaml.Marshal(file)
	if err != nil {
		return nil, fmt.Errorf("encode recovery key file: %w", err)
	}
	return data, nil
}

// parse reports no decoder detail, because it can quote a key.
func parse(data []byte) ([]Entry, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var file document
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("not a valid RecoveryKeys document")
	}
	if err := decoder.Decode(&document{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("must hold exactly one YAML document")
	}
	if file.APIVersion != apiVersion || file.Kind != kind {
		return nil, fmt.Errorf("apiVersion must be %q and kind %q", apiVersion, kind)
	}

	type slot struct {
		volume Volume
		state  State
	}
	seen := map[slot]bool{}
	entries := make([]Entry, 0, len(file.Keys))
	for i, saved := range file.Keys {
		key, err := Parse(saved.Key)
		if err != nil {
			return nil, fmt.Errorf("keys[%d]: %w", i, err)
		}
		volume := Volume{Cluster: saved.Cluster, Node: saved.Node, Name: saved.Volume}
		if volume.Cluster == "" || volume.Node == "" || volume.Name == "" {
			return nil, fmt.Errorf("keys[%d]: cluster, node and volume are required", i)
		}
		switch saved.State {
		case Pending, Active:
			if seen[slot{volume, saved.State}] {
				return nil, fmt.Errorf("keys[%d]: volume %q of node %q has two %s keys", i, volume.Name, volume.Node, saved.State)
			}
			seen[slot{volume, saved.State}] = true
		case Superseded:
		default:
			return nil, fmt.Errorf("keys[%d]: state must be pending, active or superseded", i)
		}
		entries = append(entries, Entry{Volume: volume, Key: key, LUKSUUID: saved.LUKSUUID, CreatedAt: saved.CreatedAt, State: saved.State})
	}
	return entries, nil
}
