package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/recoverykey"
)

const (
	// recoveryKeyStageTTL is how long staged keys wait for the apply that
	// names them.
	recoveryKeyStageTTL = 15 * time.Minute
	// recoveryKeyRunDir holds a key while a command reads it, in one directory
	// per operation. It is on tmpfs and emptied when the agent starts.
	recoveryKeyRunDir = "/run/katl/recovery-keys"
)

// recoveryKeyStage holds, in memory only, the recovery keys a client sends
// for the encrypted volumes an apply creates. It keeps one staged set, which
// a later one replaces. An accepted operation takes the set until it ends. A
// restarted agent holds none, so an interrupted apply is not resumed.
type recoveryKeyStage struct {
	mu        sync.Mutex
	reference string
	staged    map[string]recoverykey.Key
	expires   time.Time
	claimed   map[string]map[string]recoverykey.Key
}

func (k *recoveryKeyStage) stage(keys map[string]recoverykey.Key, now time.Time) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	reference := hex.EncodeToString(random[:])

	k.mu.Lock()
	defer k.mu.Unlock()
	k.reference, k.staged, k.expires = reference, maps.Clone(keys), now.Add(recoveryKeyStageTTL)
	time.AfterFunc(recoveryKeyStageTTL, func() { k.drop(reference) })
	return reference, nil
}

func (k *recoveryKeyStage) drop(reference string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.reference == reference {
		k.reference, k.staged = "", nil
	}
}

// claim gives operationID the staged set reference names, which must hold a
// key for every one of volumes.
func (k *recoveryKeyStage) claim(reference, operationID string, volumes []string, now time.Time) error {
	missing := func(cause string) error {
		return fmt.Errorf("the change creates encrypted volumes %s, but %s; run the apply again so katlctl sends their recovery keys", strings.Join(volumes, ", "), cause)
	}
	if reference == "" {
		return missing("the request names no recovery keys")
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	if reference != k.reference || !now.Before(k.expires) {
		return missing("the node no longer holds the recovery keys the request names: they expired, were replaced by another apply or were lost when the agent restarted")
	}
	for _, name := range volumes {
		if _, ok := k.staged[name]; !ok {
			return missing("no recovery key was sent for " + name)
		}
	}
	if k.claimed == nil {
		k.claimed = map[string]map[string]recoverykey.Key{}
	}
	k.claimed[operationID] = k.staged
	k.reference, k.staged = "", nil
	return nil
}

func (k *recoveryKeyStage) operationKeys(operationID string) map[string]recoverykey.Key {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.claimed[operationID]
}

func (k *recoveryKeyStage) release(operationID string) {
	if k == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.claimed, operationID)
}

func (s *Server) StageRecoveryKeys(ctx context.Context, req *agentapi.StageRecoveryKeysRequest) (*agentapi.StagedRecoveryKeys, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if err := s.validateMutationTarget(req.ExpectedEnrollmentId, req.ExpectedInventoryNodeName, req.ExpectedMachineId, req.ExpectedCurrentGenerationId); err != nil {
		return nil, err
	}
	if len(req.RecoveryKeys) == 0 {
		return nil, status.Error(codes.InvalidArgument, "recoveryKeys is required")
	}
	keys := make(map[string]recoverykey.Key, len(req.RecoveryKeys))
	for _, name := range slices.Sorted(maps.Keys(req.RecoveryKeys)) {
		key, err := recoverykey.Parse(req.RecoveryKeys[name])
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "recovery key of volume %q: %v", name, err)
		}
		keys[name] = key
	}
	reference, err := s.recoveryKeys.stage(keys, s.clock())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "stage recovery keys: %v", err)
	}
	return &agentapi.StagedRecoveryKeys{Reference: reference}, nil
}

// removeRecoveryKeyFiles deletes the key files of an agent that stopped while
// a command read them.
func removeRecoveryKeyFiles(root string) error {
	return os.RemoveAll(rootedRuntimePath(root, recoveryKeyRunDir))
}

// volumeKeys is what a volume apply needs to create encrypted volumes: the
// recovery keys its operation claimed and where a key may be written for a
// command to read. The zero value encrypts nothing.
type volumeKeys struct {
	keys map[string]recoverykey.Key
	dir  string
}

func (e *Executor) volumeKeys(operationID string) volumeKeys {
	return volumeKeys{
		keys: e.recoveryKeys.operationKeys(operationID),
		dir:  filepath.Join(rootedRuntimePath(e.Root, recoveryKeyRunDir), operationID),
	}
}

// recordEncryptedVolumes records the volumes the operation created and
// encrypted, which tells the client that their recovery keys are in use.
func (e *Executor) recordEncryptedVolumes(operationID string, creations []string, bindings []generation.VolumeBinding) error {
	if len(creations) == 0 {
		return nil
	}
	byName := volumeBindingsByName(bindings)
	volumes := make([]operation.EncryptedVolume, 0, len(creations))
	for _, name := range creations {
		volumes = append(volumes, operation.EncryptedVolume{Name: name, LUKSUUID: byName[name].FilesystemUUID})
	}
	_, err := e.update(operationID, "volumes-encrypted", "volumes-encrypted", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.EncryptedVolumes = volumes
		record.UpdatedAt = e.clock()
		return record, nil
	})
	return err
}

func encryptedVolumesToProto(volumes []operation.EncryptedVolume) []*agentapi.EncryptedVolume {
	var out []*agentapi.EncryptedVolume
	for _, volume := range volumes {
		out = append(out, &agentapi.EncryptedVolume{Name: volume.Name, LuksUuid: volume.LUKSUUID})
	}
	return out
}
