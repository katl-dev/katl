package main

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/katl-dev/katl/internal/installer/configapply"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// configPlanChange is one planned configuration change as the operator sees it.
// It carries names and change kinds only, never file contents or secret values.
type configPlanChange struct {
	Group    string           `json:"group"`
	Domain   string           `json:"domain"`
	Apply    string           `json:"apply"`
	Sets     []string         `json:"sets,omitempty"`
	Paths    []configPlanPath `json:"paths,omitempty"`
	Effects  []string         `json:"effects,omitempty"`
	Conflict bool             `json:"conflict,omitempty"`
}

type configPlanPath struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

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

// configPlanChanges renders the planner's per-domain actions. acceptedMode is
// the node's overall apply mode; a kubeadm domain applies through a separate
// component operation whatever that mode is.
func configPlanChanges(actions []*agentapi.ConfigApplyDomainAction, acceptedMode string) []configPlanChange {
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
	return changes
}

// markPlanConflict flags the changes that make the node refuse a next-boot
// plan: Kubernetes configuration cannot be applied online beside a staged
// change. It returns the refusal, which names the conflicting changes and the
// commands that stage them separately.
func markPlanConflict(node string, changes []configPlanChange, configPath string) error {
	var host, kube []string
	for i := range changes {
		switch changes[i].Group {
		case planGroupKubernetes:
			if changes[i].Domain == configapply.DomainKubeadmConfig || changes[i].Domain == configapply.DomainSelectedKubeadmConfig {
				changes[i].Conflict = true
				kube = append(kube, changes[i].Domain)
			}
		default:
			changes[i].Conflict = true
			host = append(host, changes[i].Domain)
		}
	}
	return fmt.Errorf("node %s requires next-boot mode for %s, which cannot be applied together with Kubernetes configuration (%s). "+
		"Stage them separately: remove the Kubernetes configuration edits from %s, run 'katlctl cluster apply --config %s --node %s --mode next-boot', "+
		"reboot with 'katlctl node reboot %s --config %s', then restore the Kubernetes configuration edits and run 'katlctl cluster apply --config %s --node %s'",
		node, strings.Join(host, ", "), strings.Join(kube, ", "), configPath, configPath, node, node, configPath, configPath, node)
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
		if change.Conflict {
			marker = "  [conflict: staged changes and Kubernetes configuration cannot apply together]"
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
