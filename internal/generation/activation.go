package generation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/persistedrecord"
)

const (
	DefaultExtensionsActivationDir = "/run/extensions"
	DefaultConfextsActivationDir   = "/run/confexts"
	GenerationRecordsDir           = "/var/lib/katl/generations"
)

type ActivationPlan struct {
	GenerationID    string
	Sysexts         []ActivationLink
	BundledConfexts []ActivationLink
	Confexts        []ActivationLink
}

type ActivationLink struct {
	Name           string
	SourcePath     string
	ActivationPath string
}

// plainActivationRecord reads a generation's activation record when no boot
// move is outstanding.
func plainActivationRecord(root, id string) (Record, error) {
	path, err := MetadataPath(root, id)
	if err != nil {
		return Record{}, err
	}
	record, err := ReadRecord(path)
	if err != nil {
		return Record{}, err
	}
	if record.GenerationID != id {
		return Record{}, fmt.Errorf("metadata generation %q does not match selected generation %q", record.GenerationID, id)
	}
	return record, nil
}

func (intent bootMoveIntent) activationRecord(root, id, commandLine string) (Record, error) {
	if err := intent.validateBootedGeneration(id); err != nil {
		return Record{}, err
	}
	spec, status, err := ReadGeneration(root, id)
	if err != nil {
		return Record{}, err
	}
	observed := BootSelectionRecord{BootedGenerationID: id, BootedBootEntry: spec.Boot.LoaderEntryPath}
	if err := validateBootedSelection(observed, spec, id, commandLine); err != nil {
		return Record{}, err
	}
	if status.UnavailableReason != "" &&
		slices.ContainsFunc(intent.StatusChanges, func(change bootStatusChange) bool {
			return change.GenerationID == id && *change.UnavailableReason == status.UnavailableReason
		}) && len(status.StatusTransitions) > 0 &&
		status.StatusTransitions[len(status.StatusTransitions)-1].OperationID == intent.OperationID {
		// A slot cannot be overwritten until the redirect is verified and the
		// intent is retired. This move's projected status can precede the redirect.
		status.UnavailableReason = ""
	}
	check := bootabilityCheck{root: root}
	if err := check.check(spec, status, bootIdentity).problem(); err != nil {
		return Record{}, fmt.Errorf("generation %s cannot activate during boot move %s: %w", id, intent.OperationID, err)
	}
	return RecordFromSplit(spec, status), nil
}

func ReadRecord(path string) (Record, error) {
	if filepath.Base(path) != "metadata.json" {
		return readRecordFile(path)
	}
	dir := filepath.Dir(path)
	spec, legacy, _, err := readGenerationMetadata(dir)
	if err != nil {
		return Record{}, err
	}
	// Legacy activation records have a smaller contract than full boot specs.
	if legacy != nil {
		return *legacy, nil
	}
	status, err := readGenerationStatus(dir, spec, nil)
	if err != nil {
		return Record{}, err
	}
	if status.UnavailableReason != "" {
		return Record{}, fmt.Errorf("generation %s cannot activate: %s", spec.GenerationID, status.UnavailableReason)
	}
	return RecordFromSplit(spec, status), nil
}

func readRecordFile(path string) (Record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Record{}, fmt.Errorf("read generation metadata: %w", err)
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, fmt.Errorf("decode generation metadata: %w", err)
	}
	if err := ValidateRecord(record); err != nil {
		return Record{}, err
	}
	return record, nil
}

func MetadataPath(root string, generationID string) (string, error) {
	generationID, err := cleanSegment("generation id", generationID)
	if err != nil {
		return "", err
	}
	return rootedPath(root, filepath.Join(GenerationRecordsDir, generationID, "metadata.json"))
}

func SelectedGenerationFromCommandLine(cmdline string) (string, error) {
	for _, field := range strings.Fields(cmdline) {
		value, ok := strings.CutPrefix(field, "katl.generation=")
		if !ok {
			continue
		}
		return cleanSegment("generation id", value)
	}
	return "", fmt.Errorf("katl.generation kernel argument is required")
}

func PlanActivation(record Record) (ActivationPlan, error) {
	if err := ValidateRecord(record); err != nil {
		return ActivationPlan{}, err
	}
	if err := validateModuleIndexes(record.Sysexts); err != nil {
		return ActivationPlan{}, err
	}
	generationID, err := cleanSegment("generation id", record.GenerationID)
	if err != nil {
		return ActivationPlan{}, err
	}
	plan := ActivationPlan{GenerationID: generationID}
	seen := make(map[string]struct{}, len(record.Sysexts)+len(record.BundledConfexts)+len(record.Confexts))
	for _, ref := range record.Sysexts {
		source, err := cleanGenerationPath("sysext "+ref.Name, generationID, ref.Path, "sysext")
		if err != nil {
			return ActivationPlan{}, err
		}
		activation, err := cleanActivationPath("sysext "+ref.Name, ref.ActivationPath, DefaultExtensionsActivationDir)
		if err != nil {
			return ActivationPlan{}, err
		}
		if err := rememberActivation(seen, activation); err != nil {
			return ActivationPlan{}, err
		}
		plan.Sysexts = append(plan.Sysexts, ActivationLink{Name: ref.Name, SourcePath: source, ActivationPath: activation})
	}
	for _, ref := range record.BundledConfexts {
		source, err := cleanGenerationPath("bundled confext "+ref.Name, generationID, ref.Path, "bundled-confext")
		if err != nil {
			return ActivationPlan{}, err
		}
		activation, err := cleanActivationPath("bundled confext "+ref.Name, ref.ActivationPath, DefaultConfextsActivationDir)
		if err != nil {
			return ActivationPlan{}, err
		}
		if err := rememberActivation(seen, activation); err != nil {
			return ActivationPlan{}, err
		}
		plan.BundledConfexts = append(plan.BundledConfexts, ActivationLink{Name: ref.Name, SourcePath: source, ActivationPath: activation})
	}
	for _, ref := range record.Confexts {
		source, err := cleanGenerationPath("confext "+ref.Name, generationID, ref.Path, "confext")
		if err != nil {
			return ActivationPlan{}, err
		}
		activation, err := cleanActivationPath("confext "+ref.Name, ref.ActivationPath, DefaultConfextsActivationDir)
		if err != nil {
			return ActivationPlan{}, err
		}
		if err := rememberActivation(seen, activation); err != nil {
			return ActivationPlan{}, err
		}
		plan.Confexts = append(plan.Confexts, ActivationLink{Name: ref.Name, SourcePath: source, ActivationPath: activation})
	}
	return plan, nil
}

// mergedSysexts returns the selected sysexts that systemd merges, each with the
// link at the same index that activation publishes for it. The rest are mounted.
func mergedSysexts(record Record, plan ActivationPlan, mounted []MountedExtension) ([]ExtensionRef, []ActivationLink) {
	var refs []ExtensionRef
	var links []ActivationLink
	for i, ref := range record.Sysexts {
		if !slices.ContainsFunc(mounted, func(m MountedExtension) bool { return m.Ref.ActivationPath == ref.ActivationPath }) {
			refs = append(refs, ref)
			links = append(links, plan.Sysexts[i])
		}
	}
	return refs, links
}

func ApplyActivation(root string, record Record) (ActivationPlan, error) {
	plan, err := PlanActivation(record)
	if err != nil {
		return ActivationPlan{}, err
	}
	if err := rejectKubernetesSysextChange(root, record); err != nil {
		return ActivationPlan{}, err
	}
	// Mounted extensions are verified and activated by the mount owner, and must
	// stay out of the directory that systemd-sysext merges.
	mounted, err := MountedExtensions(root, plan.GenerationID, record.Sysexts)
	if err != nil {
		return ActivationPlan{}, err
	}
	merged, links := mergedSysexts(record, plan, mounted)
	plan.Sysexts = links
	for _, ref := range merged {
		path, err := rootedPath(root, ref.Path)
		if err != nil {
			return ActivationPlan{}, err
		}
		if err := VerifyFileSHA256(path, ref.SHA256); err != nil {
			return ActivationPlan{}, fmt.Errorf("verify sysext %q: %w", ref.Name, err)
		}
	}
	for _, ref := range record.BundledConfexts {
		path, err := rootedPath(root, ref.Path)
		if err != nil {
			return ActivationPlan{}, err
		}
		if err := VerifyFileSHA256(path, ref.SHA256); err != nil {
			return ActivationPlan{}, fmt.Errorf("verify bundled confext %q: %w", ref.Name, err)
		}
	}
	for _, ref := range record.Confexts {
		path, err := rootedPath(root, ref.Path)
		if err != nil {
			return ActivationPlan{}, err
		}
		if err := verifyConfextDigest(path, ref); err != nil {
			return ActivationPlan{}, err
		}
	}
	confexts := append(append([]ActivationLink{}, plan.BundledConfexts...), plan.Confexts...)
	if err := switchActivationLinks(root, plan.Sysexts, confexts); err != nil {
		return ActivationPlan{}, err
	}
	if err := persistedrecord.WriteFileAtomic(rootedPathUnchecked(root, activatedGenerationPath), []byte(plan.GenerationID+"\n"), 0o644); err != nil {
		return ActivationPlan{}, fmt.Errorf("record activated generation %s: %w", plan.GenerationID, err)
	}
	return plan, nil
}

// activatedGenerationPath names the generation whose links ApplyActivation last
// wrote. It lives on /run beside the links, so a boot starts without it.
const activatedGenerationPath = "/run/katl/activated-generation"

// ActivatedGeneration returns the generation to activate when activation or an
// extension mount runs again: the one already activated in this boot, which a
// live change can have made another than the booted one, or else booted.
func ActivatedGeneration(root, booted string) (string, error) {
	data, err := os.ReadFile(rootedPathUnchecked(cleanRoot(root), activatedGenerationPath))
	if errors.Is(err, os.ErrNotExist) {
		return booted, nil
	}
	if err != nil {
		return "", fmt.Errorf("read activated generation: %w", err)
	}
	return cleanSegment("activated generation id", strings.TrimSpace(string(data)))
}

// switchActivationLinks replaces each activation directory with a complete new
// one in one rename, so that it is never empty or partly filled and a link that
// cannot be created changes nothing.
//
// The two renames are ordered: confexts change last, so that an interrupted
// switch leaves the previous confext links, which keep their generation in
// linkedGenerations while its files can still back the merged /etc.
func switchActivationLinks(root string, sysexts, confexts []ActivationLink) error {
	sets := []struct {
		dir, live, next string
		links           []ActivationLink
	}{
		{dir: DefaultExtensionsActivationDir, links: sysexts},
		{dir: DefaultConfextsActivationDir, links: confexts},
	}
	for i := range sets {
		set := &sets[i]
		live, err := rootedPath(root, set.dir)
		if err != nil {
			return err
		}
		set.live, set.next = live, live+".next"
		// An interrupted switch can leave either the new or the previous set here.
		if err := os.RemoveAll(set.next); err != nil {
			return fmt.Errorf("clear staged activation directory %s: %w", set.dir, err)
		}
		for _, path := range []string{set.live, set.next} {
			if err := os.MkdirAll(path, 0o755); err != nil {
				return fmt.Errorf("create activation directory %s: %w", set.dir, err)
			}
		}
		for _, link := range set.links {
			target := filepath.Join(set.next, strings.TrimPrefix(link.ActivationPath, set.dir+"/"))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create parent for %s: %w", link.ActivationPath, err)
			}
			if err := os.Symlink(link.SourcePath, target); err != nil {
				return fmt.Errorf("activate %s: %w", link.ActivationPath, err)
			}
		}
	}
	for _, set := range sets {
		if err := exchangeDirs(set.next, set.live); err != nil {
			return fmt.Errorf("replace activation directory %s: %w", set.dir, err)
		}
	}
	for _, set := range sets {
		// The switch has happened, and the next one removes what stays behind.
		_ = os.RemoveAll(set.next)
	}
	return nil
}

// MountedImagesDir holds a link for each extension image that the node runs from
// a mount, from its ID and digest to the image file that was mounted. The mount
// owner keeps it.
const MountedImagesDir = "/run/katl/mounted-images"

// generationsInUse returns the generations whose files back something the node
// runs: a merged extension or configuration, or an active mounted extension.
// Neither need change when the boot selection moves on.
func generationsInUse(root string) (map[string]bool, error) {
	return linkedInto(root, DefaultExtensionsActivationDir, DefaultConfextsActivationDir, MountedImagesDir)
}

// linkedGenerations returns the generations that the activation links lead
// into, which are those whose configuration the node has merged.
func linkedGenerations(root string) (map[string]bool, error) {
	return linkedInto(root, DefaultExtensionsActivationDir, DefaultConfextsActivationDir)
}

func linkedInto(root string, dirs ...string) (map[string]bool, error) {
	linked := map[string]bool{}
	for _, dir := range dirs {
		path, err := rootedPath(root, dir)
		if err != nil {
			return nil, err
		}
		err = filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || entry.Type()&fs.ModeSymlink == 0 {
				return err
			}
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			if rest, ok := strings.CutPrefix(target, GenerationRecordsDir+"/"); ok {
				id, _, _ := strings.Cut(rest, "/")
				linked[id] = true
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("read generation links in %s: %w", dir, err)
		}
	}
	return linked, nil
}

// UnfinishedLinkedApply returns the generation of a configuration apply that
// the activation links lead into and that was never committed, which an
// interrupted live apply leaves in use. It returns an empty ID when there is
// none, including when a bootstrap or join left the linked generation.
func UnfinishedLinkedApply(root string) (string, error) {
	linked, err := linkedGenerations(root)
	if err != nil {
		return "", err
	}
	for _, id := range slices.Sorted(maps.Keys(linked)) {
		_, status, err := ReadGeneration(root, id)
		// A dangling link has no configuration left to compare with.
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("read linked generation %s: %w", id, err)
		}
		if status.CommitState != CommitStateCandidate && status.CommitState != CommitStateAbandoned {
			continue
		}
		path, err := ConfigApplyStatusPath(root, id)
		if err != nil {
			return "", err
		}
		// Only a configuration apply records its status with the generation.
		_, err = ReadConfigApplyStatus(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("read linked generation %s: %w", id, err)
		}
		return id, nil
	}
	return "", nil
}

func verifyConfextDigest(path string, ref GeneratedConfext) error {
	got, err := DigestDirectory(path)
	if err != nil {
		return fmt.Errorf("digest confext %q: %w", ref.Name, err)
	}
	if got != ref.SHA256 {
		return fmt.Errorf("verify confext %q: SHA-256 mismatch", ref.Name)
	}
	return nil
}

// VerifiedConfextRoots returns the directories of generation id's generated
// confexts after the digest check that activation applies, without activating
// anything.
func VerifiedConfextRoots(root, id string) ([]string, error) {
	path, err := MetadataPath(root, id)
	if err != nil {
		return nil, err
	}
	record, err := ReadRecord(path)
	if err != nil {
		return nil, err
	}
	if record.GenerationID != id {
		return nil, fmt.Errorf("metadata generation %q does not match selected generation %q", record.GenerationID, id)
	}
	if _, err := PlanActivation(record); err != nil {
		return nil, err
	}
	roots := make([]string, 0, len(record.Confexts))
	for _, ref := range record.Confexts {
		dir, err := rootedPath(root, ref.Path)
		if err != nil {
			return nil, err
		}
		if err := verifyConfextDigest(dir, ref); err != nil {
			return nil, err
		}
		roots = append(roots, dir)
	}
	return roots, nil
}

func rejectKubernetesSysextChange(root string, record Record) error {
	nextRef, nextOK := selectedKubernetesSysext(record.Sysexts)
	if !nextOK {
		return nil
	}
	// A generation that has already passed boot health is a self-contained
	// rollback target. Its predecessor may have been pruned after another slot
	// was upgraded, so activation must not depend on lineage after acceptance.
	if record.BootState == BootStateGood && record.HealthState == HealthStateHealthy {
		return nil
	}
	previousID, err := previousGenerationForActivation(root, record)
	if err != nil {
		return err
	}
	if previousID == "" {
		return nil
	}
	dir, err := GenerationDir(root, previousID)
	if err != nil {
		return fmt.Errorf("read previous generation for Kubernetes sysext policy: %w", err)
	}
	// The predecessor supplies a sysext reference even after its slot becomes unavailable.
	previous, _, _, err := readGenerationMetadata(dir)
	// A lost predecessor cannot be compared. It must not stop a trial, or
	// the recovery from a failed one, from booting the generation that the
	// selection names. A Kubernetes upgrade never boots as a trial.
	if recordLost(err) && record.KubernetesUpgrade == nil && bootSelectionNames(root, record.GenerationID) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read previous generation for Kubernetes sysext policy: %w", err)
	}
	previousRef, previousOK := selectedKubernetesSysext(previous.Sysexts)
	if previousOK && nextOK && strings.EqualFold(previousRef.SHA256, nextRef.SHA256) && previousRef.PayloadVersion == nextRef.PayloadVersion {
		return nil
	}
	if !previousOK {
		return nil
	}
	if err := authorizeKubernetesUpgradeActivation(root, record, nextRef); err == nil {
		return nil
	} else if record.KubernetesUpgrade != nil {
		return err
	}
	return fmt.Errorf("normal runtime configuration cannot activate Kubernetes sysext change from %s/%s to %s/%s before target kubeadm access mode and kubelet activation gate are implemented", previousRef.PayloadVersion, previousRef.SHA256, nextRef.PayloadVersion, nextRef.SHA256)
}

// bootSelectionNames reports whether the node is set to boot generation id, as
// its default or as a target awaiting health.
func bootSelectionNames(root, id string) bool {
	selection, err := ReadBootSelection(root)
	return err == nil && (selection.DefaultGenerationID == id ||
		selection.PendingHealthValidation && selection.IsPendingBootTarget(id))
}

func authorizeKubernetesUpgradeActivation(root string, record Record, nextRef ExtensionRef) error {
	upgrade := record.KubernetesUpgrade
	if upgrade == nil {
		return fmt.Errorf("generation has no Kubernetes upgrade authorization")
	}
	if upgrade.TargetKubeadmAccessMode != "operation-private-sysext" || upgrade.KubeletActivationGate != "operation-released-target-kubelet" {
		return fmt.Errorf("generation %s has unsupported Kubernetes upgrade authorization %q/%q", record.GenerationID, upgrade.TargetKubeadmAccessMode, upgrade.KubeletActivationGate)
	}
	spec, status, err := ReadGeneration(root, record.GenerationID)
	if err != nil {
		return fmt.Errorf("read Kubernetes upgrade generation: %w", err)
	}
	if !IsKnownGood(status) || status.CommittedByOperation != upgrade.OperationID {
		return fmt.Errorf("generation %s has no committed healthy Kubernetes upgrade", record.GenerationID)
	}
	selected, ok := selectedKubernetesSysext(spec.Sysexts)
	if !ok || selected.PayloadVersion != nextRef.PayloadVersion || !strings.EqualFold(selected.SHA256, nextRef.SHA256) || spec.KubernetesUpgrade == nil || *spec.KubernetesUpgrade != *upgrade {
		return fmt.Errorf("Kubernetes upgrade target does not match committed generation %s", record.GenerationID)
	}
	return nil
}

func previousGenerationForActivation(root string, record Record) (string, error) {
	if record.ConfigApply != nil && strings.TrimSpace(record.ConfigApply.PreviousGeneration) != "" {
		return strings.TrimSpace(record.ConfigApply.PreviousGeneration), nil
	}
	if strings.TrimSpace(record.PreviousGenerationID) != "" {
		return strings.TrimSpace(record.PreviousGenerationID), nil
	}
	selection, err := ReadBootSelection(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read boot selection for Kubernetes sysext policy: %w", err)
	}
	for _, candidate := range []string{selection.ActiveGenerationID, selection.BootedGenerationID, selection.DefaultGenerationID, selection.TargetBootGenerationID} {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && candidate != record.GenerationID {
			return candidate, nil
		}
	}
	return "", nil
}

func selectedKubernetesSysext(refs []ExtensionRef) (ExtensionRef, bool) {
	for _, ref := range refs {
		if ref.Name == KubernetesExtensionName {
			return ref, true
		}
	}
	return ExtensionRef{}, false
}

func cleanGenerationPath(name string, generationID string, value string, kind string) (string, error) {
	value = filepath.ToSlash(filepath.Clean("/" + strings.TrimPrefix(strings.TrimSpace(value), "/")))
	if value == "." || value == "/" {
		return "", fmt.Errorf("%s path is required", name)
	}
	prefix := filepath.ToSlash(filepath.Join(GenerationRecordsDir, generationID, kind))
	if value != prefix && !strings.HasPrefix(value, prefix+"/") {
		return "", fmt.Errorf("%s path %q must be under %s", name, value, prefix)
	}
	return value, nil
}

func cleanActivationPath(name string, value string, root string) (string, error) {
	value = filepath.ToSlash(filepath.Clean("/" + strings.TrimPrefix(strings.TrimSpace(value), "/")))
	if value == root || value == "/" {
		return "", fmt.Errorf("%s activation path must name an entry under %s", name, root)
	}
	if !strings.HasPrefix(value, root+"/") {
		return "", fmt.Errorf("%s activation path %q must be under %s", name, value, root)
	}
	return value, nil
}

func rememberActivation(seen map[string]struct{}, activation string) error {
	if _, ok := seen[activation]; ok {
		return fmt.Errorf("duplicate activation path %q", activation)
	}
	seen[activation] = struct{}{}
	return nil
}

func rootedPath(root string, absolutePath string) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", fmt.Errorf("target root is required")
	}
	absolutePath = filepath.ToSlash(filepath.Clean("/" + strings.TrimPrefix(strings.TrimSpace(absolutePath), "/")))
	if absolutePath == "/" {
		return filepath.Clean(root), nil
	}
	return filepath.Join(filepath.Clean(root), filepath.FromSlash(strings.TrimPrefix(absolutePath, "/"))), nil
}

// VerifyFileSHA256 reports whether the file at path has the lowercase hex digest
// want.
func VerifyFileSHA256(path, want string) error {
	if err := validateSHA256("artifact", want); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	got, err := readerSHA256(file)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("SHA-256 mismatch")
	}
	return nil
}

func readerSHA256(r io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
