package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/kernelcmdline"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

// preparedUpgrade is a private snapshot and a candidate produced by the target
// release. It is removed after validation or publication.
type preparedUpgrade struct {
	work     string
	root     string
	result   preparedUpgradeResult
	closeErr error
}

func (p preparedUpgrade) close() error {
	if p.closeErr != nil {
		return p.closeErr
	}
	if p.work == "" {
		return nil
	}
	return os.RemoveAll(p.work)
}

func (e *Executor) prepareUpgradeInNamespace(ctx context.Context, payload katlosimage.Payload, handoff generation.UpgradeHandoff, config string, reportRefusal bool) (prepared preparedUpgrade, resultErr error) {
	if payload.ImagePath == "" {
		return preparedUpgrade{}, fmt.Errorf("target preparation requires a verified image file")
	}
	base := filepath.Join(runtimeRoot(e.Root), "var/lib/katl/artifacts/host-upgrade")
	if err := requireHostUpgradeStorage(e.AvailableStorage, base, 0, "target generation preparation"); err != nil {
		return preparedUpgrade{}, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return preparedUpgrade{}, err
	}
	work, err := os.MkdirTemp(base, "prepare-")
	if err != nil {
		return preparedUpgrade{}, err
	}
	p := preparedUpgrade{work: work, root: filepath.Join(work, "state")}
	ok := false
	defer func() {
		if !ok {
			resultErr = errors.Join(resultErr, p.close())
		}
	}()
	if err := snapshotUpgradeSource(e.Root, p.root, handoff); err != nil {
		return preparedUpgrade{}, fmt.Errorf("snapshot source generation: %w", err)
	}
	if err := generation.WriteUpgradeHandoff(p.root, handoff); err != nil {
		return preparedUpgrade{}, err
	}
	configPath := ""
	if config != "" {
		configPath = filepath.Join(work, "configuration.yaml")
		if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
			return preparedUpgrade{}, err
		}
	}
	previous, _, err := generation.ReadGeneration(p.root, handoff.SourceGenerationID)
	if err != nil {
		return preparedUpgrade{}, err
	}
	bootRecord := generation.Record{
		GenerationID: handoff.CandidateGenerationID, RuntimeVersion: payload.Index.Version,
		Root:              generation.RootSelection{Slot: handoff.RootSlot, PartitionUUID: handoff.RootPartitionUUID, Flavour: payload.Index.Flavour},
		Boot:              generation.BootSelection{UKIPath: handoff.UKIPath, LoaderEntryPath: handoff.LoaderEntryPath},
		KernelCommandLine: kernelcmdline.MergeCurrent(payload.Boot.Compatibility.KernelCommandLine, previous.KernelCommandLine, nil),
		CreatedAt:         handoff.CreatedAt,
	}
	// The source writes the planned entry into the private view. The target
	// planner must reproduce it before any live boot mutation.
	machineID, err := os.ReadFile(filepath.Join(p.root, "etc/machine-id"))
	if err != nil {
		return preparedUpgrade{}, err
	}
	if err := generation.StagePrebootEntry(filepath.Join(p.root, "efi"), generation.LoaderRequest{Record: bootRecord, MachineID: strings.TrimSpace(string(machineID))}); err != nil {
		return preparedUpgrade{}, err
	}
	imageRoot := payload.Root
	if imageRoot == "" {
		return preparedUpgrade{}, fmt.Errorf("verified target image is not mounted")
	}
	program := filepath.Join(work, "target-prepare")
	if err := extractTargetPlanner(ctx, payload.ComponentPath(payload.Runtime), program); err != nil {
		return preparedUpgrade{}, err
	}
	if err := os.Chmod(program, 0o500); err != nil {
		return preparedUpgrade{}, err
	}
	unit := upgradePreparationUnit(work)
	args := []string{
		"--wait", "--pipe", "--quiet", "--collect", "--service-type=exec",
		"--unit=" + unit,
		"--property=RuntimeMaxSec=" + hostUpgradePreparationTimeout.String(),
		"--property=TimeoutStopSec=30s",
		"--property=PrivateNetwork=yes", "--property=PrivateDevices=yes",
		"--property=ProtectSystem=strict", "--property=ProtectHome=yes",
		"--property=NoNewPrivileges=yes", "--property=RestrictNamespaces=yes",
		"--property=CapabilityBoundingSet=", "--property=AmbientCapabilities=",
		"--property=ReadWritePaths=" + work,
		"--property=InaccessiblePaths=/efi /sys/firmware/efi",
		"--", program, "--root=" + p.root,
		"--generation=" + handoff.CandidateGenerationID,
		"--prepare-upgrade-image-root=" + imageRoot,
		"--prepare-upgrade-source=" + handoff.SourceGenerationID,
		"--prepare-upgrade-operation=" + handoff.OperationID,
	}
	if configPath != "" {
		args = append(args, "--prepare-upgrade-config="+configPath)
	}
	args = append(refusalSetenv(reportRefusal), args...)
	command := exec.CommandContext(ctx, "systemd-run", args...)
	output, err := command.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail == "" {
			// --quiet also hides why systemd ended a planner that said nothing.
			detail = "the target planner printed nothing; it may have run longer than " + hostUpgradePreparationTimeout.String()
		}
		cause := fmt.Errorf("target generation preparation failed: %w: %s", err, detail)
		if stopErr := stopUpgradePreparation(unit, e.toolRunner()); stopErr != nil {
			p.closeErr = stopErr
			ok = true
			return p, errors.Join(cause, stopErr)
		}
		return preparedUpgrade{}, cause
	}
	result, err := readPreparedUpgradeResult(p.root, handoff, payload)
	if err != nil {
		return preparedUpgrade{}, err
	}
	if result.Refusal != "" {
		return preparedUpgrade{}, &upgradeConfigRefusal{message: result.Refusal, domains: result.ChangedDomains, refused: result.RefusedDomains, actions: result.DomainActions}
	}
	p.result = result
	ok = true
	return p, nil
}

func extractTargetPlanner(ctx context.Context, rootImage, destination string) error {
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o500)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, "unsquashfs", "-cat", rootImage, "usr/lib/katl/runtime/katl-generation-activate")
	command.Stdout = out
	var stderr bytes.Buffer
	command.Stderr = &stderr
	runErr := command.Run()
	closeErr := out.Close()
	if runErr != nil || closeErr != nil {
		return fmt.Errorf("extract target planner: %v %v: %s", runErr, closeErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func snapshotUpgradeSource(source, target string, handoff generation.UpgradeHandoff) error {
	spec, _, err := generation.ReadGeneration(source, handoff.SourceGenerationID)
	if err != nil {
		return err
	}
	if err := requireHostUpgradeStorage(filesystemAvailable, filepath.Dir(target), 0, "target generation snapshot"); err != nil {
		return err
	}
	free, err := filesystemAvailable(filepath.Dir(target))
	if err != nil {
		return err
	}
	budget := maxHostUpgradePreparationInput
	if usable := free - hostUpgradeStorageReserve; usable < budget {
		budget = usable
	}
	sourceGeneration, err := generation.GenerationDir(source, handoff.SourceGenerationID)
	if err != nil {
		return err
	}
	targetGeneration, err := generation.GenerationDir(target, handoff.SourceGenerationID)
	if err != nil {
		return err
	}
	if err := copyUpgradeTreeBounded(sourceGeneration, targetGeneration, &budget); err != nil {
		return err
	}
	copied := map[string]bool{filepath.Clean(sourceGeneration): true}
	for _, ref := range append(append([]generation.ExtensionRef(nil), spec.Sysexts...), spec.BundledConfexts...) {
		if err := copyUpgradeReference(source, target, ref.Path, copied, &budget); err != nil {
			return err
		}
	}
	for _, ref := range spec.Confexts {
		if err := copyUpgradeReference(source, target, ref.Path, copied, &budget); err != nil {
			return err
		}
	}
	for _, name := range []string{"etc/machine-id", "var/lib/katl/boot/selection.json", "var/lib/katl/install/manifest.json"} {
		from := filepath.Join(runtimeRoot(source), name)
		info, err := os.Stat(from)
		if os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || uint64(info.Size()) > budget {
			return fmt.Errorf("upgrade source identity input exceeds the remaining preparation input budget or is not a regular file")
		}
		budget -= uint64(info.Size())
		to := filepath.Join(target, name)
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		if err := copyUpgradeComponent(from, to); err != nil {
			return err
		}
	}
	// Cluster intent and its installed kubeadm inputs are opaque durable identity
	// inputs to target-owned configuration planning. Snapshot the namespace as a
	// whole so the source does not need to interpret the target planner's schema.
	clusterState := filepath.Join(runtimeRoot(source), "var/lib/katl/cluster")
	if _, err := os.Stat(clusterState); err == nil {
		if err := copyUpgradeTreeBounded(clusterState, filepath.Join(target, "var/lib/katl/cluster"), &budget); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, evidence := range priorBootstrapEvidence {
		from := filepath.Join(runtimeRoot(source), evidence.path)
		info, err := os.Stat(from)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		// The target needs the evidence of prior bootstrap without its contents.
		to := filepath.Join(target, evidence.path)
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		if info.IsDir() {
			if err := os.Mkdir(to, 0o700); err != nil {
				return err
			}
		} else if err := os.WriteFile(to, nil, 0o600); err != nil {
			return err
		}
	}
	configuration, err := configapply.ReadGenerationConfiguration(source, handoff.SourceGenerationID)
	if err != nil {
		return fmt.Errorf("resolve upgrade source configuration: %w", err)
	}
	return materializeUpgradeSourceConfiguration(target, handoff.SourceGenerationID, configuration, budget, filesystemAvailable)
}

func copyUpgradeTree(source, target string) error {
	return copyUpgradeTreeBounded(source, target, nil)
}

func copyUpgradeTreeBounded(source, target string, remaining *uint64) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		to := filepath.Join(target, rel)
		if entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if err := os.MkdirAll(to, info.Mode().Perm()); err != nil {
				return err
			}
			return preserveTreeMetadata(to, info)
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, to); err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			return preserveOwner(to, info)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file in upgrade tree: %s", path)
		}
		if remaining != nil {
			size := uint64(info.Size())
			if size > *remaining {
				return fmt.Errorf("upgrade preparation input exceeds %d bytes", maxHostUpgradePreparationInput)
			}
			*remaining -= size
		}
		if err := copyUpgradeComponent(path, to); err != nil {
			return err
		}
		// Confext directory digests include file mode, so snapshot and
		// publication must preserve it exactly.
		return preserveTreeMetadata(to, info)
	})
}

// preserveTreeMetadata gives a copied file or directory the source's mode
// regardless of the umask, and its ownership.
func preserveTreeMetadata(path string, info fs.FileInfo) error {
	if err := os.Chmod(path, info.Mode().Perm()); err != nil {
		return err
	}
	return preserveOwner(path, info)
}

func preserveOwner(path string, info fs.FileInfo) error {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return os.Lchown(path, int(stat.Uid), int(stat.Gid))
	}
	return nil
}

func copyUpgradeReference(sourceRoot, targetRoot, absolute string, copied map[string]bool, remaining *uint64) error {
	clean := filepath.Clean(absolute)
	prefix := filepath.Clean(generation.GenerationRecordsDir) + string(filepath.Separator)
	if !filepath.IsAbs(clean) || !strings.HasPrefix(clean, prefix) {
		return fmt.Errorf("upgrade generation asset is outside %s: %s", generation.GenerationRecordsDir, absolute)
	}
	source := filepath.Join(runtimeRoot(sourceRoot), strings.TrimPrefix(clean, string(filepath.Separator)))
	for path := range copied {
		if source == path || strings.HasPrefix(source, path+string(filepath.Separator)) {
			return nil
		}
	}
	target := filepath.Join(runtimeRoot(targetRoot), strings.TrimPrefix(clean, string(filepath.Separator)))
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if err := copyUpgradeTreeBounded(source, target, remaining); err != nil {
			return err
		}
	} else {
		size := uint64(info.Size())
		if size > *remaining {
			return fmt.Errorf("upgrade preparation input exceeds %d bytes", maxHostUpgradePreparationInput)
		}
		*remaining -= size
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := copyUpgradeComponent(source, target); err != nil {
			return err
		}
		if err := os.Chmod(target, info.Mode().Perm()); err != nil {
			return err
		}
	}
	copied[source] = true
	return nil
}

// Publication occurs on the state filesystem in one rename. Until that rename,
// generation enumeration cannot observe an incomplete candidate.
func publishPreparedUpgrade(root string, prepared preparedUpgrade, candidate string) error {
	source, err := generation.GenerationDir(prepared.root, candidate)
	if err != nil {
		return err
	}
	destination, err := generation.GenerationDir(root, candidate)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		return fmt.Errorf("candidate generation already exists: %v", err)
	}
	stage := filepath.Join(prepared.work, "publish", candidate)
	if err := copyUpgradeTree(source, stage); err != nil {
		return err
	}
	digest, err := generation.DigestDirectory(stage)
	if err != nil {
		return fmt.Errorf("digest copied candidate: %w", err)
	}
	if digest != prepared.result.CandidateSHA256 {
		return fmt.Errorf("copied candidate digest mismatch")
	}
	if err := persistedrecord.SyncTree(stage); err != nil {
		return err
	}
	if err := os.Rename(stage, destination); err != nil {
		return err
	}
	return persistedrecord.SyncDir(filepath.Dir(destination))
}

func upgradeTreeBytes(root string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file in upgrade tree: %s", path)
		}
		size := uint64(info.Size())
		if total > ^uint64(0)-size {
			return fmt.Errorf("upgrade tree size overflows storage accounting")
		}
		total += size
		return nil
	})
	return total, err
}
