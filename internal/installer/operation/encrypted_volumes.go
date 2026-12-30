package operation

import (
	"fmt"
	"os"
	"path/filepath"
)

// RecordTypeEncryptedVolumes is the envelope type of the attachment that lists
// the volumes an operation encrypted.
const RecordTypeEncryptedVolumes = "katl.operation.encrypted-volumes"

// EncryptedVolume is a volume an operation encrypted, after both its recovery
// key and the TPM opened it.
type EncryptedVolume struct {
	Name     string `json:"name"`
	LUKSUUID string `json:"luksUUID"`
}

type encryptedVolumesAttachment struct {
	OperationID string            `json:"operationID"`
	Volumes     []EncryptedVolume `json:"volumes"`
}

// WriteEncryptedVolumes records the volumes operationID created and encrypted.
// They go beside the operation's records, not in them: published releases
// decode the records strictly and never open this file.
func (s Store) WriteEncryptedVolumes(operationID string, volumes []EncryptedVolume) error {
	path, err := s.encryptedVolumesPath(operationID)
	if err != nil {
		return err
	}
	data, err := marshalEnvelope(RecordTypeEncryptedVolumes, encryptedVolumesAttachment{OperationID: operationID, Volumes: volumes})
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("write encrypted volumes of operation %s: %w", operationID, err)
	}
	return nil
}

// EncryptedVolumes returns the volumes operationID created and encrypted. The
// attachment is advisory: one that is missing, unreadable or written for
// another operation lists none.
func (s Store) EncryptedVolumes(operationID string) []EncryptedVolume {
	path, err := s.encryptedVolumesPath(operationID)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	attachment, ok, err := decodeEnvelope[encryptedVolumesAttachment](data, RecordTypeEncryptedVolumes)
	if !ok || err != nil || attachment.OperationID != operationID {
		return nil
	}
	return attachment.Volumes
}

func (s Store) encryptedVolumesPath(operationID string) (string, error) {
	dir, err := s.operationDir(operationID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "attachments", "encrypted-volumes.json"), nil
}
