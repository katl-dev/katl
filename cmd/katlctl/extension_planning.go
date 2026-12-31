package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

func sourceHasSystemExtensions(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	source, err := configbundle.DecodeSource(bytes.NewReader(data))
	if err != nil {
		return false, nil // A compiled bundle already records its selections.
	}
	defaults, _ := source.Spec.Defaults.SystemExtensions.Get()
	if len(defaults) > 0 {
		return true, nil
	}
	for _, node := range source.Spec.Nodes {
		entries, _ := node.SystemExtensions.Get()
		if len(entries) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// maxUpgradeConfigBytes leaves room in one message for the rest of the upgrade
// request.
var maxUpgradeConfigBytes = agentapi.MaxMessageBytes - 64<<10 // tests lower it

var errUpgradeConfigTooLarge = errors.New("the extension bundles in this upgrade are too large to send with --apply-config; upgrade without --apply-config, then run 'katlctl cluster apply --config CLUSTER.yaml'")

// renderUpgradeConfig renders the node's configuration for its OS upgrade. The
// target release prepares it without a network, so it carries the content of
// every selected bundle the node does not already hold.
func renderUpgradeConfig(ctx context.Context, path string, status *agentapi.NodeStatus, admitter configbundle.ExtensionAdmitter, progress io.Writer) ([]byte, []extensionPlanEntry, error) {
	node := status.GetInventoryNodeName()
	loaded, err := loadNodeConfiguration(ctx, path, configbundle.PlanningInputs{
		Nodes: []string{node},
	}, admitter)
	if err != nil {
		return nil, nil, err
	}
	render, ok := loaded.Nodes[node]
	if !ok {
		return nil, nil, fmt.Errorf("node %q is not in the selected configuration", node)
	}
	render.DesiredVersion = strconv.FormatInt(configApplyNow().UnixNano(), 10)
	render.ApplyMode = generation.ApplyModeNextBoot
	render.ForAgent(status.GetSupportedOperationKinds())
	if selections := render.SystemExtensionSelections; selections != nil {
		render.SystemExtensionBundles, err = unretainedBundles(ctx, *selections, status.GetSystemExtensions(), progress)
		if err != nil {
			return nil, nil, err
		}
	}
	document, err := configapply.RenderNodeConfigurationChange(render)
	if err != nil {
		return nil, nil, err
	}
	return document, extensionPlanEntries(loaded.Extensions, node, render.ExtensionAdmission), nil
}

// unretainedBundles downloads the content of each pinned bundle selection whose
// manifest the node does not report for that repository, keyed by reference.
func unretainedBundles(ctx context.Context, selections []systemextensionbundle.Selection, held []*agentapi.SystemExtensionStatus, progress io.Writer) (map[string]payloadbundle.Supplied, error) {
	bundles := make(map[string]payloadbundle.Supplied)
	for _, selection := range selections {
		if selection.Bundle == "" || selection.State == manifest.SystemExtensionAbsent {
			continue
		}
		named, err := payloadbundle.ParseReference(selection.Bundle)
		if err != nil {
			return nil, fmt.Errorf("system extension %q: %w", selection.Bundle, err)
		}
		manifestDigest := payloadbundle.ManifestDigest(named)
		if slices.ContainsFunc(held, func(extension *agentapi.SystemExtensionStatus) bool {
			// A release selection is submitted by name, which is not a reference.
			previous, err := payloadbundle.ParseReference(extension.GetSubmittedReference())
			return err == nil && previous.Name() == named.Name() && extension.GetOciManifestDigest() == manifestDigest
		}) {
			continue
		}

		fmt.Fprintf(progress, "phase=extension-bundle repository=%s digest=%s status=downloading\n", named.Name(), manifestDigest)
		bundle, err := systemextensionbundle.Download(ctx, selection.Bundle, extensionRegistryClient)
		if err != nil {
			return nil, err
		}
		bundles[selection.Bundle] = bundle
	}
	return bundles, nil
}
