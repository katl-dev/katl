package main

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// configPlanChange is one planned configuration change as the operator sees it.
// It carries names and change kinds only, never file contents or secret values.
type configPlanChange struct {
	Group   string           `json:"group"`
	Domain  string           `json:"domain"`
	Apply   string           `json:"apply"`
	Sets    []string         `json:"sets,omitempty"`
	Paths   []configPlanPath `json:"paths,omitempty"`
	Effects []string         `json:"effects,omitempty"`
	// Step is 1 for what this apply stages and 2 for what the rerun after the
	// reboot applies. It is zero when the plan is a single step.
	Step int `json:"step,omitempty"`
	// Conflict marks a change the node refuses to carry in an OS upgrade.
	Conflict bool `json:"conflict,omitempty"`
}

type configPlanPath struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

const (
	// osUpgradeConflict explains why a change marked Conflict cannot proceed.
	osUpgradeConflict = "cannot apply during an OS upgrade"
)

const (
	planGroupHost       = "host configuration"
	planGroupKubernetes = "kubernetes"
	planGroupExtensions = "extensions"
	planGroupOther      = "other"
)

// planGroup is the operator-facing grouping of the planner's domains.
func planGroup(domain string) string {
	switch domain {
	case configapply.DomainHostConfiguration:
		return planGroupHost
	case configapply.DomainKubeadmConfig, configapply.DomainSelectedKubeadmConfig,
		configapply.DomainKubernetesNodeMetadata, configapply.DomainKubeletNodeIdentity,
		configapply.DomainSelectedKubernetesSysext:
		return planGroupKubernetes
	case configapply.DomainSystemExtensions, configapply.DomainSystemExtensionAdmission, configapply.DomainSysextSelection:
		return planGroupExtensions
	}
	return planGroupOther
}

// configPlanChanges renders the planner's per-domain actions, or the changed
// domains when the agent reports no actions. acceptedMode is
// the node's overall apply mode; a kubeadm domain applies through a separate
// component operation whatever that mode is.
func configPlanChanges(result *agentapi.ConfigValidationResult) []configPlanChange {
	acceptedMode := result.GetAcceptedApplyMode()
	actions := result.GetDomainActions()
	if len(actions) == 0 {
		// Agents before per-domain actions report only the changed domains.
		for _, domain := range result.GetChangedDomains() {
			action := &agentapi.ConfigApplyDomainAction{Domain: domain}
			if configapply.KubeadmOperationDomain(domain) {
				action.Action = "kubeadm-operation-required"
			}
			actions = append(actions, action)
		}
	}
	changes := make([]configPlanChange, 0, len(actions))
	for _, action := range actions {
		change := configPlanChange{
			Group:  planGroup(action.GetDomain()),
			Domain: action.GetDomain(),
			Apply:  acceptedMode,
			Sets:   action.GetSets(),
		}
		if action.GetAction() == "kubeadm-operation-required" {
			change.Apply = "kubeadm component operation"
		}
		for _, path := range action.GetPaths() {
			change.Paths = append(change.Paths, configPlanPath{Path: path, Kind: action.GetPathKinds()[path]})
		}
		for _, effect := range action.GetEffects() {
			change.Effects = append(change.Effects, strings.TrimSpace(effect.GetAction()+" "+effect.GetTarget()))
		}
		changes = append(changes, change)
	}
	sort.SliceStable(changes, func(i, j int) bool { return changes[i].Group < changes[j].Group })
	splitPlanSteps(changes, acceptedMode)
	return changes
}

// splitPlanSteps numbers the steps of a next-boot plan that also changes
// Kubernetes configuration. The host part is staged now. The kubeadm component
// operations run from the committed generation, so they wait for the rerun
// after the reboot.
func splitPlanSteps(changes []configPlanChange, acceptedMode string) {
	if acceptedMode != generation.ApplyModeNextBoot || !slices.ContainsFunc(changes, func(c configPlanChange) bool { return configapply.KubeadmOperationDomain(c.Domain) }) {
		return
	}
	for i := range changes {
		changes[i].Step = 1
		if configapply.KubeadmOperationDomain(changes[i].Domain) {
			changes[i].Step = 2
		}
	}
}

// pendingKubernetes reports whether any change waits for the rerun after the
// reboot.
func pendingKubernetes(plans []clusterConfigNodePlan) bool {
	return slices.ContainsFunc(plans, func(plan clusterConfigNodePlan) bool {
		return slices.ContainsFunc(plan.Changes, func(c configPlanChange) bool { return c.Step == 2 })
	})
}

func writeConfigPlanChanges(w io.Writer, changes []configPlanChange) error {
	group := ""
	for _, change := range changes {
		if change.Group != group {
			group = change.Group
			if _, err := fmt.Fprintf(w, "  %s:\n", group); err != nil {
				return err
			}
		}
		marker := ""
		switch {
		case change.Conflict:
			marker = "  [conflict: " + osUpgradeConflict + "]"
		case change.Step == 1:
			marker = "  [step 1: stage for next boot]"
		case change.Step == 2:
			marker = "  [step 2: after the reboot, on the next apply]"
		}
		if _, err := fmt.Fprintf(w, "    %s (%s)%s\n", change.Domain, change.Apply, marker); err != nil {
			return err
		}
		for _, set := range change.Sets {
			if _, err := fmt.Fprintf(w, "      set %s\n", set); err != nil {
				return err
			}
		}
		for _, path := range change.Paths {
			if _, err := fmt.Fprintf(w, "      %-8s %s\n", path.Kind, path.Path); err != nil {
				return err
			}
		}
		for _, effect := range change.Effects {
			if _, err := fmt.Fprintf(w, "      will %s\n", effect); err != nil {
				return err
			}
		}
	}
	return nil
}

// markUpgradeConflicts flags the changes an OS upgrade cannot carry and returns
// their domains.
func markUpgradeConflicts(changes []configPlanChange) []string {
	var domains []string
	for i := range changes {
		if !configapply.HostUpgradeCarriesDomain(changes[i].Domain) {
			changes[i].Conflict = true
			domains = append(domains, changes[i].Domain)
		}
	}
	return domains
}

// refuseHostUpgradeConfig reports an upgrade whose configuration the node
// refused, with the planned changes, and returns the refusal. It names the
// commands that apply the OS upgrade and the configuration separately.
func refuseHostUpgradeConfig(report hostUpgradeReport, opts hostUpgradeOptions, stdout, stderr io.Writer) error {
	report.Result = "refused"
	out := stdout
	if !opts.plan {
		out = stderr
	}
	conflicts := markUpgradeConflicts(configPlanChanges(&agentapi.ConfigValidationResult{AcceptedApplyMode: generation.ApplyModeNextBoot, DomainActions: report.Plan.GetDomainActions()}))
	if err := writeHostUpgradeReport(out, opts.output, report); err != nil {
		return err
	}
	config := opts.target.clusterConfigPath
	return fmt.Errorf("node %s cannot apply %s during an OS upgrade. "+
		"Upgrade without --apply-config with 'katlctl node upgrade %s --config %s --version %s', "+
		"then apply the configuration with 'katlctl cluster apply --config %s --node %s'",
		report.Node, strings.Join(conflicts, ", "), report.Node, config, opts.version, config, report.Node)
}
