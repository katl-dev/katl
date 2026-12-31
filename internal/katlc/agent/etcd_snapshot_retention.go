package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

const (
	upgradeSnapshotDirectory = "/var/lib/katl/etcd-snapshots"
	// The etcd container can open files only inside its data directory, so a
	// snapshot is saved here and then moved. Earlier releases also kept their
	// snapshots here, or directly in the data directory under
	// legacyUpgradeSnapshotPrefix.
	upgradeSnapshotStagingDirectory = "/var/lib/etcd/katl-snapshots"
	etcdDataDirectory               = "/var/lib/etcd"
	legacyUpgradeSnapshotPrefix     = "katl-upgrade-"
	// stagedSnapshotSuffix keeps a snapshot still in the staging directory
	// distinct from the ones earlier releases saved there to keep.
	stagedSnapshotSuffix = ".staged"
	// retainedUpgradeSnapshots keeps the rollback point of the latest upgrade
	// and one earlier one, bounding node-local use to about twice the database.
	// The same number of kubeadm's etcd backups is kept.
	retainedUpgradeSnapshots = 2

	// kubeadm copies the whole etcd data directory here before it upgrades a
	// local member, and never removes the copy.
	kubeadmTempDirectory = "/etc/kubernetes/tmp"
	// removingPrefix marks a backup whose removal has started, so that an
	// interrupted removal is finished rather than mistaken for a backup.
	removingPrefix = "katl-removing-"
)

var kubeadmEtcdBackupName = regexp.MustCompile(`^kubeadm-backup-etcd-\d{4}(-\d{2}){5}$`)

// pruneUpgradeRecoveryPoints removes all but the newest pre-upgrade snapshots
// and kubeadm etcd backups. It returns the logical paths that remain, with a
// reason after a backup that stays for something other than its age. Only
// files that Katl or kubeadm named are considered, so files an operator saved
// are never removed, and whatever an active or recovery-required operation may
// need is always retained.
func (e *Executor) pruneUpgradeRecoveryPoints() ([]string, error) {
	// Without a complete view of operations nothing is safe to delete.
	records, listErr := e.Store.List()
	if listErr != nil {
		listErr = fmt.Errorf("read operations referencing etcd snapshots: %w", WithRepairStep(listErr))
	}
	var leftoverErr error
	if listErr == nil {
		leftoverErr = e.removeSnapshotLeftovers(records)
	}
	snapshots, snapshotErr := e.pruneUpgradeSnapshots(records, listErr != nil)
	backups, backupErr := e.pruneKubeadmEtcdBackups(records, listErr != nil)
	return append(snapshots, backups...), errors.Join(listErr, leftoverErr, snapshotErr, backupErr)
}

type recoveryPoint struct {
	logical  string
	modified time.Time
}

func newestFirst(a, b recoveryPoint) int {
	if order := b.modified.Compare(a.modified); order != 0 {
		return order
	}
	return strings.Compare(path.Base(b.logical), path.Base(a.logical))
}

func isUpgradeSnapshotName(name string) bool {
	return strings.HasPrefix(name, OperationKindKubeadmUpgrade+"-") && strings.HasSuffix(name, ".db")
}

func isLegacyUpgradeSnapshotName(name string) bool {
	operationID, found := strings.CutPrefix(name, legacyUpgradeSnapshotPrefix)
	return found && isUpgradeSnapshotName(operationID)
}

// leftoverSnapshotOperation identifies the operation behind a partial or staged
// snapshot, which is never a rollback point.
func leftoverSnapshotOperation(name string) (string, bool) {
	snapshot, temporary := persistedrecord.TempFileTarget(name)
	if !temporary {
		snapshot = strings.TrimSuffix(strings.TrimSuffix(name, ".part"), stagedSnapshotSuffix)
		if snapshot == name {
			return "", false
		}
	}
	snapshot = strings.TrimPrefix(snapshot, legacyUpgradeSnapshotPrefix)
	if !isUpgradeSnapshotName(snapshot) {
		return "", false
	}
	return strings.TrimSuffix(snapshot, ".db"), true
}

// removeSnapshotLeftovers removes what interrupted captures left behind, so
// that kubeadm does not keep copying it.
func (e *Executor) removeSnapshotLeftovers(records []operation.OperationRecord) error {
	needed := map[string]bool{}
	for _, record := range records {
		if unresolved(record) {
			needed[record.OperationID] = true
		}
	}
	var errs []error
	for _, directory := range []string{upgradeSnapshotDirectory, upgradeSnapshotStagingDirectory, etcdDataDirectory} {
		entries, err := os.ReadDir(rootedRuntimePath(e.Root, directory))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			operationID, leftover := leftoverSnapshotOperation(entry.Name())
			if !leftover || !entry.Type().IsRegular() || needed[operationID] {
				continue
			}
			errs = append(errs, os.Remove(rootedRuntimePath(e.Root, path.Join(directory, entry.Name()))))
		}
	}
	return errors.Join(errs...)
}

func (e *Executor) pruneUpgradeSnapshots(records []operation.OperationRecord, keepAll bool) ([]string, error) {
	var candidates []recoveryPoint
	for _, location := range []struct {
		directory string
		matches   func(string) bool
	}{
		{upgradeSnapshotDirectory, isUpgradeSnapshotName},
		{upgradeSnapshotStagingDirectory, isUpgradeSnapshotName},
		{etcdDataDirectory, isLegacyUpgradeSnapshotName},
	} {
		entries, err := os.ReadDir(rootedRuntimePath(e.Root, location.directory))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !location.matches(entry.Name()) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, recoveryPoint{path.Join(location.directory, entry.Name()), info.ModTime()})
		}
	}
	slices.SortFunc(candidates, newestFirst)

	referenced := referencedUpgradeSnapshots(records)
	var retained []string
	var errs []error
	for i, c := range candidates {
		if keepAll || i < retainedUpgradeSnapshots || referenced[c.logical] {
			retained = append(retained, c.logical)
			continue
		}
		if err := os.Remove(rootedRuntimePath(e.Root, c.logical)); err != nil && !errors.Is(err, os.ErrNotExist) {
			retained = append(retained, c.logical)
			errs = append(errs, err)
		}
	}
	return retained, errors.Join(errs...)
}

func unresolved(record operation.OperationRecord) bool {
	return !record.Terminal || record.RecoveryRequired
}

func referencedUpgradeSnapshots(records []operation.OperationRecord) map[string]bool {
	referenced := map[string]bool{}
	for _, record := range records {
		if !unresolved(record) {
			continue
		}
		if update := record.KubernetesSysextUpdate; update != nil && update.SnapshotStorageLocation != "" {
			referenced[path.Clean(update.SnapshotStorageLocation)] = true
		}
		if config := record.KubeadmControlPlaneConfig; config != nil && config.SnapshotStorageLocation != "" {
			referenced[path.Clean(config.SnapshotStorageLocation)] = true
		}
	}
	return referenced
}

// createdByUnresolved reports whether kubeadm may have made a backup at the
// given time for an operation that still needs it. kubeadm does not report the
// directory it creates, so the operation's mutation window identifies it.
func createdByUnresolved(records []operation.OperationRecord, created time.Time) bool {
	return slices.ContainsFunc(records, func(record operation.OperationRecord) bool {
		if !unresolved(record) {
			return false
		}
		return slices.ContainsFunc(record.PreExecMutationMarkers, func(marker operation.PreExecMutationMarker) bool {
			return !created.Before(marker.MarkedAt) && (record.CompletedAt == nil || !created.After(*record.CompletedAt))
		})
	})
}

func (e *Executor) pruneKubeadmEtcdBackups(records []operation.OperationRecord, keepAll bool) ([]string, error) {
	directory := rootedRuntimePath(e.Root, kubeadmTempDirectory)
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var backups []recoveryPoint
	var incomplete []string
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		host := filepath.Join(directory, name)
		if original, found := strings.CutPrefix(name, removingPrefix); found && entry.IsDir() && kubeadmEtcdBackupName.MatchString(original) {
			errs = append(errs, os.RemoveAll(host))
			continue
		}
		if !entry.IsDir() || !kubeadmEtcdBackupName.MatchString(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		content, err := os.ReadDir(host)
		if err != nil {
			return nil, err
		}
		// kubeadm creates the directory even when etcd does not change. Such a
		// directory is no rollback point and must not displace one.
		if len(content) == 0 {
			if !keepAll && !createdByUnresolved(records, info.ModTime()) {
				errs = append(errs, os.Remove(host))
			}
			continue
		}
		logical := path.Join(kubeadmTempDirectory, name)
		_, found, err := backupDataRoot(host)
		if err != nil {
			return nil, err
		}
		if !found {
			incomplete = append(incomplete, logical+" (kept: no etcd database, so Katl cannot tell what it holds; delete it once you do not need it)")
			continue
		}
		backups = append(backups, recoveryPoint{logical, info.ModTime()})
	}
	slices.SortFunc(backups, newestFirst)

	var retained []string
	for i, backup := range backups {
		if keepAll || i < retainedUpgradeSnapshots || createdByUnresolved(records, backup.modified) {
			retained = append(retained, backup.logical)
			continue
		}
		host := rootedRuntimePath(e.Root, backup.logical)
		only, err := e.onlyCopyInBackup(host)
		if err != nil {
			retained = append(retained, backup.logical)
			errs = append(errs, err)
			continue
		}
		if only != "" {
			reason := fmt.Sprintf("%s (kept: %s is not a Katl or etcd file and differs from or is missing under %s; copy it elsewhere, then delete this directory)", backup.logical, only, etcdDataDirectory)
			log.Printf("retain kubeadm etcd backup %s", reason)
			retained = append(retained, reason)
			continue
		}
		removing := filepath.Join(directory, removingPrefix+path.Base(backup.logical))
		if err := os.Rename(host, removing); err != nil {
			retained = append(retained, backup.logical)
			errs = append(errs, err)
			continue
		}
		errs = append(errs, os.RemoveAll(removing))
	}
	return append(retained, incomplete...), errors.Join(errs...)
}

// backupDataRoot locates the copied etcd data directory in a backup, as a
// prefix of paths relative to it. kubeadm before v1.38 copied the directory
// itself, as etcd/, and later releases copy its contents.
func backupDataRoot(backup string) (string, bool, error) {
	for _, prefix := range []string{"", "etcd/"} {
		database, err := os.Lstat(filepath.Join(backup, prefix, "member", "snap", "db"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		return prefix, database.Mode().IsRegular(), nil
	}
	return "", false, nil
}

// onlyCopyInBackup names a file in a kubeadm backup that someone else put in
// the etcd data directory and that no longer exists there unchanged, or
// returns "" when removing the backup cannot lose such a file.
func (e *Executor) onlyCopyInBackup(backup string) (string, error) {
	prefix, _, err := backupDataRoot(backup)
	if err != nil {
		return "", err
	}
	var only string
	err = filepath.WalkDir(backup, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(backup, file)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		inData, copied := strings.CutPrefix(relative, prefix)
		if copied && isKatlOrEtcdData(inData) {
			return nil
		}
		if copied && entry.Type().IsRegular() {
			want, _, err := fileDigest(file)
			if err != nil {
				return err
			}
			err = verifyFileDigest(rootedRuntimePath(e.Root, path.Join(etcdDataDirectory, inData)), want, 0)
			if err == nil {
				return nil
			}
		}
		only = relative
		return fs.SkipAll
	})
	return only, err
}

// isKatlOrEtcdData reports whether a path relative to the etcd data directory
// belongs to etcd or to Katl.
func isKatlOrEtcdData(relative string) bool {
	directory, name := path.Split(relative)
	switch {
	case strings.HasPrefix(relative, "member/"):
		return true
	case directory == path.Base(etcdSnapshotExportDirectory)+"/":
		return true
	case directory == path.Base(upgradeSnapshotStagingDirectory)+"/":
		_, leftover := leftoverSnapshotOperation(name)
		return leftover || isUpgradeSnapshotName(name)
	}
	_, leftover := leftoverSnapshotOperation(name)
	return directory == "" && strings.HasPrefix(name, legacyUpgradeSnapshotPrefix) && (leftover || isLegacyUpgradeSnapshotName(name))
}
