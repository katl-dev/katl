package operation

import (
	"fmt"
	"os"
	"path/filepath"
)

// RecordTypeVolumeProgress is the envelope type of the attachment that records
// what a live apply has done to each volume.
const RecordTypeVolumeProgress = "katl.operation.volume-progress"

// VolumeProgress is what an operation may have done to a volume. It is written
// before the step that does it, so it overstates rather than misses a change.
type VolumeProgress struct {
	Name string `json:"name"`
	// Stopped is a volume whose mount unit the operation stopped and has not
	// started again.
	Stopped bool `json:"stopped,omitempty"`
	// Rewritten is a volume the operation started repartitioning or formatting
	// storage for.
	Rewritten bool `json:"rewritten,omitempty"`
}

type volumeProgressAttachment struct {
	OperationID string           `json:"operationID"`
	Volumes     []VolumeProgress `json:"volumes"`
}

// WriteVolumeProgress replaces the volume progress of operationID. It goes
// beside the operation's records, not in them: published releases decode the
// records strictly and never open this file.
func (s Store) WriteVolumeProgress(operationID string, volumes []VolumeProgress) error {
	path, err := s.volumeProgressPath(operationID)
	if err != nil {
		return err
	}
	data, err := marshalEnvelope(RecordTypeVolumeProgress, volumeProgressAttachment{OperationID: operationID, Volumes: volumes})
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("write volume progress of operation %s: %w", operationID, err)
	}
	return nil
}

// VolumeProgress returns the volume progress of operationID. One that was
// never written lists none.
func (s Store) VolumeProgress(operationID string) ([]VolumeProgress, error) {
	path, err := s.volumeProgressPath(operationID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read volume progress of operation %s: %w", operationID, err)
	}
	attachment, ok, err := decodeEnvelope[volumeProgressAttachment](data, RecordTypeVolumeProgress)
	if err == nil && (!ok || attachment.OperationID != operationID) {
		err = fmt.Errorf("not the volume progress of this operation")
	}
	if err != nil {
		return nil, fmt.Errorf("read volume progress of operation %s: %w", operationID, err)
	}
	return attachment.Volumes, nil
}

func (s Store) volumeProgressPath(operationID string) (string, error) {
	dir, err := s.operationDir(operationID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "attachments", "volume-progress.json"), nil
}
