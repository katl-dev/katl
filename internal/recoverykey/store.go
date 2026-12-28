package recoverykey

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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

// State records what a node has proved about a key, not what katlctl asked for.
type State string

const (
	// Pending may open the volume: it is saved and may have been sent to a node.
	Pending State = "pending"
	// Active opens the volume: a node reported that it did.
	Active State = "active"
	// Superseded does not open the node's current volume. A drive removed
	// earlier may still need it.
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

// Store is a recovery key file. It never deletes or replaces a saved key, only
// the state and LUKS UUID recorded with it. The file may be SOPS encrypted, and
// then stays encrypted for the same recipients when written.
type Store struct {
	path string
}

// Open returns the store at path. The file is created by the first Pending.
func Open(path string) Store { return Store{path: path} }

// Entries returns every saved key, oldest first. A missing file has none.
func (s Store) Entries() ([]Entry, error) {
	entries, _, _, err := s.read()
	return entries, err
}

// Pending returns the key to send to a node for a new volume. It is on stable
// storage when Pending returns. Until Confirm records that it opens the volume,
// every call returns the same key, so a retried request cannot leave a volume
// with a key that was replaced.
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

// Confirm records one node report about volume, whose LUKS UUID is luksUUID, in
// one write. Every key in opens becomes active with that UUID. An active key in
// gone, which the node showed not to open the volume, becomes superseded. A
// pending key in gone stays pending, because a request carrying it may still
// arrive. Keys in neither list are unchanged, and repeating a report changes
// nothing.
func (s Store) Confirm(volume Volume, luksUUID string, opens, gone []Key) error {
	if luksUUID == "" {
		return fmt.Errorf("LUKS UUID is required to confirm a recovery key")
	}
	if len(opens) == 0 {
		return fmt.Errorf("a key that opens volume %q of node %q is required", volume.Name, volume.Node)
	}
	for _, key := range gone {
		if slices.ContainsFunc(opens, key.Equal) {
			return fmt.Errorf("a recovery key for volume %q of node %q cannot both open it and not", volume.Name, volume.Node)
		}
	}
	return s.update(func(entries []Entry) ([]Entry, error) {
		for _, key := range slices.Concat(opens, gone) {
			if !slices.ContainsFunc(entries, func(entry Entry) bool { return entry.Volume == volume && entry.Key.Equal(key) }) {
				return nil, fmt.Errorf("recovery key for volume %q of node %q is not saved in %s", volume.Name, volume.Node, s.path)
			}
		}
		changed := false
		for i, entry := range entries {
			if entry.Volume != volume {
				continue
			}
			switch {
			case slices.ContainsFunc(opens, entry.Key.Equal):
				entry.State, entry.LUKSUUID = Active, luksUUID
			case entry.State == Active && slices.ContainsFunc(gone, entry.Key.Equal):
				entry.State = Superseded
			}
			changed = changed || entry != entries[i]
			entries[i] = entry
		}
		if !changed {
			return nil, nil
		}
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

	entries, encrypted, exists, err := s.read()
	if err != nil {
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
	current, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	ciphertext, err := secretfile.Encrypt(filepath.Dir(path), path, plaintext)
	if err != nil {
		return nil, fmt.Errorf("encrypt recovery key file %s with SOPS: %w; add a .sops.yaml creation rule that matches it, or decrypt the file", path, err)
	}
	// Creation rules decide the recipients of a new encryption, which must not
	// add or remove a reader of the existing file.
	same, err := secretfile.SameRecipients(current, ciphertext)
	if err != nil {
		return nil, fmt.Errorf("compare the SOPS recipients of %s: %w", path, err)
	}
	if !same {
		return nil, fmt.Errorf("the .sops.yaml creation rule for %s would change who can decrypt it; if the rule is right, run 'sops updatekeys %s', otherwise make the rule list the file's recipients", path, path)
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

// read returns the saved entries and whether the file is encrypted and exists.
// Only the file's own absence makes it missing: a failure to run sops can also
// report os.ErrNotExist.
func (s Store) read() (entries []Entry, encrypted, exists bool, err error) {
	if _, err := os.Stat(s.path); errors.Is(err, os.ErrNotExist) {
		return nil, false, false, nil
	}
	data, encrypted, err := secretfile.Read(fileKind, s.path)
	if err != nil {
		return nil, false, true, err
	}
	entries, err = parse(data)
	if err != nil {
		return nil, false, true, fmt.Errorf("%s %s: %w", fileKind, s.path, err)
	}
	return entries, encrypted, true, nil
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

	pending := map[Volume]bool{}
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
		case Pending:
			if pending[volume] {
				return nil, fmt.Errorf("keys[%d]: volume %q of node %q has two pending keys", i, volume.Name, volume.Node)
			}
			pending[volume] = true
		case Active, Superseded:
		default:
			return nil, fmt.Errorf("keys[%d]: state must be pending, active or superseded", i)
		}
		entries = append(entries, Entry{Volume: volume, Key: key, LUKSUUID: saved.LUKSUUID, CreatedAt: saved.CreatedAt, State: saved.State})
	}
	return entries, nil
}
