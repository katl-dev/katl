package kubernetesrelease

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/katl-dev/katl/internal/installer/artifact"
	"github.com/katl-dev/katl/internal/installer/sysextcatalog"
)

// The frozen form of a katl-runtime-1 bundle, as KatlOS 2027.1.1 reads it.
// These are spelled here rather than taken from the writer or the current
// reader, so that changing either cannot change what may be published.
const frozenRuntimeInterface = "katl-runtime-1"

var frozenLayers = map[string]string{
	"systemd-sysext":     "application/vnd.katl.sysext.raw.v1",
	"sysext-metadata":    "application/vnd.katl.kubernetes.sysext.metadata.v1+json",
	"package-provenance": "application/vnd.katl.package-provenance.v1+json",
	"catalog-fragment":   "application/vnd.katl.kubernetes.catalog.entry.v1+json",
}

// CheckStagedBundle holds a staged bundle and its sysext metadata to the form
// released nodes and katlctl accept.
func CheckStagedBundle(bundlePath, metadataPath string) error {
	var bundle sysextcatalog.KubernetesPayloadBundle
	if err := readJSON(bundlePath, &bundle); err != nil {
		return err
	}
	var metadata artifact.LocalMeta
	if err := readJSON(metadataPath, &metadata); err != nil {
		return err
	}

	var problems []error
	layers := append(append([]sysextcatalog.BundleDescriptor(nil), bundle.Payloads...), bundle.Metadata...)
	if len(layers) != len(frozenLayers) {
		problems = append(problems, fmt.Errorf("bundle has %d layers, want %d", len(layers), len(frozenLayers)))
	}
	seen := make(map[string]bool, len(layers))
	for _, layer := range layers {
		mediaType, known := frozenLayers[layer.Role]
		switch {
		case !known || seen[layer.Role]:
			problems = append(problems, fmt.Errorf("unexpected or repeated layer role %q", layer.Role))
		case layer.MediaType != mediaType:
			problems = append(problems, fmt.Errorf("layer %s has media type %q, want %q", layer.Role, layer.MediaType, mediaType))
		}
		seen[layer.Role] = true
	}
	if !slices.ContainsFunc(bundle.Signatures, func(signature sysextcatalog.BundleSignature) bool {
		return signature.Type == "unsigned-fixture"
	}) {
		problems = append(problems, errors.New("bundle has no unsigned-fixture marker"))
	}
	if !slices.Equal(bundle.SupportedRuntimeInterfaces, []string{frozenRuntimeInterface}) {
		problems = append(problems, fmt.Errorf("bundle supports runtime interfaces %q, want only %s", bundle.SupportedRuntimeInterfaces, frozenRuntimeInterface))
	}
	if metadata.CompatibleRuntime == nil || metadata.CompatibleRuntime.Interface != frozenRuntimeInterface {
		problems = append(problems, fmt.Errorf("sysext metadata has no compatible runtime %s", frozenRuntimeInterface))
	}
	if metadata.RuntimeInterface != "" && metadata.RuntimeInterface != frozenRuntimeInterface {
		problems = append(problems, fmt.Errorf("sysext metadata has runtime interface %q, want %s", metadata.RuntimeInterface, frozenRuntimeInterface))
	}
	return errors.Join(problems...)
}

func readJSON(name string, value any) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	return nil
}
