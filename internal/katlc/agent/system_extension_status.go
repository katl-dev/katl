package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/extensionmount"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/targetfacts"
)

func nodeSystemExtensionStatus(ctx context.Context, root, currentGeneration, desiredGeneration string, policy targetfacts.Policy, runner ToolRunner) ([]*agentapi.SystemExtensionStatus, error) {
	currentManifest, currentErr := generationManifest(root, currentGeneration)
	if currentErr != nil && !errors.Is(currentErr, os.ErrNotExist) {
		return nil, currentErr
	}
	currentSpec, _, currentSpecErr := generation.ReadGeneration(root, currentGeneration)
	if currentSpecErr != nil && currentGeneration != "" {
		return nil, currentSpecErr
	}
	desiredManifest, desiredSpec := currentManifest, currentSpec
	if desiredGeneration != "" && desiredGeneration != currentGeneration {
		if value, err := generationManifest(root, desiredGeneration); err == nil {
			desiredManifest = value
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if spec, _, err := generation.ReadGeneration(root, desiredGeneration); err == nil {
			desiredSpec = spec
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	// Which extensions of the running generation are mounted and not merged.
	var mounted []generation.MountedExtension
	if currentGeneration != "" {
		var err error
		if mounted, err = generation.MountedExtensions(root, currentGeneration, currentSpec.Sysexts); err != nil {
			return nil, err
		}
	}
	warn := legacyExtensionWarner(root, desiredGeneration, currentGeneration, policy)
	replacers, err := runningReplacers(root, currentGeneration, currentManifest.Node)
	if err != nil {
		return nil, err
	}
	var running runningExtensions
	current := extensionsByRepository(currentManifest.Node.SystemExtensions)
	desired := extensionsByRepository(desiredManifest.Node.SystemExtensions)
	names := make([]string, 0, len(current)+len(desired))
	seen := make(map[string]struct{}, len(current)+len(desired))
	for name := range current {
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for name := range desired {
		if _, ok := seen[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(current)+len(desired) > 0 {
		running = observeRunningExtensions(ctx, root, currentGeneration, mounted, runner)
	}
	out := make([]*agentapi.SystemExtensionStatus, 0, len(names))
	for _, name := range names {
		want, wanted := desired[name]
		observed, observedNow := current[name]
		status := &agentapi.SystemExtensionStatus{
			Name:                 name,
			DesiredState:         manifest.SystemExtensionAbsent,
			DesiredGenerationId:  desiredGeneration,
			ObservedGenerationId: currentGeneration,
			RebootRequired:       desiredGeneration != "" && desiredGeneration != currentGeneration,
			StagingState:         "not-selected",
			ActivationState:      "inactive",
			Compatibility:        "unknown",
		}
		if wanted {
			status.DesiredState = manifest.SystemExtensionPresent
			status.SubmittedReference = want.Bundle
			if want.Release != "" {
				status.SubmittedReference = want.Release
			}
			status.OciManifestDigest = want.OCIManifestDigest
			status.BundleManifestDigest = want.BundleManifestDigest
			status.ArtifactVersion = want.ArtifactVersion
			status.PayloadVersion = want.PayloadVersion
			status.Architecture = want.Architecture
			status.SupportedRuntimeInterfaces = append([]string(nil), want.SupportedRuntimeInterfaces...)
			status.Compatibility = extensionCompatibility(want, desiredSpec.Root)
			status.StagingState = extensionStagingState(root, desiredSpec, want)
			status.Files = extensionFileStatus(want)
			status.Payloads = extensionPayloadStatus(currentSpec, desiredSpec, running, want)
			status.LegacyRefusalWarning = warn(want)
		}
		if observedNow {
			status.ActivationState = running.state(currentSpec, observed)
		}
		unitSource := want
		if !wanted {
			unitSource = observed
		}
		for _, unit := range unitSource.Units {
			status.Units = append(status.Units, systemExtensionUnitStatus(ctx, runner, unit))
		}
		for _, replacer := range replacers[name] {
			i := slices.IndexFunc(status.Units, func(unit *agentapi.SystemExtensionUnitStatus) bool { return unit.Name == replacer.unit })
			if i < 0 {
				i = len(status.Units)
				status.Units = append(status.Units, systemExtensionUnitStatus(ctx, runner, manifest.SystemExtensionUnit{Name: replacer.unit, Enable: true}))
			}
			status.Units[i].ReplacesUnit = replacer.base
		}
		out = append(out, status)
	}
	return out, nil
}

// generationRecordError reports a generation whose record, including the
// configuration recorded with it, is there and cannot be read, and how to leave
// it. Node status derives nothing from such a record, because every node command
// reads status first, including the ones that lead off it.
func generationRecordError(root, id string) error {
	if id == "" {
		return nil
	}
	_, _, err := generation.ReadGeneration(root, id)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		// Selection is refused while the node cannot tell what its running
		// configuration holds, so no way out is offered for it here.
		if _, err := generationManifest(root, id); err != nil && !errors.Is(err, os.ErrNotExist) {
			return unreadableCommittedGeneration(root, id, id, err)
		}
		return nil
	}
	node := generation.NodeName(root)
	// The cause can span several lines, so the advice goes ahead of it.
	return fmt.Errorf("the record of generation %s cannot be read; select another with 'katlctl node generations select OTHER %s' and reboot with 'katlctl node reboot %s': %w", id, node, node, err)
}

// legacyExtensionWarner warns about the selections of the desired generation,
// which is the current one unless another is committed to boot. Records that
// cannot be read leave a bundle's kind unknown, so nothing is said about it.
func legacyExtensionWarner(root, desiredGeneration, currentGeneration string, policy targetfacts.Policy) func(manifest.SystemExtension) string {
	id := desiredGeneration
	if id == "" {
		id = currentGeneration
	}
	var records []generation.ExtensionEntry
	if _, warns := policy.LegacyRefusal(); warns && id != "" {
		stored, err := generation.ReadExtensionRecords(root, id)
		if err != nil {
			return func(manifest.SystemExtension) string { return "" }
		}
		if stored != nil {
			records = stored.Extensions
		}
	}
	return func(selection manifest.SystemExtension) string {
		return systemextensionbundle.LegacyWarning(policy, selection, records)
	}
}

func generationManifest(root, generationID string) (manifest.Manifest, error) {
	if strings.TrimSpace(generationID) == "" {
		return manifest.Manifest{}, os.ErrNotExist
	}
	path := filepath.Join(filepath.Clean(root), strings.TrimPrefix(generation.GenerationRecordsDir, "/"), generationID, "manifest.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return manifest.Manifest{}, err
	}
	value, _, err := manifest.DecodeWithOptions(bytes.NewReader(data), manifest.DecodeOptions{AllowMissingKatlosImage: true})
	if err != nil {
		return manifest.Manifest{}, fmt.Errorf("decode generation %s manifest: %w", generationID, err)
	}
	return value, nil
}

// replacer is a unit that the configuration names in place of a base unit.
type replacer struct{ unit, base string }

// runningReplacers returns, by repository, the units of the running generation
// that stand in for a base unit, such as the time provider. A selection need not
// list such a unit, so nothing else reports it. Records that cannot be read
// leave the supplying extension unknown.
func runningReplacers(root, id string, node manifest.NodeConfig) (map[string][]replacer, error) {
	units := node.Replacers()
	if id == "" || len(units) == 0 {
		return nil, nil
	}
	records, err := generation.ReadExtensionRecords(root, id)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, generation.ErrExtensionRecordsDamaged) || errors.Is(err, persistedrecord.ErrUnsupportedRecord) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read extension records of generation %s: %w", id, err)
	}
	if records == nil {
		return nil, nil
	}
	out := make(map[string][]replacer)
	for _, replaced := range systemextensionbundle.Replacements(node, records.Extensions) {
		if unit, ok := units[replaced.Unit]; ok {
			out[replaced.Repository] = append(out[replaced.Repository], replacer{unit: unit, base: replaced.Unit})
		}
	}
	return out, nil
}

func extensionsByRepository(extensions []manifest.SystemExtension) map[string]manifest.SystemExtension {
	out := make(map[string]manifest.SystemExtension, len(extensions))
	for _, extension := range extensions {
		out[extension.Repository()] = extension
	}
	return out
}

func extensionCompatibility(extension manifest.SystemExtension, root generation.RootSelection) string {
	if extension.Architecture != root.Architecture {
		return "incompatible"
	}
	for _, runtime := range extension.SupportedRuntimeInterfaces {
		if runtime == root.RuntimeInterface {
			return "compatible"
		}
	}
	return "incompatible"
}

func extensionStagingState(root string, spec generation.GenerationSpec, extension manifest.SystemExtension) string {
	for _, payload := range extension.Payloads {
		ref, ok := extensionPayloadRef(spec, payload)
		if !ok {
			return "missing"
		}
		path := filepath.Join(filepath.Clean(root), strings.TrimPrefix(ref.Path, "/"))
		data, err := os.ReadFile(path)
		if err != nil || digestStatusBytes(data) != payload.Digest {
			return "missing"
		}
	}
	return "staged"
}

// runningExtensions is what is observed of the running generation's extensions,
// merged and mounted.
type runningExtensions struct {
	mounted []generation.MountedExtension
	merge   generation.MergeObservation
	// mergeUnknown reports that the node could not be observed.
	mergeUnknown bool
}

func observeRunningExtensions(ctx context.Context, root, id string, mounted []generation.MountedExtension, runner ToolRunner) runningExtensions {
	running := runningExtensions{mounted: mounted, mergeUnknown: true}
	if id == "" || runner == nil {
		return running
	}
	observation, err := extensionmount.ObserveRunning(ctx, root, id, mergeRunner(runner))
	if err != nil {
		log.Printf("observe the extensions of generation %s: %v", id, err)
		return running
	}
	running.merge, running.mergeUnknown = observation, false
	return running
}

func (r runningExtensions) mount(ref generation.ExtensionRef) (generation.MountedExtension, bool) {
	i := slices.IndexFunc(r.mounted, func(extension generation.MountedExtension) bool {
		return extension.Ref.ActivationPath == ref.ActivationPath
	})
	if i < 0 {
		return generation.MountedExtension{}, false
	}
	return r.mounted[i], true
}

// payload reports whether a payload of the running generation is in effect, and
// whether that could be observed.
func (r runningExtensions) payload(spec generation.GenerationSpec, payload manifest.SystemExtensionPayloadRef) (active, known bool) {
	ref, ok := extensionPayloadRef(spec, payload)
	if !ok {
		return false, true
	}
	if r.mergeUnknown {
		return false, false
	}
	if extension, ok := r.mount(ref); ok {
		return r.merge.Passed(extensionrecord.Sysext, extension.ID), true
	}
	name, err := extensionrecord.ImageName(payload.Name)
	if err != nil {
		return false, true
	}
	class := extensionrecord.Sysext
	if payload.Role == extensionrecord.ConfextRole {
		class = extensionrecord.Confext
	}
	return r.merge.Passed(class, name), true
}

// state is "active" only when every image of the extension is in effect.
func (r runningExtensions) state(spec generation.GenerationSpec, extension manifest.SystemExtension) string {
	if len(extension.Payloads) == 0 {
		return "inactive"
	}
	state := "active"
	for _, payload := range extension.Payloads {
		switch active, known := r.payload(spec, payload); {
		case !known:
			state = "unknown"
		case !active:
			return "inactive"
		}
	}
	return state
}

func extensionPayloadRef(spec generation.GenerationSpec, payload manifest.SystemExtensionPayloadRef) (generation.ExtensionRef, bool) {
	refs := spec.Sysexts
	if payload.Role == "systemd-confext" {
		refs = spec.BundledConfexts
	}
	root := generation.DefaultExtensionsActivationDir
	if payload.Role == "systemd-confext" {
		root = generation.DefaultConfextsActivationDir
	}
	for _, ref := range refs {
		if ref.ActivationPath == root+"/"+payload.Name && "sha256:"+ref.SHA256 == payload.Digest {
			return ref, true
		}
	}
	return generation.ExtensionRef{}, false
}

func extensionPayloadStatus(current, desired generation.GenerationSpec, running runningExtensions, extension manifest.SystemExtension) []*agentapi.SystemExtensionPayloadStatus {
	out := make([]*agentapi.SystemExtensionPayloadStatus, 0, len(extension.Payloads))
	for _, payload := range extension.Payloads {
		_, selected := extensionPayloadRef(desired, payload)
		currentRef, _ := extensionPayloadRef(current, payload)
		active, _ := running.payload(current, payload)
		// Only paths that exist on the node are reported: those of the running
		// generation's payload, once it is in effect.
		var activationPath, mountPath string
		if active {
			if extension, ok := running.mount(currentRef); ok {
				mountPath = extensionmount.MountPoint(extension)
			} else {
				activationPath = currentRef.ActivationPath
			}
		}
		out = append(out, &agentapi.SystemExtensionPayloadStatus{
			Name: payload.Name, Role: payload.Role, Digest: payload.Digest, SizeBytes: payload.SizeBytes,
			ActivationPath: activationPath, MountPath: mountPath, Selected: selected, Active: active,
		})
	}
	return out
}

func extensionFileStatus(extension manifest.SystemExtension) []*agentapi.SystemExtensionFileStatus {
	var out []*agentapi.SystemExtensionFileStatus
	for _, file := range extension.Configuration.Files {
		if file.Content == nil {
			continue
		}
		mode := file.Mode
		if mode == 0 {
			mode = 0o644
		}
		sum := sha256.Sum256([]byte(*file.Content))
		out = append(out, &agentapi.SystemExtensionFileStatus{
			Path: file.Path, Sha256: hex.EncodeToString(sum[:]), Mode: mode,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func systemExtensionUnitStatus(ctx context.Context, runner ToolRunner, unit manifest.SystemExtensionUnit) *agentapi.SystemExtensionUnitStatus {
	out := &agentapi.SystemExtensionUnitStatus{
		Name: unit.Name, Enable: unit.Enable, RequiredForBootHealth: unit.RequiredForBootHealth,
		LoadState: "unknown", ActiveState: "unknown", SubState: "unknown", Result: "unknown",
	}
	if runner == nil {
		return out
	}
	result := runner(ctx, []string{
		"systemctl", "show", unit.Name, "--no-pager",
		"--property=LoadState", "--property=ActiveState", "--property=SubState", "--property=Result", "--property=StateChangeTimestamp",
	}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		out.FailureDiagnostic = boundedToolDiagnostic(result)
		return out
	}
	for _, line := range strings.Split(string(result.Stdout), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "LoadState":
			out.LoadState = value
		case "ActiveState":
			out.ActiveState = value
		case "SubState":
			out.SubState = value
		case "Result":
			out.Result = value
		case "StateChangeTimestamp":
			out.StateChangeTimestamp = value
		}
	}
	if out.ActiveState == "failed" || (out.Result != "" && out.Result != "success") {
		journal := runner(ctx, []string{"journalctl", "--unit", unit.Name, "--lines=20", "--no-pager", "--output=short-monotonic"}, nil)
		out.FailureDiagnostic = boundedToolDiagnostic(journal)
	}
	return out
}

func boundedDiagnostic(data []byte) string {
	const limit = 4096
	value := strings.TrimSpace(string(data))
	if len(value) > limit {
		value = value[len(value)-limit:]
	}
	return value
}

func boundedToolDiagnostic(result ToolResult) string {
	data := append(append([]byte(nil), result.Stdout...), result.Stderr...)
	return boundedDiagnostic(data)
}

func digestStatusBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
