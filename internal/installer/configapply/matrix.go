package configapply

import (
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
)

const (
	DomainGenerationRetention           = "generation-retention"
	DomainNodeIdentity                  = "node-identity"
	DomainResolved                      = "resolved"
	DomainModulesLoad                   = "modules-load"
	DomainTmpfiles                      = "tmpfiles"
	DomainMountUnits                    = "mount-units"
	DomainVolumes                       = "volumes"
	DomainKubeadmConfig                 = "kubeadm-config"
	DomainBootstrapNodeMetadata         = "bootstrap-node-metadata"
	DomainKubernetesNodeMetadata        = "kubernetes-node-metadata"
	DomainSSHOperatorAccess             = "ssh-operator-access"
	DomainSystemRole                    = "system-role"
	DomainSelectedKubeadmConfig         = "selected-kubeadm-config"
	DomainSelectedKubernetesSysext      = "selected-kubernetes-sysext"
	DomainKubeletNodeIdentity           = "kubelet-node-identity"
	DomainHostAccountPolicy             = "host-account-policy"
	DomainEtcKubernetes                 = "etc-kubernetes"
	DomainArbitraryEtc                  = "arbitrary-etc"
	DomainRootSelection                 = "root-selection"
	DomainSysextSelection               = "sysext-selection"
	DomainControlPlaneEndpointBootstrap = "control-plane-endpoint-bootstrap"
	DomainControlPlaneEndpointIdentity  = "control-plane-endpoint-identity"
	DomainControlPlaneEndpointVIP       = "control-plane-endpoint-vip"
	DomainHostConfiguration             = "host-configuration"
	DomainSystemExtensions              = "system-extensions"
	DomainSystemExtensionAdmission      = "system-extension-admission"
	DomainKernelCommandLine             = "kernel-command-line"
	DomainAPIProxy                      = "api-proxy"
)

const (
	ClassificationOnlineApplicable = "online-applicable"
	ClassificationStagedOnly       = "staged-only"
	ClassificationOperationOnly    = "operation-only"
	ClassificationRejected         = "rejected"
)

const (
	DecisionAccepted       = "accepted"
	DecisionStagedRequired = "staged-required"
	DecisionActionRequired = "action-required"
	DecisionRejected       = "rejected"
)

type Change struct {
	Domain            string
	LivePreflightOK   bool
	EndpointVIPImpact *EndpointVIPImpact
	Sets              []string
	Paths             []string
	PathKinds         map[string]string
	Effects           []generation.ConfigApplyEffect
	Message           string
	Warnings          []string
	// Notices describe planned effects in the accepted mode; Warnings apply
	// only to live activation.
	LiveNotices     []string
	NextBootNotices []string
}

type EndpointVIPImpact struct {
	MayInterruptEndpoint bool `json:"mayInterruptEndpoint"`
}

type Decision struct {
	RequestedMode  string
	AcceptedMode   string
	ChangedDomains []string
	Diagnostics    []Diagnostic
	Warnings       []string
	// ContainerdRuntimes holds the effective configuration of the runtime
	// handlers that the selected extensions define.
	ContainerdRuntimes []RuntimeField
}

type Diagnostic struct {
	Domain            string             `json:"domain"`
	Classification    string             `json:"classification"`
	Decision          string             `json:"decision"`
	RequiredOperation string             `json:"requiredOperation,omitempty"`
	Message           string             `json:"message,omitempty"`
	EndpointVIP       *EndpointVIPImpact `json:"endpointVIP,omitempty"`
	Sets              []string           `json:"sets,omitempty"`
	Paths             []string           `json:"paths,omitempty"`
}

type domainPolicy struct {
	Classification      string
	LivePreflight       bool
	NextBootAllowed     bool
	LiveRejectionReason string
	RequiredOperation   string
}

func Plan(requestedMode string, changes []Change) (Decision, error) {
	requestedMode, err := normalizeRequestedMode(requestedMode)
	if err != nil {
		return Decision{}, err
	}
	if len(changes) == 0 {
		return Decision{}, fmt.Errorf("config apply changes are required")
	}
	decision := Decision{RequestedMode: requestedMode}
	seen := make(map[string]struct{}, len(changes))
	needsNextBoot := false
	rejected := false
	for _, change := range changes {
		domain := strings.TrimSpace(change.Domain)
		if domain == "" {
			return Decision{}, fmt.Errorf("config apply domain is required")
		}
		if _, ok := seen[domain]; !ok {
			seen[domain] = struct{}{}
			decision.ChangedDomains = append(decision.ChangedDomains, domain)
		}
		policy, ok := domainPolicies[domain]
		if !ok {
			decision.Diagnostics = append(decision.Diagnostics, Diagnostic{
				Domain:         domain,
				Classification: ClassificationRejected,
				Decision:       DecisionRejected,
				Message:        "unknown configuration domain is not supported",
			})
			rejected = true
			continue
		}
		diagnostic := diagnosticForChange(requestedMode, change, policy)
		diagnostic.Sets = slices.Clone(change.Sets)
		diagnostic.Paths = slices.Clone(change.Paths)
		if change.Message != "" && diagnostic.Message == "" {
			diagnostic.Message = change.Message
		}
		switch diagnostic.Decision {
		case DecisionAccepted:
			if change.EndpointVIPImpact != nil {
				diagnostic.EndpointVIP = change.EndpointVIPImpact
				diagnostic.Message = endpointVIPImpactMessage(*change.EndpointVIPImpact)
				decision.Diagnostics = append(decision.Diagnostics, diagnostic)
			} else if change.Message != "" || len(change.Sets) != 0 || len(change.Paths) != 0 {
				decision.Diagnostics = append(decision.Diagnostics, diagnostic)
			}
		case DecisionActionRequired:
			needsNextBoot = true
			decision.Diagnostics = append(decision.Diagnostics, diagnostic)
		case DecisionStagedRequired:
			needsNextBoot = true
			if requestedMode != generation.ApplyModeAuto {
				decision.Diagnostics = append(decision.Diagnostics, diagnostic)
				rejected = true
			}
		default:
			decision.Diagnostics = append(decision.Diagnostics, diagnostic)
			rejected = true
		}
	}
	if rejected {
		decision.AcceptedMode = ""
		return decision, fmt.Errorf("config apply %s request rejected for %d domain(s)", requestedMode, len(decision.Diagnostics))
	}
	if requestedMode == generation.ApplyModeNextBoot || needsNextBoot {
		decision.AcceptedMode = generation.ApplyModeNextBoot
	} else {
		decision.AcceptedMode = generation.ApplyModeLive
		for _, change := range changes {
			for _, warning := range change.Warnings {
				if !slices.Contains(decision.Warnings, warning) {
					decision.Warnings = append(decision.Warnings, warning)
				}
			}
		}
	}
	for _, change := range changes {
		notices := change.NextBootNotices
		if decision.AcceptedMode == generation.ApplyModeLive {
			notices = change.LiveNotices
		}
		for _, notice := range notices {
			if !slices.Contains(decision.Warnings, notice) {
				decision.Warnings = append(decision.Warnings, notice)
			}
		}
	}
	return decision, nil
}

func endpointVIPImpactMessage(impact EndpointVIPImpact) string {
	if impact.MayInterruptEndpoint {
		return "this node temporarily releases its API VIP while endpoint configuration activates"
	}
	return ""
}

// HostUpgradeCarriesDomain reports whether an OS upgrade can stage a change to
// domain with the new generation. Other domains apply through their own
// workflow, and kernel-command-line is refused with its own guidance.
func HostUpgradeCarriesDomain(domain string) bool {
	switch domain {
	case DomainGenerationRetention, DomainSSHOperatorAccess, DomainSystemExtensions, DomainSystemExtensionAdmission,
		DomainHostConfiguration, DomainModulesLoad, DomainTmpfiles, DomainResolved, DomainAPIProxy:
		return true
	}
	return false
}

func DomainClassification(domain string) string {
	policy, ok := domainPolicies[strings.TrimSpace(domain)]
	if !ok {
		return ClassificationRejected
	}
	return policy.Classification
}

func diagnosticForChange(requestedMode string, change Change, policy domainPolicy) Diagnostic {
	domain := strings.TrimSpace(change.Domain)
	if requestedMode == generation.ApplyModeNextBoot {
		if policy.Classification == ClassificationOperationOnly {
			if policy.NextBootAllowed {
				return Diagnostic{
					Domain:            domain,
					Classification:    policy.Classification,
					Decision:          DecisionActionRequired,
					RequiredOperation: policy.RequiredOperation,
					Message:           requiredOperationMessage(policy),
				}
			}
			return Diagnostic{
				Domain:            domain,
				Classification:    policy.Classification,
				Decision:          DecisionRejected,
				RequiredOperation: policy.RequiredOperation,
				Message:           requiredOperationMessage(policy),
			}
		}
		if policy.NextBootAllowed {
			return Diagnostic{Domain: domain, Classification: policy.Classification, Decision: DecisionAccepted}
		}
		return Diagnostic{
			Domain:         domain,
			Classification: policy.Classification,
			Decision:       DecisionRejected,
			Message:        policy.LiveRejectionReason,
		}
	}
	switch policy.Classification {
	case ClassificationOnlineApplicable:
		if !policy.LivePreflight || change.LivePreflightOK {
			return Diagnostic{Domain: domain, Classification: policy.Classification, Decision: DecisionAccepted}
		}
		message := strings.TrimSpace(change.Message)
		if message == "" {
			message = "live preflight is required before this domain can apply online"
		}
		return Diagnostic{
			Domain:         domain,
			Classification: policy.Classification,
			Decision:       DecisionStagedRequired,
			Message:        message,
		}
	case ClassificationStagedOnly:
		return Diagnostic{
			Domain:         domain,
			Classification: policy.Classification,
			Decision:       DecisionStagedRequired,
			Message:        "domain is staged-only for normal runtime configuration apply",
		}
	case ClassificationOperationOnly:
		if requestedMode == generation.ApplyModeAuto && policy.NextBootAllowed {
			return Diagnostic{
				Domain:            domain,
				Classification:    policy.Classification,
				Decision:          DecisionActionRequired,
				RequiredOperation: policy.RequiredOperation,
				Message:           requiredOperationMessage(policy),
			}
		}
		return Diagnostic{
			Domain:            domain,
			Classification:    policy.Classification,
			Decision:          DecisionRejected,
			RequiredOperation: policy.RequiredOperation,
			Message:           requiredOperationMessage(policy),
		}
	default:
		return Diagnostic{
			Domain:         domain,
			Classification: policy.Classification,
			Decision:       DecisionRejected,
			Message:        policy.LiveRejectionReason,
		}
	}
}

func normalizeRequestedMode(mode string) (string, error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return generation.ApplyModeAuto, nil
	}
	switch strings.TrimSpace(mode) {
	case generation.ApplyModeAuto, generation.ApplyModeLive, generation.ApplyModeNextBoot:
		return mode, nil
	default:
		return "", fmt.Errorf("apply mode = %q, want %q, %q, or %q", mode, generation.ApplyModeAuto, generation.ApplyModeLive, generation.ApplyModeNextBoot)
	}
}

func requiredOperationMessage(policy domainPolicy) string {
	if strings.TrimSpace(policy.RequiredOperation) != "" {
		return "domain requires " + policy.RequiredOperation
	}
	return policy.LiveRejectionReason
}

var domainPolicies = map[string]domainPolicy{
	DomainResolved: {
		Classification:  ClassificationStagedOnly,
		NextBootAllowed: true,
	},
	DomainGenerationRetention: {Classification: ClassificationOnlineApplicable, NextBootAllowed: true},
	DomainHostConfiguration: {
		Classification:  ClassificationOnlineApplicable,
		LivePreflight:   true,
		NextBootAllowed: true,
	},
	DomainSystemExtensions: {
		Classification:  ClassificationOnlineApplicable,
		LivePreflight:   true,
		NextBootAllowed: true,
	},
	DomainSystemExtensionAdmission: {Classification: ClassificationOnlineApplicable, NextBootAllowed: true},
	DomainKernelCommandLine: {
		Classification:  ClassificationStagedOnly,
		NextBootAllowed: true,
	},
	DomainAPIProxy: {
		Classification:  ClassificationOnlineApplicable,
		NextBootAllowed: true,
	},
	DomainTmpfiles: {
		Classification:  ClassificationStagedOnly,
		NextBootAllowed: true,
	},
	DomainBootstrapNodeMetadata: {
		Classification:  ClassificationOnlineApplicable,
		NextBootAllowed: true,
	},
	DomainKubernetesNodeMetadata: {
		Classification:  ClassificationOnlineApplicable,
		NextBootAllowed: true,
	},
	DomainNodeIdentity: {
		Classification:  ClassificationStagedOnly,
		NextBootAllowed: true,
	},
	DomainModulesLoad: {
		Classification:  ClassificationStagedOnly,
		NextBootAllowed: true,
	},
	DomainMountUnits: {
		Classification:  ClassificationStagedOnly,
		NextBootAllowed: true,
	},
	DomainVolumes: {
		Classification:      ClassificationOnlineApplicable,
		NextBootAllowed:     false,
		LiveRejectionReason: "volume changes require live target discovery and preparation; use live or auto apply",
	},
	DomainSSHOperatorAccess: {
		Classification:  ClassificationStagedOnly,
		NextBootAllowed: true,
	},
	DomainKubeadmConfig: {
		Classification:    ClassificationOnlineApplicable,
		NextBootAllowed:   true,
		RequiredOperation: "kubeadm-aware operation",
	},
	DomainSystemRole: {
		Classification:      ClassificationOperationOnly,
		LiveRejectionReason: "systemRole changes require wipe-reinstall or an explicit lifecycle operation",
		RequiredOperation:   "wipe-reinstall",
	},
	DomainSelectedKubeadmConfig: {
		Classification:    ClassificationOnlineApplicable,
		NextBootAllowed:   true,
		RequiredOperation: "kubeadm-aware operation",
	},
	DomainSelectedKubernetesSysext: {
		Classification:      ClassificationOperationOnly,
		LiveRejectionReason: "selected Kubernetes sysext changes require an explicit update action",
		RequiredOperation:   "kubernetes-upgrade",
	},
	DomainKubeletNodeIdentity: {
		Classification:      ClassificationOperationOnly,
		LiveRejectionReason: "kubelet node identity changes are not live-applicable",
		RequiredOperation:   "wipe, reinstall, and node join",
	},
	DomainHostAccountPolicy: {
		Classification:      ClassificationRejected,
		LiveRejectionReason: "host account policy is not user-owned configuration",
	},
	DomainEtcKubernetes: {
		Classification:      ClassificationRejected,
		LiveRejectionReason: "/etc/kubernetes is kubeadm-owned mutable state",
	},
	DomainArbitraryEtc: {
		Classification:      ClassificationRejected,
		LiveRejectionReason: "arbitrary /etc paths are not supported configuration domains",
	},
	DomainRootSelection: {
		Classification:      ClassificationOperationOnly,
		LiveRejectionReason: "root selection changes require an explicit update action",
		RequiredOperation:   "host-upgrade",
	},
	DomainSysextSelection: {
		Classification:      ClassificationOperationOnly,
		LiveRejectionReason: "sysext selection changes require an explicit update action",
		RequiredOperation:   "host-upgrade",
	},
	DomainControlPlaneEndpointBootstrap: {
		Classification:  ClassificationStagedOnly,
		NextBootAllowed: true,
	},
	DomainControlPlaneEndpointIdentity: {
		Classification:      ClassificationOperationOnly,
		LiveRejectionReason: "initialized control-plane endpoint host, port, VIP, and ownership cannot change without a dedicated endpoint migration",
		RequiredOperation:   "control-plane-endpoint-migration (not yet supported)",
	},
	DomainControlPlaneEndpointVIP: {
		Classification:  ClassificationOnlineApplicable,
		NextBootAllowed: true,
	},
}
