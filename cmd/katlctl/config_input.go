package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

type katlConfigInput struct {
	Archive []byte
	Bundle  configbundle.Bundle
	Source  bool
}

type nodeConfigurationInput struct {
	Source      bool
	ClusterName string
	Inventory   inventory.Inventory
	Nodes       map[string]configapply.RenderNodeRequest
	// Extensions reports the admission of each selection in Nodes.
	Extensions []configbundle.ExtensionReportEntry
}

// loadNodeConfiguration reads ClusterConfig YAML or a compiled bundle. admitter
// pins and admits the bundle selections of ClusterConfig YAML; a caller that
// sends no node configuration passes nil.
func loadNodeConfiguration(ctx context.Context, path string, planning configbundle.PlanningInputs, admitter configbundle.ExtensionAdmitter) (nodeConfigurationInput, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nodeConfigurationInput{}, err
	}
	result := nodeConfigurationInput{Nodes: make(map[string]configapply.RenderNodeRequest)}
	if _, err := configbundle.DecodeSource(bytes.NewReader(data)); err == nil {
		compiled, err := configbundle.PlanConfiguration(configbundle.BuildRequest{
			Context:           ctx,
			SourcePath:        path,
			Planning:          planning,
			ExtensionAdmitter: admitter,
		})
		if err != nil {
			return nodeConfigurationInput{}, explainAdmissionError(err)
		}
		result.Extensions = compiled.SystemExtensionReport
		result.ClusterName = compiled.ClusterName
		result.Source = true
		result.Inventory = compiled.Plan.BootstrapInventory
		for _, node := range compiled.Plan.Nodes {
			selections := compiled.SystemExtensionSelections[node.Name]
			result.Nodes[node.Name] = configapply.RenderNodeRequest{
				NodeName:                  node.Name,
				Manifest:                  node.InstallManifest,
				Kubeadm:                   compiled.NodeKubeadmConfigs[node.Name],
				SourceID:                  compiled.ClusterName,
				SystemExtensionSelections: &selections,
				SystemExtensionAdmissions: compiled.SystemExtensionAdmissions[node.Name],
				APIProxy:                  node.APIProxy,
			}
		}
		return result, nil
	}
	loaded, err := loadKatlConfig(ctx, path, configBundleCreator, configbundle.PlanningInputs{}, nil, nil)
	if err != nil {
		return nodeConfigurationInput{}, err
	}
	result.ClusterName = loaded.Bundle.Manifest.ClusterName
	result.Inventory = loaded.Bundle.Manifest.Cluster.BootstrapInventory
	for _, node := range result.Inventory.Nodes {
		selected, err := configbundle.ReadSelectedNode(bytes.NewReader(loaded.Archive), configbundle.ReadOptions{
			NodeName:                node.Name,
			AllowMissingKatlosImage: true,
		})
		if err != nil {
			return nodeConfigurationInput{}, err
		}
		// An admitter marks a caller that sends node configuration. A bundle is
		// not admitted again, so the nodes it sends to are checked here.
		if admitter != nil && (len(planning.Nodes) == 0 || slices.Contains(planning.Nodes, node.Name)) {
			if err := systemextensionbundle.RequireAdmissions(selected.InstallManifest.Node, selected.Node.SystemExtensionAdmissions, selected.InstallManifest.KatlosImage.ExtensionRelease); err != nil {
				return nodeConfigurationInput{}, fmt.Errorf("node %s: %w; no node was changed. Apply the original ClusterConfig with the current katlctl", node.Name, err)
			}
		}
		var kubeadm kubeadmconfig.NodeInput
		if ref := selected.InstallManifest.Node.Kubernetes.Kubeadm.ConfigRef; ref != "" {
			plan, ok := selected.KubeadmConfigs[ref]
			if !ok {
				return nodeConfigurationInput{}, fmt.Errorf("node %s kubeadm config %q was not resolved", node.Name, ref)
			}
			kubeadm, err = kubeadmconfig.ForNode(plan, selected.InstallManifest.Node)
			if err != nil {
				return nodeConfigurationInput{}, fmt.Errorf("node %s kubeadm config %q: %w", node.Name, ref, err)
			}
		}
		result.Nodes[node.Name] = configapply.RenderNodeRequest{
			NodeName:                  node.Name,
			Manifest:                  selected.InstallManifest,
			Kubeadm:                   kubeadm,
			SourceID:                  result.ClusterName,
			SystemExtensionPayloads:   configApplySystemExtensionPayloads(selected.SystemExtensionPayloads),
			SystemExtensionAdmissions: selected.Node.SystemExtensionAdmissions,
			APIProxy:                  selected.NodeMaterial.APIProxy,
		}
	}
	return result, nil
}

// explainAdmissionError names the remedy for an admission that --timeout cut
// short.
func explainAdmissionError(err error) error {
	var incomplete *configbundle.IncompleteAdmissionError
	if errors.As(err, &incomplete) && errors.Is(incomplete, context.DeadlineExceeded) {
		return fmt.Errorf("admission of %s did not finish within --timeout; no node was changed. Rerun with a longer --timeout.", incomplete.Reference)
	}
	return err
}

// loadKatlConfig returns path as a config bundle, compiling ClusterConfig YAML.
// admitter admits the bundle selections of the YAML before they are fetched.
func loadKatlConfig(ctx context.Context, path, createdBy string, planning configbundle.PlanningInputs, admitter configbundle.ExtensionAdmitter, stderr io.Writer) (katlConfigInput, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return katlConfigInput{}, fmt.Errorf("--config is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return katlConfigInput{}, fmt.Errorf("read --config %s: %w", path, err)
	}

	_, sourceErr := configbundle.DecodeSource(bytes.NewReader(data))
	if sourceErr == nil {
		archive, result, err := configbundle.BuildArchive(configbundle.BuildRequest{
			Context:           ctx,
			SourcePath:        path,
			KatlctlVersion:    version,
			KatlctlCommit:     commit,
			CreatedBy:         createdBy,
			Planning:          planning,
			ExtensionAdmitter: admitter,

			ResolveSystemExtension: fetchExtension,
		})
		if err != nil {
			return katlConfigInput{}, fmt.Errorf("compile --config %s: %w", path, explainAdmissionError(err))
		}
		bundle, err := configbundle.ReadBundle(bytes.NewReader(archive), result.Digest)
		if err != nil {
			return katlConfigInput{}, fmt.Errorf("read compiled --config %s: %w", path, err)
		}
		if err := writeCompilationWarnings(stderr, result.Warnings); err != nil {
			return katlConfigInput{}, err
		}
		return katlConfigInput{Archive: archive, Bundle: bundle, Source: true}, nil
	}

	bundle, bundleErr := configbundle.ReadBundle(bytes.NewReader(data), "")
	if bundleErr != nil {
		return katlConfigInput{}, fmt.Errorf("read --config %s as ClusterConfig YAML or Katl config bundle: YAML: %v; bundle: %w", path, sourceErr, bundleErr)
	}
	return katlConfigInput{Archive: data, Bundle: bundle}, nil
}

func writeCompilationWarnings(stderr io.Writer, warnings []configbundle.CompilationWarning) error {
	if stderr == nil {
		return nil
	}
	for _, warning := range warnings {
		if _, err := fmt.Fprintf(stderr, "warning: %s (node %s): %s\n", warning.Path, warning.Node, warning.Message); err != nil {
			return err
		}
		if warning.SuggestedValue != "" {
			if _, err := fmt.Fprintf(stderr, "  suggested value: %s\n", warning.SuggestedValue); err != nil {
				return err
			}
		}
	}
	return nil
}
