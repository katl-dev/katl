package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

type StateStore interface {
	SaveStatus(context.Context, installstatus.Record) error
	// SaveEncryptedVolumes replaces the volumes the attempt has encrypted.
	// None removes them.
	SaveEncryptedVolumes(context.Context, []installstatus.EncryptedVolume) error
	// SaveWarnings replaces the conditions the operator should act on that do
	// not stop the install. None removes them.
	SaveWarnings(context.Context, []string) error
	// SaveContainerdRuntimes replaces the effective configuration of the
	// handlers that the selected extensions define. None removes it.
	SaveContainerdRuntimes(context.Context, []configapply.RuntimeField) error
	SaveDiskBinding(context.Context, DiskBinding) error
	// LoadDiskBinding returns an error wrapping os.ErrNotExist while no
	// attempt has changed a disk.
	LoadDiskBinding(context.Context) (DiskBinding, error)
}

// DiskBinding is the disk and request an installer boot committed to when it
// first changed a disk. It is stored apart from the status record, which each
// attempt and the handoff service rewrite, so every later attempt in the boot
// stays bound to it. The state directory is on /run, so the next installer
// boot starts unbound; a successful install ends the boot with a reboot.
type DiskBinding struct {
	RequestDigest string                 `json:"requestDigest"`
	TargetDisk    discovery.DiskIdentity `json:"targetDisk"`
	// Volumes holds, by name, each volume that an attempt which changed a disk
	// set out to erase or format, whether or not it reached that volume. It
	// only gains entries.
	Volumes map[string]disk.VolumeTarget `json:"volumes,omitempty"`
}

type FileStateStore struct {
	dir string
	now func() time.Time
}

func NewFileStateStore(dir string) *FileStateStore {
	return &FileStateStore{
		dir: dir,
		now: time.Now,
	}
}

func (s *FileStateStore) SaveStatus(ctx context.Context, record installstatus.Record) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = s.now().UTC()
	}
	if err := installstatus.WriteFile(s.statusPath(), record); err != nil {
		return err
	}
	return nil
}

func (s *FileStateStore) LoadStatus(ctx context.Context) (installstatus.Record, error) {
	select {
	case <-ctx.Done():
		return installstatus.Record{}, ctx.Err()
	default:
	}

	record, err := installstatus.ReadFile(s.statusPath())
	if err != nil {
		return installstatus.Record{}, err
	}
	return record, nil
}

// SaveEncryptedVolumes keeps the list apart from the status record, whose
// shape published releases decode strictly.
func (s *FileStateStore) SaveEncryptedVolumes(ctx context.Context, volumes []installstatus.EncryptedVolume) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	if len(volumes) == 0 {
		if err := os.Remove(s.encryptedVolumesPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove encrypted volumes: %w", err)
		}
		return nil
	}
	data, err := json.MarshalIndent(volumes, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal encrypted volumes: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err := persistedrecord.WriteFileAtomic(s.encryptedVolumesPath(), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write encrypted volumes: %w", err)
	}
	return nil
}

// LoadEncryptedVolumes returns an error wrapping os.ErrNotExist while the
// attempt has encrypted no volume.
func (s *FileStateStore) LoadEncryptedVolumes(ctx context.Context) ([]installstatus.EncryptedVolume, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	data, err := os.ReadFile(s.encryptedVolumesPath())
	if err != nil {
		return nil, fmt.Errorf("read encrypted volumes: %w", err)
	}
	var volumes []installstatus.EncryptedVolume
	if err := json.Unmarshal(data, &volumes); err != nil {
		return nil, fmt.Errorf("decode encrypted volumes: %w", err)
	}
	return volumes, nil
}

// SaveWarnings keeps the list apart from the status record, whose shape
// published releases decode strictly.
func (s *FileStateStore) SaveWarnings(ctx context.Context, warnings []string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	if len(warnings) == 0 {
		if err := os.Remove(s.warningsPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove install warnings: %w", err)
		}
		return nil
	}
	data, err := json.MarshalIndent(warnings, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal install warnings: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err := persistedrecord.WriteFileAtomic(s.warningsPath(), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write install warnings: %w", err)
	}
	return nil
}

// LoadWarnings returns an error wrapping os.ErrNotExist while the attempt has
// no warning.
func (s *FileStateStore) LoadWarnings(ctx context.Context) ([]string, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	data, err := os.ReadFile(s.warningsPath())
	if err != nil {
		return nil, fmt.Errorf("read install warnings: %w", err)
	}
	var warnings []string
	if err := json.Unmarshal(data, &warnings); err != nil {
		return nil, fmt.Errorf("decode install warnings: %w", err)
	}
	return warnings, nil
}

// SaveContainerdRuntimes keeps the list apart from the status record, as
// SaveWarnings does.
func (s *FileStateStore) SaveContainerdRuntimes(ctx context.Context, fields []configapply.RuntimeField) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(fields) == 0 {
		if err := os.Remove(s.containerdRuntimesPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove install containerd handlers: %w", err)
		}
		return nil
	}
	data, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal install containerd handlers: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err := persistedrecord.WriteFileAtomic(s.containerdRuntimesPath(), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write install containerd handlers: %w", err)
	}
	return nil
}

// LoadContainerdRuntimes returns an error wrapping os.ErrNotExist while the
// attempt reports no handler.
func (s *FileStateStore) LoadContainerdRuntimes(ctx context.Context) ([]configapply.RuntimeField, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.containerdRuntimesPath())
	if err != nil {
		return nil, fmt.Errorf("read install containerd handlers: %w", err)
	}
	var fields []configapply.RuntimeField
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, fmt.Errorf("decode install containerd handlers: %w", err)
	}
	return fields, nil
}

func (s *FileStateStore) containerdRuntimesPath() string {
	return filepath.Join(s.dir, "containerd-runtimes.json")
}

func (s *FileStateStore) SaveDiskBinding(ctx context.Context, binding DiskBinding) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	data, err := json.MarshalIndent(binding, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal disk binding: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err := persistedrecord.WriteFileAtomic(s.bindingPath(), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write disk binding: %w", err)
	}
	return nil
}

func (s *FileStateStore) LoadDiskBinding(ctx context.Context) (DiskBinding, error) {
	select {
	case <-ctx.Done():
		return DiskBinding{}, ctx.Err()
	default:
	}

	data, err := os.ReadFile(s.bindingPath())
	if err != nil {
		return DiskBinding{}, fmt.Errorf("read disk binding: %w", err)
	}
	var binding DiskBinding
	if err := json.Unmarshal(data, &binding); err != nil {
		return DiskBinding{}, fmt.Errorf("decode disk binding: %w", err)
	}
	return binding, nil
}

func (s *FileStateStore) encryptedVolumesPath() string {
	return filepath.Join(s.dir, "encrypted-volumes.json")
}

func (s *FileStateStore) warningsPath() string {
	return filepath.Join(s.dir, "warnings.json")
}

func (s *FileStateStore) bindingPath() string {
	return filepath.Join(s.dir, "disk-binding.json")
}

func (s *FileStateStore) statusPath() string {
	return filepath.Join(s.dir, "status.json")
}

type MemoryStateStore struct {
	Statuses []installstatus.Record
	Binding  *DiskBinding
	// EncryptedVolumes is what the last save replaced them with.
	EncryptedVolumes []installstatus.EncryptedVolume
	// Warnings is what the last save replaced them with.
	Warnings []string
	// ContainerdRuntimes is what the last save replaced them with.
	ContainerdRuntimes []configapply.RuntimeField
}

func (s *MemoryStateStore) SaveStatus(ctx context.Context, record installstatus.Record) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	s.Statuses = append(s.Statuses, record)
	return nil
}

func (s *MemoryStateStore) LoadStatus(context.Context) (installstatus.Record, error) {
	if len(s.Statuses) == 0 {
		return installstatus.Record{}, os.ErrNotExist
	}

	return s.Statuses[len(s.Statuses)-1], nil
}

func (s *MemoryStateStore) SaveEncryptedVolumes(_ context.Context, volumes []installstatus.EncryptedVolume) error {
	s.EncryptedVolumes = slices.Clone(volumes)
	return nil
}

func (s *MemoryStateStore) SaveContainerdRuntimes(_ context.Context, fields []configapply.RuntimeField) error {
	s.ContainerdRuntimes = slices.Clone(fields)
	return nil
}

func (s *MemoryStateStore) SaveWarnings(_ context.Context, warnings []string) error {
	s.Warnings = slices.Clone(warnings)
	return nil
}

func (s *MemoryStateStore) SaveDiskBinding(_ context.Context, binding DiskBinding) error {
	s.Binding = &binding
	return nil
}

func (s *MemoryStateStore) LoadDiskBinding(context.Context) (DiskBinding, error) {
	if s.Binding == nil {
		return DiskBinding{}, os.ErrNotExist
	}
	return *s.Binding, nil
}
