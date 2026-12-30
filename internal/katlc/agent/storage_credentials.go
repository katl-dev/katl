package agent

import (
	"context"
	"errors"
	"strings"

	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/recoverykey"
	"github.com/katl-dev/katl/internal/systemdisk"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// storageTarget is the node identity and volume a credential request names.
type storageTarget interface {
	GetExpectedEnrollmentId() string
	GetExpectedInventoryNodeName() string
	GetExpectedMachineId() string
	GetExpectedCurrentGenerationId() string
	GetVolume() *agentapi.VolumeRecoveryKeys
}

// EnrollStorageTPM makes the TPM open an encrypted volume again.
func (s *Server) EnrollStorageTPM(ctx context.Context, req *agentapi.EnrollStorageTPMRequest) (*agentapi.StorageCredentialsResult, error) {
	keys, err := parseRecoveryKeys(req.GetVolume().GetKeys())
	if err != nil {
		return nil, err
	}
	return s.changeCredentials(ctx, req, "enrolling the TPM", func(credentials disk.Credentials, device string) (disk.CredentialChange, error) {
		return credentials.EnrollTPM(ctx, device, keys)
	})
}

// RotateRecoveryKey replaces the recovery key of an encrypted volume.
func (s *Server) RotateRecoveryKey(ctx context.Context, req *agentapi.RotateRecoveryKeyRequest) (*agentapi.StorageCredentialsResult, error) {
	keys, err := parseRecoveryKeys(req.GetVolume().GetKeys())
	if err != nil {
		return nil, err
	}
	newKey, err := recoverykey.Parse(req.GetNewKey())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "new key: %v", err)
	}
	return s.changeCredentials(ctx, req, "rotating the recovery key", func(credentials disk.Credentials, device string) (disk.CredentialChange, error) {
		return credentials.RotateRecoveryKey(ctx, device, newKey, keys)
	})
}

// parseRecoveryKeys refuses a malformed key before anything reads or changes
// the volume.
func parseRecoveryKeys(values []string) ([]recoverykey.Key, error) {
	keys := make([]recoverykey.Key, 0, len(values))
	for _, value := range values {
		key, err := recoverykey.Parse(value)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// changeCredentials runs change on the named volume under the host
// configuration lock. It writes no operation record.
func (s *Server) changeCredentials(ctx context.Context, req storageTarget, action string, change func(disk.Credentials, string) (disk.CredentialChange, error)) (*agentapi.StorageCredentialsResult, error) {
	name := req.GetVolume().GetVolume()
	if err := s.awaitBootHealth(ctx); err != nil {
		return nil, err
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	lock, err := s.Store.AcquireMutationLock()
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	defer lock.Close()
	if err := s.validateMutationTarget(req.GetExpectedEnrollmentId(), req.GetExpectedInventoryNodeName(), req.GetExpectedMachineId(), req.GetExpectedCurrentGenerationId()); err != nil {
		return nil, err
	}
	active, err := s.activeOperationIDs()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read operation locks: %v", err)
	}
	if len(active) > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "operation %s is active; wait for it before %s", strings.Join(active, ", "), action)
	}
	if s.BootMover != nil {
		if err := s.BootMover.RefuseDuringTrial(action); err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}

	run := s.RunVolumeDiscovery
	if run == nil {
		run = runChildProcess
	}
	device, luksUUID, err := s.credentialDevice(ctx, name, req.GetExpectedCurrentGenerationId(), run)
	if err != nil {
		return nil, err
	}

	// A change that fails partway can also leave the TPM able or unable to
	// open state.
	if name == recoverykey.StateVolume {
		defer s.stateTPM.forget()
	}
	result, err := change(disk.Credentials{Commands: s.encryptionCommands, KeyDir: rootedRuntimePath(s.Root, recoveryKeyRunDir)}, device)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%s: %v", action, err)
	}
	reply := &agentapi.StorageCredentialsResult{
		Volume:     name,
		LuksUuid:   luksUUID,
		TpmUnlocks: result.TPMUnlocks,
		Changed:    result.Changed,
		Diagnostic: result.Diagnostic,
	}
	for _, index := range result.Opens {
		reply.OpeningKeys = append(reply.OpeningKeys, uint32(index))
	}
	// State is mounted on a running node; a data volume may have stayed locked.
	if name != recoverykey.StateVolume && result.TPMUnlocks {
		if err := startVolume(ctx, name, run); err != nil {
			reply.Diagnostic = err.Error()
		}
	}
	// The change is done whether or not the credentials can be listed.
	if types, err := credentialTypes(ctx, device, run); err == nil {
		reply.CredentialTypes = types
	}
	return reply, nil
}

// credentialDevice returns the encrypted partition of the volume a credential
// request names, and its LUKS UUID.
func (s *Server) credentialDevice(ctx context.Context, name, generationID string, run ToolRunner) (string, string, error) {
	if name == recoverykey.StateVolume {
		read := s.readStateVolume
		if read == nil {
			read = func() (systemdisk.StateVolume, error) { return systemdisk.MountedStateVolume(s.Root) }
		}
		volume, err := read()
		if err != nil {
			return "", "", status.Errorf(codes.Internal, "find the state volume: %v", err)
		}
		if !volume.Encrypted() {
			return "", "", status.Error(codes.FailedPrecondition, "the state volume of this node is not encrypted")
		}
		return volume.Partition.DevicePath(), volume.LUKSUUID, nil
	}
	partition, err := encryptedVolume(ctx, s.volumeDevices, run, s.Root, generationID, name)
	switch {
	case errors.Is(err, errNotEncryptedVolume):
		return "", "", status.Errorf(codes.InvalidArgument, "volume %q is %v", name, err)
	case err != nil:
		return "", "", status.Errorf(codes.FailedPrecondition, "find volume %q: %v", name, err)
	}
	return partition.Path, partition.FilesystemUUID, nil
}
