package configbundle

import (
	"context"
	"fmt"
	"slices"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

func resolveSystemExtensionBundles(ctx context.Context, source SourceConfig, planning PlanningInputs, fetch func(context.Context, systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error)) (SourceConfig, map[string]systemextensionbundle.Resolved, error) {
	if fetch == nil {
		fetch = systemextensionbundle.Resolve
	}
	// Merge before acquisition: removed or overridden defaults must not require
	// artifacts, and each node resolves against its own runtime identity.
	bundles := make(map[string]systemextensionbundle.Resolved)
	cache := make(map[systemextensionbundle.ResolveRequest]systemextensionbundle.Resolved)
	resolve := func(ctx context.Context, request systemextensionbundle.ResolveRequest) (systemextensionbundle.Resolved, error) {
		request.LayoutURL = planning.ExtensionLayoutURLs[request.Reference]
		if bundle, ok := cache[request]; ok {
			return bundle, nil
		}
		bundle, err := fetch(ctx, request)
		if err == nil {
			cache[request] = bundle
			bundles[request.Reference] = bundle
		}
		return bundle, err
	}
	for i := range source.Spec.Nodes {
		node := &source.Spec.Nodes[i]
		if len(planning.Nodes) > 0 && !slices.Contains(planning.Nodes, node.Name) {
			node.SystemExtensions = supplied([]SourceSystemExtension{})
			continue
		}
		entries, err := mergeSourceSystemExtensions(source.Spec.Defaults.SystemExtensions, node.SystemExtensions)
		if err != nil {
			return SourceConfig{}, nil, err
		}
		values, _ := entries.Get()
		release := planning.KatlosImage.ExtensionRelease
		if perNode, ok := planning.ExtensionReleases[node.Name]; ok {
			release = &perNode
		}
		target := extensionTarget(planning.KatlosImage, release)
		for j := range values {
			desired, _, err := systemextensionbundle.ResolveSelection(ctx, target, release, lowerSystemExtension(values[j]), resolve)
			if err != nil {
				return SourceConfig{}, nil, fmt.Errorf("node %q system extension %q: %w", node.Name, values[j].repository(), err)
			}
			values[j].resolved = &desired
		}
		node.SystemExtensions = supplied(values)
	}
	source.Spec.Defaults.SystemExtensions = Optional[[]SourceSystemExtension]{}
	return source, bundles, nil
}

func verifyEmbeddedExtensionSelections(archive ociArchive, records []SystemExtensionBundleRecord, install manifest.Manifest) error {
	target := extensionTarget(install.KatlosImage, install.KatlosImage.ExtensionRelease)
	for _, extension := range install.Node.SystemExtensions {
		if extension.State == manifest.SystemExtensionAbsent {
			continue
		}
		data, err := embeddedBundleManifest(archive, records, extension)
		if err != nil {
			return err
		}
		if err := systemextensionbundle.VerifyEmbeddedSelection(data, extension, target); err != nil {
			return fmt.Errorf("system extension %q: %w", extension.Repository(), err)
		}
	}
	return nil
}

func embeddedBundleManifest(archive ociArchive, records []SystemExtensionBundleRecord, extension manifest.SystemExtension) ([]byte, error) {
	index := slices.IndexFunc(records, func(record SystemExtensionBundleRecord) bool {
		return record.OCIManifestDigest == extension.OCIManifestDigest && record.BundleManifestDigest == extension.BundleManifestDigest
	})
	if index < 0 {
		return nil, fmt.Errorf("system extension %q has no embedded bundle manifest for the selected digests", extension.Repository())
	}
	descriptor := records[index].BundleManifest
	if descriptor.Digest != extension.BundleManifestDigest {
		return nil, fmt.Errorf("system extension %q embedded manifest digest does not match the selected digest", extension.Repository())
	}
	data, err := archive.descriptorData(descriptor)
	if err != nil {
		return nil, fmt.Errorf("read system extension %q embedded manifest: %w", extension.Repository(), err)
	}
	return data, nil
}

func extensionTarget(image manifest.KatlosImage, release *extensionrelease.Manifest) extensionrelease.Target {
	if release != nil {
		return release.Target
	}
	return extensionrelease.Target{Version: image.Version, Architecture: image.Architecture, RuntimeInterface: image.RuntimeInterface}
}
