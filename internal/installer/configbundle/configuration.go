package configbundle

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/installer/clusterplan"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

// ConfigurationPlan renders host intent without selecting extension artifacts.
// The node resolves selections against its current or upgrade-target runtime,
// keeping any manifest digest that admission pinned.
type ConfigurationPlan struct {
	ClusterName string
	Plan        clusterplan.Plan
	// NodeKubeadmConfigs holds, by node name, the kubeadm input that node
	// installs.
	NodeKubeadmConfigs        map[string]kubeadmconfig.NodeInput
	SystemExtensionSelections map[string][]systemextensionbundle.Selection
	// SystemExtensionAdmissions holds, by node name, the records for the pinned
	// bundle selections.
	SystemExtensionAdmissions map[string][]extensionprovenance.Record
	SystemExtensionReport     []ExtensionReportEntry
}

func PlanConfiguration(request BuildRequest) (ConfigurationPlan, error) {
	compiled, err := compileSource(request, true)
	if err != nil {
		return ConfigurationPlan{}, err
	}
	nodeConfigs := make(map[string]kubeadmconfig.NodeInput, len(compiled.plan.Nodes))
	for _, node := range compiled.plan.Nodes {
		ref := strings.TrimSpace(node.KubeadmConfig.Ref)
		if ref == "" {
			continue
		}
		input, err := nodeKubeadmConfig(node, compiled.kubeadmConfigs)
		if err != nil {
			return ConfigurationPlan{}, err
		}
		nodeConfigs[node.Name] = input
	}
	result := ConfigurationPlan{
		ClusterName:               compiled.source.Metadata.Name,
		Plan:                      compiled.plan,
		NodeKubeadmConfigs:        nodeConfigs,
		SystemExtensionSelections: compiled.selections,
	}
	if request.ExtensionAdmitter == nil {
		return result, nil
	}

	nodes := make([]admissionNode, 0, len(compiled.plan.Nodes))
	for _, node := range compiled.plan.Nodes {
		nodes = append(nodes, admissionNode{
			name:       node.Name,
			policy:     node.InstallManifest.Node.SystemExtensionPolicy,
			selections: compiled.selections[node.Name],
		})
	}
	ctx := request.Context
	if ctx == nil {
		ctx = context.Background()
	}
	admitted, err := admitExtensions(ctx, request.ExtensionAdmitter, nodes)
	if err != nil {
		return ConfigurationPlan{}, err
	}
	maps.Copy(result.SystemExtensionSelections, admitted.selections)
	result.SystemExtensionAdmissions = admitted.records
	result.SystemExtensionReport = admitted.report
	return result, nil
}

func configurationSelections(source SourceConfig) (SourceConfig, map[string][]systemextensionbundle.Selection, error) {
	selections := make(map[string][]systemextensionbundle.Selection, len(source.Spec.Nodes))
	for i := range source.Spec.Nodes {
		node := &source.Spec.Nodes[i]
		entries, err := mergeSourceSystemExtensions(source.Spec.Defaults.SystemExtensions, node.SystemExtensions)
		if err != nil {
			return SourceConfig{}, nil, fmt.Errorf("node %q: %w", node.Name, err)
		}
		desired := lowerSystemExtensions(entries)
		if err := manifest.ValidateSystemExtensions(desired, true); err != nil {
			return SourceConfig{}, nil, fmt.Errorf("node %q: %w", node.Name, err)
		}
		selections[node.Name] = make([]systemextensionbundle.Selection, 0, len(desired))
		for _, selection := range desired {
			selections[node.Name] = append(selections[node.Name], systemextensionbundle.Selection{
				Release:       selection.Release,
				Bundle:        selection.Bundle,
				State:         selection.State,
				Configuration: selection.Configuration,
				Units:         selection.Units,
			})
		}
		node.SystemExtensions = Optional[[]SourceSystemExtension]{}
	}
	source.Spec.Defaults.SystemExtensions = Optional[[]SourceSystemExtension]{}
	return source, selections, nil
}
