package installer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configdomain"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

const (
	generatedConfextName = generation.GeneratedConfextName
	generatedConfextID   = "katlos"
)

type installGenerationRequest struct {
	TargetRoot        string
	Manifest          manifest.Manifest
	ExtraMounts       []generation.ExtraMountRequest
	KubeadmConfigs    map[string]kubeadmconfig.Plan
	NativeEtcFiles    []confext.NativeEtcFile
	KubernetesVersion string
	Record            generation.Record
	Chown             func(path string, uid int, gid int) error
}

type installGenerationResult struct {
	Tree   confext.GenerationTree
	Record generation.Record
}

func renderInstallGeneration(request installGenerationRequest) (installGenerationResult, error) {
	if strings.TrimSpace(request.TargetRoot) == "" {
		return installGenerationResult{}, fmt.Errorf("target root is required")
	}
	generationID, err := cleanInstallGenerationID(request.Record.GenerationID)
	if err != nil {
		return installGenerationResult{}, err
	}

	files := slices.Clone(request.NativeEtcFiles)
	if request.NativeEtcFiles == nil {
		kubeadm, err := nodeKubeadmInput(request.Manifest.Node, request.KubeadmConfigs)
		if err != nil {
			return installGenerationResult{}, err
		}
		files, err = configdomain.NativeEtcFiles(configdomain.RenderRequest{
			Manifest:           request.Manifest,
			Kubeadm:            kubeadm,
			KubernetesVersion:  firstNonEmpty(request.KubernetesVersion, selectedKubernetesPayloadVersion(request.Record)),
			DeferKubeadmInputs: true,
		})
		if err != nil {
			return installGenerationResult{}, err
		}
	}
	extraMountFiles, err := configapply.VolumeEtcFiles(request.ExtraMounts)
	if err != nil {
		return installGenerationResult{}, err
	}
	files = append(files, extraMountFiles...)

	release, err := confextRelease(request.Record)
	if err != nil {
		return installGenerationResult{}, err
	}
	generationsRoot := filepath.Join(filepath.Clean(request.TargetRoot), "var/lib/katl/generations")
	tree, err := confext.RenderGenerationTree(confext.GenerationTreeRequest{
		GenerationsRoot: generationsRoot,
		GenerationID:    generationID,
		Files:           files,
		Extension:       release,
		Chown:           request.Chown,
	})
	if err != nil {
		return installGenerationResult{}, err
	}
	digest, err := generation.DigestDirectory(tree.ConfextDir)
	if err != nil {
		return installGenerationResult{}, err
	}

	record := request.Record
	record.GenerationID = generationID
	record.Confexts = []generation.GeneratedConfext{{
		Name:           release.Name,
		Path:           generatedConfextRuntimePath(generationID),
		ActivationPath: "/run/confexts/" + release.Name,
		SHA256:         digest,
		Compatibility: generation.ConfextCompatibility{
			ID:           release.ID,
			VersionID:    release.VersionID,
			ConfextLevel: release.ConfextLevel,
		},
	}}
	if err := generation.ValidateRecord(record); err != nil {
		return installGenerationResult{}, err
	}

	return installGenerationResult{
		Tree:   tree,
		Record: record,
	}, nil
}

func confextRelease(record generation.Record) (confext.ExtensionRelease, error) {
	release := confext.ExtensionRelease{
		Name:         generatedConfextName,
		ID:           generatedConfextID,
		VersionID:    record.RuntimeVersion,
		ConfextLevel: 1,
	}
	if strings.TrimSpace(release.VersionID) == "" {
		return confext.ExtensionRelease{}, fmt.Errorf("runtime version is required for generated confext metadata")
	}
	return release, nil
}

func cleanInstallGenerationID(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("generation id is required")
	}
	if strings.TrimSpace(value) != value {
		return "", fmt.Errorf("generation id %q must not contain leading or trailing whitespace", value)
	}
	if strings.ContainsAny(value, `/\`) || value == "." || value == ".." || filepath.Clean(value) != value {
		return "", fmt.Errorf("generation id %q must be a single path segment", value)
	}
	return value, nil
}

func generatedConfextRuntimePath(generationID string) string {
	return filepath.Join("/var/lib/katl/generations", generationID, "confext")
}

func selectedKubernetesPayloadVersion(record generation.Record) string {
	for _, sysext := range record.Sysexts {
		if sysext.Name == "kubernetes" {
			return sysext.PayloadVersion
		}
	}
	return ""
}

func selectedKubernetesActivationPath(record generation.Record) string {
	for _, sysext := range record.Sysexts {
		if sysext.Name == "kubernetes" {
			return sysext.ActivationPath
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
