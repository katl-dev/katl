package main

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/pflag"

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

// markUpgradeConflicts flags the changes the node refused to carry in an OS
// upgrade. The node names them, so they cannot disagree with its planner.
func markUpgradeConflicts(changes []configPlanChange, refused []string) {
	for i := range changes {
		changes[i].Conflict = slices.Contains(refused, changes[i].Domain)
	}
}

// refuseHostUpgradeConfig reports an upgrade whose configuration the node
// refused, with the planned changes, and returns the refusal. It names the
// commands that apply the OS upgrade and the configuration separately to node,
// the node the invocation resolved.
func refuseHostUpgradeConfig(report hostUpgradeReport, node string, opts hostUpgradeOptions, stdout, stderr io.Writer) error {
	report.Result = "refused"
	out := stdout
	if !opts.plan {
		out = stderr
	}
	if err := writeHostUpgradeReport(out, opts.output, report); err != nil {
		return err
	}
	upgrade := append([]string{"node", "upgrade", node}, opts.separateUpgrade...)
	apply := append([]string{"cluster", "apply", "--node", node}, opts.separateApply...)
	r := remedy{
		scope: "Upgrade the OS without the configuration, then apply the configuration",
		steps: []remedyStep{commandStep(upgrade...), commandStep(apply...)},
	}
	return &refusalError{
		remedy: r,
		message: fmt.Sprintf("node %s cannot apply %s during an OS upgrade. %s",
			report.Node, strings.Join(report.Plan.GetRefusedDomains(), ", "), r),
	}
}

// separateUpgradeArgs returns the flags of the two commands that replace
// 'node upgrade --apply-config', without their node: the upgrade keeps the
// flags this invocation set except the ones that select the combined plan, and
// the apply keeps those that cluster apply (applyFlags) also defines, so the
// printed command never carries a flag the target command rejects.
func separateUpgradeArgs(set, applyFlags *pflag.FlagSet, opts hostUpgradeOptions) (upgrade, apply []string) {
	set.Visit(func(flag *pflag.Flag) {
		args := []string{"--" + flag.Name}
		if flag.Value.Type() != "bool" {
			args = append(args, flag.Value.String())
		}
		switch flag.Name {
		case "apply-config", "plan", "node", "version":
			return
		}
		upgrade = append(upgrade, args...)
		if applyFlags.Lookup(flag.Name) != nil {
			apply = append(apply, args...)
		}
	})
	// A positional VERSION is not a flag.
	if opts.artifact == "" && opts.version != "" {
		upgrade = append(upgrade, "--version", opts.version)
	}
	return upgrade, apply
}
