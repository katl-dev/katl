package agent

import (
	"context"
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
	if name != recoverykey.StateVolume {
		return nil, status.Errorf(codes.InvalidArgument, "volume %q is not an encrypted volume of this node", name)
	}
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

	read := s.readStateVolume
	if read == nil {
		read = func() (systemdisk.StateVolume, error) { return systemdisk.MountedStateVolume(s.Root) }
	}
	volume, err := read()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "find the state volume: %v", err)
	}
	if !volume.Encrypted() {
		return nil, status.Error(codes.FailedPrecondition, "the state volume of this node is not encrypted")
	}
	device := volume.Partition.DevicePath()

	result, err := change(disk.Credentials{Commands: s.encryptionCommands}, device)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%s: %v", action, err)
	}
	reply := &agentapi.StorageCredentialsResult{
		Volume:     name,
		LuksUuid:   volume.LUKSUUID,
		TpmUnlocks: result.TPMUnlocks,
		Changed:    result.Changed,
		Diagnostic: result.Diagnostic,
	}
	for _, index := range result.Opens {
		reply.OpeningKeys = append(reply.OpeningKeys, uint32(index))
	}
	run := s.RunVolumeDiscovery
	if run == nil {
		run = runChildProcess
	}
	// The change is done whether or not the credentials can be listed.
	if types, err := credentialTypes(ctx, device, run); err == nil {
		reply.CredentialTypes = types
	}
	return reply, nil
}
