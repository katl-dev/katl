package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/extensionmount"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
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
			status.Payloads = extensionPayloadStatus(root, currentSpec, desiredSpec, mounted, want)
			status.LegacyRefusalWarning = warn(want)
		}
		if observedNow {
			status.ActivationState = extensionActivationState(root, currentSpec, mounted, observed)
		}
		unitSource := want
		if !wanted {
			unitSource = observed
		}
		for _, unit := range unitSource.Units {
			status.Units = append(status.Units, systemExtensionUnitStatus(ctx, runner, unit))
		}
		out = append(out, status)
	}
	return out, nil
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

// payloadActive reports whether ref of the running generation is in effect: a
// mounted sysext is mounted at its prefix, and for every other image the link
// that systemd merges from leads to the content of ref. That link need not name
// ref's own file: a live Kubernetes upgrade leaves an unchanged extension linked
// into the previous generation.
func payloadActive(root string, mounted []generation.MountedExtension, ref generation.ExtensionRef) bool {
	for _, extension := range mounted {
		if extension.Ref.ActivationPath == ref.ActivationPath {
			active, err := extensionmount.Active(root, extension)
			return err == nil && active
		}
	}
	link := filepath.Join(filepath.Clean(root), strings.TrimPrefix(ref.ActivationPath, "/"))
	target, err := os.Readlink(link)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(filepath.Join(filepath.Clean(root), target))
	return err == nil && digestStatusBytes(data) == "sha256:"+ref.SHA256
}

func extensionActivationState(root string, spec generation.GenerationSpec, mounted []generation.MountedExtension, extension manifest.SystemExtension) string {
	if len(extension.Payloads) == 0 {
		return "inactive"
	}
	for _, payload := range extension.Payloads {
		ref, ok := extensionPayloadRef(spec, payload)
		if !ok || !payloadActive(root, mounted, ref) {
			return "inactive"
		}
	}
	return "active"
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

func extensionPayloadStatus(root string, current, desired generation.GenerationSpec, mounted []generation.MountedExtension, extension manifest.SystemExtension) []*agentapi.SystemExtensionPayloadStatus {
	out := make([]*agentapi.SystemExtensionPayloadStatus, 0, len(extension.Payloads))
	for _, payload := range extension.Payloads {
		_, selected := extensionPayloadRef(desired, payload)
		currentRef, activeSelected := extensionPayloadRef(current, payload)
		active := activeSelected && payloadActive(root, mounted, currentRef)
		// Only paths that exist on the node are reported: those of the running
		// generation's payload, once it is in effect.
		var activationPath, mountPath string
		if active {
			i := slices.IndexFunc(mounted, func(extension generation.MountedExtension) bool {
				return extension.Ref.ActivationPath == currentRef.ActivationPath
			})
			if i >= 0 {
				mountPath = extensionmount.MountPoint(mounted[i])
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
