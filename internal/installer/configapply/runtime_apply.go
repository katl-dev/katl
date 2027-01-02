package configapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/apiproxy"
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/apivip"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/configdomain"
	"github.com/katl-dev/katl/internal/installer/controlplaneendpoint"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/kernelcmdline"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/targetfacts"
)

const (
	NodeConfigurationChangeAPIVersion = "katl.dev/v1alpha1"
	ConfigRequestAuditKind            = "ConfigRequestAudit"
	ConfigRequestDecisionRecordType   = "katl.config-request.decision"
	configRequestDecisionVersion      = 1
)

var ErrNoChanges = errors.New("runtime configuration change has no supported changed domains; desired state already matches")

type TrustedBundleRequest struct {
	Root           string
	SourceID       string
	DesiredVersion string
	NodeName       string
	// Rerun is the command that a refusal tells the operator to run again.
	// Empty means cluster apply.
	Rerun                           string
	ApplyMode                       string
	GenerationID                    string
	CurrentManifest                 manifest.Manifest
	CurrentRecord                   generation.Record
	ClusterDefaults                 NodeOverlay
	SystemRoleOverrides             map[string]NodeOverlay
	NodeOverrides                   map[string]NodeOverlay
	KubeadmConfigs                  map[string]kubeadmconfig.Plan
	KubernetesVersion               string
	KubernetesActivationPath        string
	RuntimeKubernetesVersion        string
	RuntimeKubernetesActivationPath string
	KubernetesInitialized           bool
	KubeletRegistered               bool
	EndpointAdvertiserSysext        *generation.ExtensionRef
	SystemExtensionPayloads         []SystemExtensionPayload
	SystemExtensionAdmissions       []extensionprovenance.Record
	// TargetFacts reads the facts of the runtime that the applied generation
	// boots. It is nil for the running runtime.
	TargetFacts           func() (targetfacts.Facts, error)
	SystemExtensionPolicy *extensionprovenance.Policy
	Executor              *Executor
	// Unfinished is the generation the node uses although no apply finished it.
	// While it is set, only its own configuration can be applied.
	Unfinished          *UnfinishedGeneration
	VolumeBindings      []generation.VolumeBinding
	VolumeBindingsSet   bool
	SkipVolumeRendering bool
	Chown               func(path string, uid int, gid int) error
	Now                 func() time.Time

	// inlineKubeadmRefs names the KubeadmConfigs entries the request carried
	// inline, as opposed to installed input it inherited.
	inlineKubeadmRefs map[string]struct{}
}

// UnfinishedGeneration is a generation that an interrupted live apply left in
// use: its record and the configuration it was rendered from.
type UnfinishedGeneration struct {
	Record        generation.Record
	Configuration GenerationConfiguration
}

// UnfinishedApplyError refuses a configuration that differs from the one an
// interrupted live apply left in use.
type UnfinishedApplyError struct {
	NodeName   string
	Generation string
	Previous   string
}

func (e *UnfinishedApplyError) Error() string {
	return fmt.Sprintf("the node still uses generation %s, which an unfinished live apply left in use. Run that 'katlctl cluster apply' again with the same configuration, or run 'katlctl node reboot %s' to return to generation %s; then apply this configuration", e.Generation, e.NodeName, e.Previous)
}

// admitUnfinished refuses every configuration but the unfinished generation's
// own. Planning compares a request with the selected generation only, so any
// other configuration would leave in place what only the interrupted apply
// changed. merged, proxyFiles and changed are the request's result against the
// selected generation; a request that does not differ from it would never
// replace the unfinished one.
//
// The request must match both ways: merged into the unfinished generation it
// changes nothing, and merged into the selected one it yields the same
// configuration. A section the request omits is inherited from whichever it is
// merged into, so the first alone admits a subset of the interrupted apply.
func (request TrustedBundleRequest) admitUnfinished(merged manifest.Manifest, proxyFiles []confext.NativeEtcFile, changed bool) error {
	unfinished := request.Unfinished
	if unfinished == nil {
		return nil
	}
	refusal := &UnfinishedApplyError{
		NodeName:   request.NodeName,
		Generation: unfinished.Record.GenerationID,
		Previous:   request.CurrentRecord.GenerationID,
	}
	if !changed {
		return refusal
	}
	kubeadm, err := request.nodeKubeadmInput(merged)
	if err != nil {
		return fmt.Errorf("%w: %w", refusal, err)
	}
	wanted, err := GenerationConfiguration{Manifest: merged, Kubeadm: kubeadm}.files()
	if err != nil {
		return fmt.Errorf("%w: %w", refusal, err)
	}
	left, err := unfinished.Configuration.files()
	if err != nil {
		return fmt.Errorf("%w: %w", refusal, err)
	}
	request.CurrentManifest = unfinished.Configuration.Manifest
	request.CurrentRecord = unfinished.Record
	// Bindings follow from the volumes the manifest declares.
	request.VolumeBindingsSet = false
	leftProxy, _, err := apiProxyFiles(request, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", refusal, err)
	}
	if !reflect.DeepEqual(wanted, left) || !slices.Equal(proxyFiles, leftProxy) {
		return refusal
	}
	// KubeadmChanged was decided against the selected generation. The file
	// comparison above has already matched the kubeadm input.
	request.ClusterDefaults.KubeadmChanged = false
	request.SystemRoleOverrides = withoutKubeadmChange(request.SystemRoleOverrides)
	request.NodeOverrides = withoutKubeadmChange(request.NodeOverrides)
	_, _, _, _, err = mergeRuntimeConfig(request)
	switch {
	case errors.Is(err, ErrNoChanges):
		return nil
	case err != nil:
		return fmt.Errorf("%w: %w", refusal, err)
	}
	return refusal
}

// withoutKubeadmChange copies overlays, which the caller's request shares.
func withoutKubeadmChange(overlays map[string]NodeOverlay) map[string]NodeOverlay {
	out := maps.Clone(overlays)
	for name, overlay := range out {
		overlay.KubeadmChanged = false
		out[name] = overlay
	}
	return out
}

type NodeOverlay struct {
	ExternalEndpoint        *string
	GenerationRetention     *generation.Retention `json:"generationRetention,omitempty" yaml:"generationRetention,omitempty"`
	Identity                *IdentityOverlay
	SystemRole              string
	Kernel                  *manifest.KernelConfig
	HostConfiguration       *manifest.HostConfiguration
	TimeSync                *manifest.TimeSync
	SystemExtensions        *[]manifest.SystemExtension
	Volumes                 *[]manifest.Volume
	Kubernetes              *manifest.KubernetesConfig
	ControlPlaneEndpoint    *controlplaneendpoint.Config
	ControlPlaneEndpointSet bool
	UnsafeEtcFiles          []confext.NativeEtcFile
	APIProxy                *apiproxy.Config
	KubeadmChanged          bool
	LivePreflight           map[string]bool
	NodeLabels              map[string]string
	NodeTaints              []manifest.NodeTaint
}

type IdentityOverlay struct {
	Hostname       string   `json:"hostname,omitempty" yaml:"hostname,omitempty"`
	AuthorizedKeys []string `json:"authorizedKeys,omitempty" yaml:"authorizedKeys,omitempty"`
}

type TrustedBundleResult struct {
	Manifest     manifest.Manifest
	Files        []confext.NativeEtcFile
	Tree         confext.GenerationTree
	Plan         Result
	Status       generation.ConfigApplyStatus
	Outcome      Outcome
	Audit        ConfigRequestAudit
	MetadataPath string
	StatusPath   string
	AuditPath    string
	// Sysexts and BundledConfexts are the system extension images that the
	// change selects, as PlanTrustedBundle plans them.
	Sysexts         []generation.ExtensionRef
	BundledConfexts []generation.ExtensionRef
}

type ConfigRequestAudit struct {
	APIVersion          string                           `json:"apiVersion"`
	Kind                string                           `json:"kind"`
	SourceID            string                           `json:"sourceID"`
	DesiredVersion      string                           `json:"desiredVersion"`
	RequestDigest       string                           `json:"requestDigest"`
	RequestedApplyMode  string                           `json:"requestedApplyMode"`
	AcceptedApplyMode   string                           `json:"acceptedApplyMode,omitempty"`
	ChangedDomains      []string                         `json:"changedDomains,omitempty"`
	PreviousGeneration  string                           `json:"previousGenerationID,omitempty"`
	CandidateGeneration string                           `json:"candidateGenerationID,omitempty"`
	Decision            string                           `json:"decision"`
	Diagnostics         []Diagnostic                     `json:"diagnostics,omitempty"`
	Kubeadm             generation.KubeadmActionRequired `json:"kubeadm,omitempty"`
	FailureReason       string                           `json:"failureReason,omitempty"`
	UpdatedAt           time.Time                        `json:"updatedAt"`
}

func ApplyTrustedBundle(ctx context.Context, request TrustedBundleRequest) (_ TrustedBundleResult, retErr error) {
	if request.SkipVolumeRendering {
		return TrustedBundleResult{}, fmt.Errorf("volume rendering may only be skipped during hardware preflight")
	}
	if strings.TrimSpace(request.Root) == "" {
		return TrustedBundleResult{}, fmt.Errorf("runtime root is required")
	}
	sourceID, err := cleanAuditSegment("sourceID", request.SourceID)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	desiredVersion, err := cleanDesiredVersion(request.DesiredVersion)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	request.SourceID = sourceID
	request.DesiredVersion = desiredVersion
	if strings.TrimSpace(request.GenerationID) == "" {
		return TrustedBundleResult{}, fmt.Errorf("generation id is required")
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, generation.DiscardUnpublished(request.Root, request.GenerationID))
		}
	}()
	now := request.now()
	applyMode, err := normalizeRequestedMode(request.ApplyMode)
	if err != nil {
		audit := request.audit(sourceID, desiredVersion, DecisionRejected, nil, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	request.ApplyMode = applyMode
	if err := rejectRuntimeSelectionOverrides(request); err != nil {
		audit := request.audit(sourceID, desiredVersion, DecisionRejected, nil, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	replay, ok, err := request.checkFreshness(sourceID, desiredVersion, now)
	if err != nil {
		return replay, err
	}
	if ok {
		return replay, nil
	}
	merged, changes, unsafeFiles, proxyFiles, err := mergeRuntimeConfig(request)
	if err != nil {
		audit := request.audit(sourceID, desiredVersion, "", nil, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	if err := manifest.Validate(merged); err != nil {
		audit := request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	records, err := request.admitExtensions(merged.Node, request.SystemExtensionPayloads)
	if err != nil {
		audit := request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	extensions, err := request.planExtensionChange(merged.Node, records)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	extensions.applyTo(changes)
	matrixDecision, err := Plan(request.ApplyMode, changes)
	if err != nil {
		audit := request.audit(sourceID, desiredVersion, "", changes, matrixDecision.Diagnostics, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	extensions.explain(&matrixDecision)
	matrixDecision.Warnings = append(matrixDecision.Warnings, replacementWarnings(merged.Node, records.Extensions)...)
	plannedSysexts, _, err := PlanSystemExtensions(request.GenerationID, request.CurrentRecord.Root, request.CurrentRecord.ExtensionRelease, merged.Node.SystemExtensions, request.SystemExtensionPayloads)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	retainedSysexts, err := endpointAdvertiserSysexts(request, merged)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	indexes, err := PrepareModuleIndexes(ctx, ModuleIndexRequest{
		Root:         request.Root,
		GenerationID: request.GenerationID,
		Runtime:      request.CurrentRecord.Root,
		Release:      request.CurrentRecord.ExtensionRelease,
		Extensions:   merged.Node.SystemExtensions,
		Sysexts:      append(slices.Clone(retainedSysexts), plannedSysexts...),
		Materials:    request.SystemExtensionPayloads,
		WorkDir:      filepath.Join(request.Root, "var/lib/katl/artifacts/module-indexes"),
	})
	if err != nil {
		return TrustedBundleResult{}, fmt.Errorf("prepare selected module indexes: %w", err)
	}
	defer indexes.Close()
	// Validation already showed the warnings of this selection.
	if _, err := request.checkExtensionPaths(merged, records.Extensions, unsafeFiles, indexes); err != nil {
		audit := request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	kubeadm, err := request.nodeKubeadmInput(merged)
	if err != nil {
		audit := request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	files, err := configdomain.NativeEtcFiles(configdomain.RenderRequest{
		Manifest:                 merged,
		Kubeadm:                  kubeadm,
		KubernetesVersion:        runtimeKubernetesPayloadVersion(request),
		KubernetesActivationPath: runtimeKubernetesActivationPath(request),
	})
	if err != nil {
		audit := request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	volumeFiles, err := volumeMountNativeEtcFiles(merged.Install.Volumes, request.VolumeBindings)
	if err != nil {
		audit := request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	files = append(files, volumeFiles...)
	files = append(files, unsafeFiles...)
	files = append(files, proxyFiles...)
	audit := request.audit(sourceID, desiredVersion, DecisionAccepted, changes, matrixDecision.Diagnostics, nil, now)
	audit.CandidateGeneration = request.GenerationID
	audit.AcceptedApplyMode = matrixDecision.AcceptedMode
	auditPath, err := writeAudit(request.Root, sourceID, desiredVersion, audit)
	if err != nil {
		return TrustedBundleResult{Manifest: merged, Files: files, Audit: audit}, err
	}
	release, err := confextReleaseFromCurrent(request.CurrentRecord)
	if err != nil {
		audit = request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		audit.CandidateGeneration = request.GenerationID
		audit.AcceptedApplyMode = matrixDecision.AcceptedMode
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Files: files, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	tree, err := confext.RenderGenerationTree(confext.GenerationTreeRequest{
		GenerationsRoot: filepath.Join(filepath.Clean(request.Root), strings.TrimPrefix(generation.GenerationRecordsDir, "/")),
		GenerationID:    request.GenerationID,
		Files:           files,
		Extension:       release,
		Chown:           request.Chown,
	})
	if err != nil {
		audit = request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		audit.CandidateGeneration = request.GenerationID
		audit.AcceptedApplyMode = matrixDecision.AcceptedMode
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Files: files, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	digest, err := generation.DigestDirectory(tree.ConfextDir)
	if err != nil {
		audit = request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		audit.CandidateGeneration = request.GenerationID
		audit.AcceptedApplyMode = matrixDecision.AcceptedMode
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Files: files, Tree: tree, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	if err := WriteGenerationConfiguration(request.Root, request.GenerationID, GenerationConfiguration{
		Manifest: merged, Kubeadm: kubeadm,
	}); err != nil {
		audit = request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		audit.CandidateGeneration = request.GenerationID
		audit.AcceptedApplyMode = matrixDecision.AcceptedMode
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Files: files, Tree: tree, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	userSysexts, bundledConfexts, err := MaterializeSystemExtensions(request.Root, request.GenerationID, request.CurrentRecord.Root, request.CurrentRecord.ExtensionRelease, merged.Node.SystemExtensions, request.SystemExtensionPayloads)
	if err != nil {
		audit = request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		audit.CandidateGeneration = request.GenerationID
		audit.AcceptedApplyMode = matrixDecision.AcceptedMode
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Files: files, Tree: tree, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	if err := indexes.Materialize(request.Root); err != nil {
		return TrustedBundleResult{}, err
	}
	desiredSysexts := append(retainedSysexts, userSysexts...)
	if indexes.Path != "" {
		desiredSysexts = append(desiredSysexts, indexes.Ref)
	}
	sysexts, err := materializeSysexts(request.Root, request.GenerationID, desiredSysexts)
	if err != nil {
		audit = request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		audit.CandidateGeneration = request.GenerationID
		audit.AcceptedApplyMode = matrixDecision.AcceptedMode
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Files: files, Tree: tree, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	plan, err := PlanChange(request.CurrentRecord, NodeConfigurationChange{
		APIVersion:      NodeConfigurationChangeAPIVersion,
		Kind:            NodeConfigurationChangeKind,
		GenerationID:    request.GenerationID,
		SourceDigest:    requestDigest(request),
		Apply:           Apply{Mode: request.ApplyMode},
		Changes:         changes,
		Sysexts:         sysexts,
		BundledConfexts: bundledConfexts,
		GeneratedConfext: generation.GeneratedConfext{
			Name:           release.Name,
			Path:           filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, request.GenerationID, "confext")),
			ActivationPath: "/run/confexts/" + release.Name,
			SHA256:         digest,
			Compatibility: generation.ConfextCompatibility{
				ID:           release.ID,
				VersionID:    release.VersionID,
				ConfextLevel: release.ConfextLevel,
			},
		},
		Kubeadm:     request.kubeadmActionRequired(changes),
		RequestedAt: now,
		KernelCommandLine: kernelcmdline.ReplaceConfigured(
			request.CurrentRecord.KernelCommandLine,
			request.CurrentRecord.ConfiguredKernelCommandLine,
			merged.Node.Kernel.CommandLine,
		),
		ConfiguredKernelCommandLine:    slices.Clone(merged.Node.Kernel.CommandLine),
		ConfiguredKernelCommandLineSet: true,
		VolumeBindings:                 slices.Clone(request.VolumeBindings),
		VolumeBindingsSet:              request.VolumeBindingsSet,
	})
	if err != nil {
		audit = request.audit(sourceID, desiredVersion, "", changes, nil, err, now)
		audit.CandidateGeneration = request.GenerationID
		audit.AcceptedApplyMode = matrixDecision.AcceptedMode
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Manifest: merged, Files: files, Tree: tree, Audit: audit, AuditPath: auditPath}, joinAuditError(err, auditErr)
	}
	metadataPath, err := generation.MetadataPath(request.Root, plan.GenerationRecord.GenerationID)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	spec := generation.SpecFromRecord(plan.GenerationRecord)
	generationStatus, err := generation.NewGenerationStatus(spec, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown, plan.GenerationRecord.CreatedAt)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	records, err = generation.AttachLayers(ctx, request.Root, spec, records, indexes.Generated())
	if err != nil {
		return TrustedBundleResult{}, err
	}
	if err := generation.WriteGeneration(request.Root, spec, generationStatus, records); err != nil {
		return TrustedBundleResult{}, err
	}
	statusPath, err := generation.ConfigApplyStatusPath(request.Root, plan.GenerationRecord.GenerationID)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	status := plan.Status
	status, err = generation.MarkConfigApplyPhase(status, initialPhase(plan.Decision.AcceptedMode), now)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	if err := generation.WriteConfigApplyStatus(statusPath, status); err != nil {
		return TrustedBundleResult{}, err
	}
	var outcome Outcome
	if plan.Decision.AcceptedMode == generation.ApplyModeLive {
		if request.Executor == nil {
			return TrustedBundleResult{}, fmt.Errorf("live apply executor is required")
		}
		executor := *request.Executor
		if strings.TrimSpace(executor.Root) == "" {
			executor.Root = request.Root
		}
		executor.StatusPath = statusPath
		if containsChangeDomain(changes, DomainHostConfiguration) {
			replaced, err := request.replacements()
			if err != nil {
				return TrustedBundleResult{}, err
			}
			hostPlan := planHostConfigurationChange(runningHostConfiguration(request.CurrentManifest.Node, replaced), runningHostConfiguration(merged.Node, replaced), request.Root)
			hostPlan.netdevs.protected = protectedNetworkEndpoints(request.CurrentManifest.Node, merged.Node, executor.ManagementAddress)
			executor.HostConfiguration = &hostPlan
		}
		if containsChangeDomain(changes, DomainSystemExtensions) {
			executor.Extensions = &ExtensionSwitch{From: request.CurrentRecord.GenerationID, To: plan.GenerationRecord.GenerationID}
		}
		status, outcome, err = executor.ExecuteLive(ctx, plan)
		if err != nil {
			audit := request.audit(sourceID, desiredVersion, generation.ConfigApplyActionFailed, changes, nil, err, now)
			audit.CandidateGeneration = plan.GenerationRecord.GenerationID
			audit.AcceptedApplyMode = plan.Decision.AcceptedMode
			auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
			return TrustedBundleResult{
				Manifest:     merged,
				Files:        files,
				Tree:         tree,
				Plan:         plan,
				Status:       status,
				Outcome:      outcome,
				Audit:        audit,
				MetadataPath: metadataPath,
				StatusPath:   statusPath,
				AuditPath:    auditPath,
			}, joinAuditError(err, auditErr)
		}
	}
	return TrustedBundleResult{
		Manifest:     merged,
		Files:        files,
		Tree:         tree,
		Plan:         plan,
		Status:       status,
		Outcome:      outcome,
		Audit:        audit,
		MetadataPath: metadataPath,
		StatusPath:   statusPath,
		AuditPath:    auditPath,
	}, nil
}

func endpointAdvertiserSysexts(request TrustedBundleRequest, desired manifest.Manifest) ([]generation.ExtensionRef, error) {
	refs := make([]generation.ExtensionRef, 0, len(request.CurrentRecord.Sysexts)+1)
	var current *generation.ExtensionRef
	for _, ref := range request.CurrentRecord.Sysexts {
		if ref.Compatibility.ModuleIndexes != nil {
			continue
		}
		if userSystemExtensionRef(request.CurrentManifest.Node.SystemExtensions, ref) {
			continue
		}
		if ref.Name == "endpoint-advertiser" {
			candidate := ref
			current = &candidate
			continue
		}
		refs = append(refs, ref)
	}
	if desired.Node.ControlPlaneEndpoint == nil {
		return refs, nil
	}
	if current != nil {
		return append(refs, *current), nil
	}
	if request.EndpointAdvertiserSysext == nil {
		return nil, fmt.Errorf("managed control-plane endpoint requires the endpoint advertiser artifact retained during installation; reinstall this pre-bootstrap node with current KatlOS media")
	}
	return append(refs, *request.EndpointAdvertiserSysext), nil
}

func userSystemExtensionRef(extensions []manifest.SystemExtension, ref generation.ExtensionRef) bool {
	for _, extension := range extensions {
		for _, payload := range extension.Payloads {
			if payload.Role == "systemd-sysext" && ref.ActivationPath == generation.DefaultExtensionsActivationDir+"/"+payload.Name {
				return true
			}
		}
	}
	return false
}

func confextReleaseFromCurrent(record generation.Record) (confext.ExtensionRelease, error) {
	for _, ref := range record.Confexts {
		if !generation.IsGeneratedConfextName(ref.Name) {
			continue
		}
		release := confext.ExtensionRelease{
			Name:         ref.Name,
			ID:           ref.Compatibility.ID,
			VersionID:    ref.Compatibility.VersionID,
			ConfextLevel: ref.Compatibility.ConfextLevel,
		}
		if strings.TrimSpace(release.ID) == "" || strings.TrimSpace(release.VersionID) == "" || release.ConfextLevel < 1 {
			return confext.ExtensionRelease{}, fmt.Errorf("current katl-node confext compatibility metadata is incomplete")
		}
		return release, nil
	}
	return confext.ExtensionRelease{}, fmt.Errorf("current katl-node confext compatibility metadata is required")
}

func PlanTrustedBundle(request TrustedBundleRequest) (TrustedBundleResult, error) {
	if strings.TrimSpace(request.Root) == "" {
		return TrustedBundleResult{}, fmt.Errorf("runtime root is required")
	}
	sourceID, err := cleanAuditSegment("sourceID", request.SourceID)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	desiredVersion, err := cleanDesiredVersion(request.DesiredVersion)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	request.SourceID = sourceID
	request.DesiredVersion = desiredVersion
	if strings.TrimSpace(request.GenerationID) == "" {
		return TrustedBundleResult{}, fmt.Errorf("generation id is required")
	}
	now := request.now()
	applyMode, err := normalizeRequestedMode(request.ApplyMode)
	if err != nil {
		return TrustedBundleResult{}, err
	}
	request.ApplyMode = applyMode
	if err := rejectRuntimeSelectionOverrides(request); err != nil {
		return TrustedBundleResult{}, err
	}
	merged, changes, unsafeFiles, proxyFiles, err := mergeRuntimeConfig(request)
	if err == nil || errors.Is(err, ErrNoChanges) {
		if refusal := request.admitUnfinished(merged, proxyFiles, err == nil); refusal != nil {
			return TrustedBundleResult{Manifest: merged}, refusal
		}
	}
	if err != nil {
		result := TrustedBundleResult{Manifest: merged}
		if errors.Is(err, ErrNoChanges) {
			// A registration-only inline edit changes no domain, so the warning
			// has to travel with the no-change result.
			if warning, warnErr := request.replacedRegistrationWarning(merged); warnErr == nil && warning != "" {
				result.Plan.Decision.Warnings = []string{warning}
			}
			// An unchanged selection is still part of the plan.
			result.Plan.Decision.Warnings = append(result.Plan.Decision.Warnings, request.unchangedLegacyWarnings(merged.Node)...)
		}
		return result, err
	}
	if err := manifest.Validate(merged); err != nil {
		return TrustedBundleResult{Manifest: merged}, err
	}
	records, err := request.admitExtensions(merged.Node, request.SystemExtensionPayloads)
	if err != nil {
		return TrustedBundleResult{Manifest: merged}, err
	}
	sysexts, bundledConfexts, err := PlanSystemExtensions(request.GenerationID, request.CurrentRecord.Root, request.CurrentRecord.ExtensionRelease, merged.Node.SystemExtensions, request.SystemExtensionPayloads)
	if err != nil {
		return TrustedBundleResult{Manifest: merged}, err
	}
	// The module indexes do not exist yet. A bundle cannot carry index files,
	// so they can only collide where apply authorizes them.
	pathWarnings, err := request.checkExtensionPaths(merged, records.Extensions, unsafeFiles, PreparedModuleIndexes{})
	if err != nil {
		return TrustedBundleResult{Manifest: merged}, err
	}
	extensions, err := request.planExtensionChange(merged.Node, records)
	if err != nil {
		return TrustedBundleResult{Manifest: merged}, err
	}
	extensions.applyTo(changes)
	matrixDecision, err := Plan(request.ApplyMode, changes)
	if err != nil {
		return TrustedBundleResult{
			Manifest: merged,
			Plan:     Result{Decision: matrixDecision},
		}, err
	}
	matrixDecision.Warnings = append(matrixDecision.Warnings, pathWarnings...)
	kubeadm, err := request.nodeKubeadmInput(merged)
	if err != nil {
		return TrustedBundleResult{Manifest: merged}, err
	}
	registrationWarning, err := request.replacedRegistrationWarning(merged)
	if err != nil {
		return TrustedBundleResult{Manifest: merged}, err
	}
	if registrationWarning != "" && !slices.Contains(matrixDecision.Warnings, registrationWarning) {
		matrixDecision.Warnings = append(matrixDecision.Warnings, registrationWarning)
	}
	extensions.explain(&matrixDecision)
	matrixDecision.Warnings = append(matrixDecision.Warnings, replacementWarnings(merged.Node, records.Extensions)...)
	matrixDecision.Warnings = append(matrixDecision.Warnings, request.legacyExtensionWarnings(merged.Node, records.Extensions)...)
	files, err := configdomain.NativeEtcFiles(configdomain.RenderRequest{
		Manifest:                 merged,
		Kubeadm:                  kubeadm,
		KubernetesVersion:        runtimeKubernetesPayloadVersion(request),
		KubernetesActivationPath: runtimeKubernetesActivationPath(request),
	})
	if err != nil {
		return TrustedBundleResult{Manifest: merged}, err
	}
	var volumeFiles []confext.NativeEtcFile
	if !request.SkipVolumeRendering {
		volumeFiles, err = volumeMountNativeEtcFiles(merged.Install.Volumes, request.VolumeBindings)
		if err != nil {
			return TrustedBundleResult{Manifest: merged}, err
		}
	}
	files = append(files, volumeFiles...)
	files = append(files, unsafeFiles...)
	files = append(files, proxyFiles...)
	status, err := generation.NewConfigApplyStatus(generation.ConfigApplyStatusRequest{
		GenerationID:       request.GenerationID,
		PreviousGeneration: request.CurrentRecord.GenerationID,
		RequestedApplyMode: matrixDecision.RequestedMode,
		AcceptedApplyMode:  matrixDecision.AcceptedMode,
		ChangedDomains:     matrixDecision.ChangedDomains,
		HealthState:        request.CurrentRecord.HealthState,
		Kubeadm:            request.kubeadmActionRequired(changes),
		UpdatedAt:          now,
	})
	if err != nil {
		return TrustedBundleResult{Manifest: merged, Files: files}, err
	}
	status.DomainActions = domainActions(matrixDecision.AcceptedMode, matrixDecision.ChangedDomains, changes...)
	if err := generation.ValidateConfigApplyStatus(status); err != nil {
		return TrustedBundleResult{Manifest: merged, Files: files}, err
	}
	return TrustedBundleResult{
		Manifest: merged,
		Files:    files,
		Plan: Result{
			Decision: matrixDecision,
			Status:   status,
		},
		Status:          status,
		Sysexts:         sysexts,
		BundledConfexts: bundledConfexts,
	}, nil
}

// DesiredManifest resolves the operator overlays without rendering a
// generation. Hardware-dependent callers use it to bind volume selectors to
// exact device identities before the final generation is planned.
func DesiredManifest(request TrustedBundleRequest) (manifest.Manifest, error) {
	merged, _, _, _, err := mergeRuntimeConfig(request)
	if err != nil && !errors.Is(err, ErrNoChanges) {
		return merged, err
	}
	if err := manifest.Validate(merged); err != nil {
		return merged, err
	}
	return merged, nil
}

// declaresSystemExtensions reports whether any overlay states the node's
// system extension set, as a full configuration request does and a
// kubeadm-only request does not.
func declaresSystemExtensions(overlays ...NodeOverlay) bool {
	for _, overlay := range overlays {
		if overlay.SystemExtensions != nil {
			return true
		}
	}
	return false
}

// mergeRuntimeConfig returns the desired manifest, what changes, the operator's
// arbitrary-etc files and the API proxy files that Katl renders.
func mergeRuntimeConfig(request TrustedBundleRequest) (manifest.Manifest, []Change, []confext.NativeEtcFile, []confext.NativeEtcFile, error) {
	merged := request.CurrentManifest
	replaced, err := request.replacements()
	if err != nil {
		return manifest.Manifest{}, nil, nil, nil, err
	}
	currentHostConfiguration := runningHostConfiguration(request.CurrentManifest.Node, replaced)
	domains := domainAccumulator{}
	var unsafeFiles []confext.NativeEtcFile
	if err := validateOverlay("clusterDefaults", request.ClusterDefaults); err != nil {
		return manifest.Manifest{}, nil, nil, nil, err
	}
	applyOverlay(&merged, request.ClusterDefaults, request.KubernetesInitialized, &domains, &unsafeFiles)
	roleOverlay := request.SystemRoleOverrides[merged.Node.SystemRole]
	if err := validateOverlay("systemRoleOverrides."+merged.Node.SystemRole, roleOverlay); err != nil {
		return manifest.Manifest{}, nil, nil, nil, err
	}
	applyOverlay(&merged, roleOverlay, request.KubernetesInitialized, &domains, &unsafeFiles)
	nodeOverlay := request.NodeOverrides[request.NodeName]
	for _, overlay := range []NodeOverlay{request.ClusterDefaults, roleOverlay, nodeOverlay} {
		if overlay.ExternalEndpoint == nil {
			continue
		}
		installed := request.CurrentManifest.Node.Bootstrap
		if installed == nil {
			return manifest.Manifest{}, nil, nil, nil, fmt.Errorf("changing an external worker endpoint requires reprovisioning the node")
		}
		current, currentErr := inventory.DecodeHostPort(installed.ControlPlaneEndpoint)
		desired, desiredErr := inventory.ParseHostPort(*overlay.ExternalEndpoint)
		if currentErr != nil || desiredErr != nil || !current.Equal(desired) {
			return manifest.Manifest{}, nil, nil, nil, fmt.Errorf("changing an external worker endpoint requires reprovisioning the node")
		}
	}
	if request.NodeName != "" {
		if err := validateOverlay("nodeOverrides."+request.NodeName, nodeOverlay); err != nil {
			return manifest.Manifest{}, nil, nil, nil, err
		}
		applyOverlay(&merged, nodeOverlay, request.KubernetesInitialized, &domains, &unsafeFiles)
		applyKubernetesMetadata(&merged, nodeOverlay, request.KubeletRegistered, &domains)
	}
	timeSync := merged.Node.TimeSync
	declaredTimeSync := false
	for _, overlay := range []NodeOverlay{request.ClusterDefaults, roleOverlay, nodeOverlay} {
		if overlay.TimeSync != nil {
			timeSync, declaredTimeSync = *overlay.TimeSync, true
		}
	}
	// A request that declares the extension set but no time setting means
	// systemd-timesyncd, as for the policy below.
	if !declaredTimeSync && declaresSystemExtensions(request.ClusterDefaults, roleOverlay, nodeOverlay) {
		timeSync = manifest.TimeSync{}
	}
	installedReplacers := merged.Node.Replacers()
	merged.Node.TimeSync = timeSync
	// A provider comes from an extension, so a change of provider takes effect
	// as that extension does.
	if !maps.Equal(installedReplacers, merged.Node.Replacers()) {
		domains.add(DomainSystemExtensions)
	}
	policy := request.SystemExtensionPolicy
	if policy == nil && declaresSystemExtensions(request.ClusterDefaults, roleOverlay, nodeOverlay) {
		// A request that declares the extension set but no policy means the
		// default policy, so dropping a policy from the configuration reverts
		// it. This agent advertises OperationKindExtensionAdmission, and
		// katlctl always sends such an agent a policy. Only katlctl builds
		// that predate the kind omit it, and those builds send no admission
		// records either, so nothing in their request depends on the
		// installed policy.
		policy = &extensionprovenance.Policy{Provenance: extensionprovenance.Report}
	}
	if policy != nil {
		currentDigest, err := merged.Node.SystemExtensionPolicy.Digest(extensionrelease.ValidateRepository)
		if err != nil {
			return manifest.Manifest{}, nil, nil, nil, fmt.Errorf("installed systemExtensionPolicy: %w", err)
		}
		desiredDigest, err := policy.Digest(extensionrelease.ValidateRepository)
		if err != nil {
			return manifest.Manifest{}, nil, nil, nil, fmt.Errorf("systemExtensionPolicy: %w", err)
		}
		if desiredDigest != currentDigest {
			merged.Node.SystemExtensionPolicy = *policy
			domains.add(DomainSystemExtensionAdmission)
		}
	}
	if err := systemextensionbundle.ValidateAdmissions(merged.Node, request.SystemExtensionAdmissions); err != nil {
		return manifest.Manifest{}, nil, nil, nil, err
	}
	if len(request.SystemExtensionAdmissions) != 0 {
		source, err := request.sourceGeneration()
		if err != nil {
			return manifest.Manifest{}, nil, nil, nil, err
		}
		candidate, err := systemextensionbundle.CandidateAdmissions(merged.Node, source, request.SystemExtensionAdmissions)
		if err != nil {
			return manifest.Manifest{}, nil, nil, nil, err
		}
		var current []extensionprovenance.Record
		if source.Records != nil {
			current = source.Records.Admissions
		}
		if !reflect.DeepEqual(extensionprovenance.NewRecords(current), extensionprovenance.NewRecords(candidate)) {
			domains.add(DomainSystemExtensionAdmission)
		}
	}
	// The recorded bootstrap address stays fixed when the workstation's
	// management address changes.
	currentKubernetesHost, err := request.CurrentManifest.Node.KubernetesHost()
	if err != nil {
		return manifest.Manifest{}, nil, nil, nil, fmt.Errorf("installed node kubernetes.address: %w", err)
	}
	desiredKubernetesHost, err := merged.Node.KubernetesHost()
	if err != nil {
		return manifest.Manifest{}, nil, nil, nil, fmt.Errorf("desired node kubernetes.address: %w", err)
	}
	if !currentKubernetesHost.Equal(desiredKubernetesHost) {
		domains.add(DomainKubeletNodeIdentity)
	}
	if len(domains.domains) == 0 {
		if request.VolumeBindingsSet && !volumeBindingsEqual(request.CurrentRecord.VolumeBindings, request.VolumeBindings) {
			domains.add(DomainVolumes)
		}
	}
	if len(domains.domains) == 0 {
		endpointDrifted, err := endpointRenderingDrifted(request, merged)
		if err != nil {
			return manifest.Manifest{}, nil, nil, nil, err
		}
		if endpointDrifted {
			domains.addEndpointVIP(EndpointVIPImpact{MayInterruptEndpoint: true})
		}
	}
	proxyConfig := lastAPIProxy(request.ClusterDefaults, roleOverlay, nodeOverlay)
	if merged.Node.Kubernetes.External != request.CurrentManifest.Node.Kubernetes.External {
		return manifest.Manifest{}, nil, nil, nil, fmt.Errorf("changing Kubernetes control-plane ownership requires reprovisioning the node")
	}
	if merged.Node.Kubernetes.External {
		for _, domain := range []string{DomainKubeletNodeIdentity, DomainBootstrapNodeMetadata} {
			if _, changed := domains.seen[domain]; changed {
				return manifest.Manifest{}, nil, nil, nil, fmt.Errorf("changing external worker enrollment identity requires reprovisioning; kubelet configuration can be applied independently")
			}
		}
	}
	proxyFiles, proxyChanged, err := apiProxyFiles(request, proxyConfig)
	if err != nil {
		return manifest.Manifest{}, nil, nil, nil, err
	}
	if proxyChanged {
		domains.add(DomainAPIProxy)
	}
	if len(domains.domains) == 0 {
		return merged, nil, nil, nil, ErrNoChanges
	}
	if _, changed := domains.seen[DomainHostConfiguration]; changed {
		hostPlan := planHostConfigurationChange(currentHostConfiguration, runningHostConfiguration(merged.Node, replaced), request.Root)
		domains.hostConfiguration = &hostPlan
	}
	return merged, domains.changes(request.ClusterDefaults, roleOverlay, nodeOverlay), unsafeFiles, proxyFiles, nil
}

func lastAPIProxy(overlays ...NodeOverlay) *apiproxy.Config {
	var config *apiproxy.Config
	for _, overlay := range overlays {
		if overlay.APIProxy != nil {
			config = overlay.APIProxy
		}
	}
	return config
}

func apiProxyFiles(request TrustedBundleRequest, desired *apiproxy.Config) ([]confext.NativeEtcFile, bool, error) {
	currentRoot, rootErr := currentNodeConfextRoot(request.Root, request.CurrentRecord)
	currentPath := ""
	if rootErr == nil {
		currentPath = filepath.Join(currentRoot, strings.TrimPrefix(apiproxy.ConfigPath, "/"))
	}
	current, readErr := os.ReadFile(currentPath)
	if currentPath == "" {
		readErr = os.ErrNotExist
	}
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return nil, false, fmt.Errorf("read current API proxy config: %w", readErr)
	}
	if desired == nil {
		if readErr != nil {
			return nil, false, nil
		}
		return []confext.NativeEtcFile{{Path: apiproxy.ConfigPath, Content: string(current), Mode: 0o644}}, false, nil
	}
	content, err := apiproxy.Render(*desired)
	if err != nil {
		return nil, false, fmt.Errorf("render API proxy config: %w", err)
	}
	file := confext.NativeEtcFile{Path: apiproxy.ConfigPath, Content: content, Mode: 0o644}
	return []confext.NativeEtcFile{file}, readErr != nil || string(current) != content, nil
}

func volumeBindingsEqual(left, right []generation.VolumeBinding) bool {
	if len(left) == 0 && len(right) == 0 {
		return true
	}
	return reflect.DeepEqual(left, right)
}

func endpointRenderingDrifted(request TrustedBundleRequest, desired manifest.Manifest) (bool, error) {
	if desired.Node.ControlPlaneEndpoint == nil {
		return false, nil
	}
	endpoint, err := controlplaneendpoint.Normalize(*desired.Node.ControlPlaneEndpoint)
	if err != nil {
		return false, fmt.Errorf("normalize desired control-plane endpoint: %w", err)
	}
	config, err := apivip.FromControlPlaneEndpoint(endpoint)
	if err != nil {
		return false, fmt.Errorf("lower desired control-plane endpoint: %w", err)
	}
	rendered, err := apivip.RenderNativeEtcFiles(apivip.RenderRequest{
		Config:   config,
		NodeRole: desired.Node.SystemRole,
	})
	if err != nil {
		return false, fmt.Errorf("render desired control-plane endpoint: %w", err)
	}
	confextRoot, err := currentNodeConfextRoot(request.Root, request.CurrentRecord)
	if err != nil {
		return false, err
	}
	for _, file := range rendered.NativeEtcFiles() {
		path := filepath.Join(confextRoot, strings.TrimPrefix(filepath.Clean(file.Path), string(filepath.Separator)))
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("read current rendered endpoint file %s: %w", file.Path, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			return false, fmt.Errorf("stat current rendered endpoint file %s: %w", file.Path, err)
		}
		mode := file.Mode
		if mode == 0 {
			mode = 0o644
		}
		if string(data) != file.Content || info.Mode().Perm() != mode.Perm() {
			return true, nil
		}
	}
	return false, nil
}

func currentNodeConfextRoot(root string, record generation.Record) (string, error) {
	for _, ref := range record.Confexts {
		if !generation.IsGeneratedConfextName(ref.Name) {
			continue
		}
		path := filepath.Clean(ref.Path)
		if !filepath.IsAbs(path) {
			return "", fmt.Errorf("current katl-node confext path must be absolute")
		}
		base := filepath.Clean(root)
		full := filepath.Join(base, strings.TrimPrefix(path, string(filepath.Separator)))
		relative, err := filepath.Rel(base, full)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("current katl-node confext path escapes runtime root")
		}
		return full, nil
	}
	return "", fmt.Errorf("current katl-node confext is required to compare generated endpoint configuration")
}

func validateOverlay(path string, overlay NodeOverlay) error {
	if overlay.GenerationRetention != nil {
		if _, _, err := overlay.GenerationRetention.Limits(); err != nil {
			return fmt.Errorf("%s.generationRetention: %w", path, err)
		}
	}
	if overlay.Kernel != nil {
		if err := manifest.ValidateKernelConfig(*overlay.Kernel); err != nil {
			return fmt.Errorf("%s.kernel: %w", path, err)
		}
	}
	if overlay.HostConfiguration != nil {
		if err := manifest.ValidateHostConfiguration(*overlay.HostConfiguration, false); err != nil {
			return fmt.Errorf("%s.hostConfiguration: %w", path, err)
		}
	}
	if overlay.TimeSync != nil {
		if err := overlay.TimeSync.Validate(nil); err != nil {
			return fmt.Errorf("%s.%w", path, err)
		}
	}
	if overlay.SystemExtensions != nil {
		if err := manifest.ValidateSystemExtensions(*overlay.SystemExtensions, false); err != nil {
			return fmt.Errorf("%s.systemExtensions: %w", path, err)
		}
	}
	if overlay.Volumes != nil {
		if err := manifest.ValidateVolumes(*overlay.Volumes); err != nil {
			return fmt.Errorf("%s.volumes: %w", path, err)
		}
	}
	if overlay.APIProxy != nil {
		if _, err := apiproxy.Normalize(*overlay.APIProxy); err != nil {
			return fmt.Errorf("%s.apiProxy: %w", path, err)
		}
	}
	return nil
}

func applyOverlay(installManifest *manifest.Manifest, overlay NodeOverlay, kubernetesInitialized bool, domains *domainAccumulator, unsafeFiles *[]confext.NativeEtcFile) {
	node := &installManifest.Node
	if overlay.Identity != nil {
		if overlay.Identity.Hostname != "" {
			changed := node.Identity.Hostname != overlay.Identity.Hostname
			node.Identity.Hostname = overlay.Identity.Hostname
			if changed {
				domains.add(DomainNodeIdentity)
				domains.add(DomainBootstrapNodeMetadata)
			}
		}
		if overlay.Identity.AuthorizedKeys != nil {
			changed := !slices.Equal(node.Identity.SSH.AuthorizedKeys, overlay.Identity.AuthorizedKeys)
			node.Identity.SSH.AuthorizedKeys = slices.Clone(overlay.Identity.AuthorizedKeys)
			if changed {
				domains.add(DomainSSHOperatorAccess)
			}
		}
	}
	if overlay.SystemRole != "" {
		changed := node.SystemRole != overlay.SystemRole
		node.SystemRole = overlay.SystemRole
		if changed {
			domains.add(DomainSystemRole)
			domains.add(DomainBootstrapNodeMetadata)
		}
	}
	if overlay.GenerationRetention != nil {
		currentPolicy := generation.Retention{}
		if node.GenerationRetention != nil {
			currentPolicy = *node.GenerationRetention
		}
		currentCount, currentAge, _ := currentPolicy.Limits()
		nextCount, nextAge, _ := overlay.GenerationRetention.Limits()
		if currentCount != nextCount || currentAge != nextAge {
			domains.add(DomainGenerationRetention)
		}
		policy := *overlay.GenerationRetention
		node.GenerationRetention = &policy
	}
	if overlay.Kernel != nil {
		changed := !slices.Equal(node.Kernel.CommandLine, overlay.Kernel.CommandLine)
		node.Kernel = manifest.KernelConfig{CommandLine: slices.Clone(overlay.Kernel.CommandLine)}
		if changed {
			domains.add(DomainKernelCommandLine)
		}
	}
	if overlay.HostConfiguration != nil {
		current := manifest.NormalizeHostConfiguration(node.HostConfiguration)
		desired := manifest.NormalizeHostConfiguration(*overlay.HostConfiguration)
		changed := !hostConfigurationsEqual(current, desired)
		node.HostConfiguration = desired
		if changed {
			domains.add(DomainHostConfiguration)
		}
	}
	if overlay.SystemExtensions != nil {
		current := node.SystemExtensions
		changed := !(len(current) == 0 && len(*overlay.SystemExtensions) == 0) && !reflect.DeepEqual(current, *overlay.SystemExtensions)
		node.SystemExtensions = slices.Clone(*overlay.SystemExtensions)
		if changed {
			if extensionPayloadsEqual(current, *overlay.SystemExtensions) {
				domains.add(DomainHostConfiguration)
			} else {
				domains.add(DomainSystemExtensions)
			}
		}
	}
	if overlay.Volumes != nil {
		current := installManifest.Install.Volumes
		changed := !(len(current) == 0 && len(*overlay.Volumes) == 0) && !reflect.DeepEqual(current, *overlay.Volumes)
		installManifest.Install.Volumes = slices.Clone(*overlay.Volumes)
		if changed {
			domains.add(DomainVolumes)
		}
	}
	if overlay.Kubernetes != nil {
		configChanged := node.Kubernetes.Kubeadm != overlay.Kubernetes.Kubeadm
		node.Kubernetes = *overlay.Kubernetes
		if configChanged {
			domains.add(DomainSelectedKubeadmConfig)
			domains.add(DomainBootstrapNodeMetadata)
		}
	}
	if overlay.ControlPlaneEndpointSet && !reflect.DeepEqual(node.ControlPlaneEndpoint, overlay.ControlPlaneEndpoint) {
		classifyControlPlaneEndpointChange(node.ControlPlaneEndpoint, overlay.ControlPlaneEndpoint, kubernetesInitialized, domains)
		node.ControlPlaneEndpoint = overlay.ControlPlaneEndpoint
	}
	if overlay.KubeadmChanged {
		domains.add(DomainKubeadmConfig)
	}
	if len(overlay.UnsafeEtcFiles) > 0 {
		*unsafeFiles = append(*unsafeFiles, overlay.UnsafeEtcFiles...)
		domains.add(DomainArbitraryEtc)
	}
}

func hostConfigurationsEqual(left, right manifest.HostConfiguration) bool {
	if len(left.Sysfs) == 0 {
		left.Sysfs = nil
	}
	if len(right.Sysfs) == 0 {
		right.Sysfs = nil
	}
	return reflect.DeepEqual(left, right)
}

func classifyControlPlaneEndpointChange(current, desired *controlplaneendpoint.Config, kubernetesInitialized bool, domains *domainAccumulator) {
	if current == nil || desired == nil {
		if kubernetesInitialized {
			domains.add(DomainControlPlaneEndpointIdentity)
		} else {
			domains.add(DomainControlPlaneEndpointBootstrap)
		}
		return
	}
	currentPlan, currentErr := controlplaneendpoint.Normalize(*current)
	desiredPlan, desiredErr := controlplaneendpoint.Normalize(*desired)
	if currentErr != nil || desiredErr != nil {
		domains.add(DomainControlPlaneEndpointIdentity)
		return
	}
	currentEndpoint, currentErr := inventory.ParseHostPort(currentPlan.Endpoint)
	desiredEndpoint, desiredErr := inventory.ParseHostPort(desiredPlan.Endpoint)
	identityChanged := currentErr != nil || desiredErr != nil || !currentEndpoint.Equal(desiredEndpoint) || currentPlan.VIPPrefix != desiredPlan.VIPPrefix
	if identityChanged {
		if kubernetesInitialized {
			domains.add(DomainControlPlaneEndpointIdentity)
		} else {
			domains.add(DomainControlPlaneEndpointBootstrap)
		}
		return
	}
	if !reflect.DeepEqual(currentPlan.Config.Advertisement, desiredPlan.Config.Advertisement) {
		domains.addEndpointVIP(endpointVIPImpact(currentPlan.Config, desiredPlan.Config))
	}
}

type domainAccumulator struct {
	domains                    []string
	seen                       map[string]struct{}
	endpointVIPImpact          *EndpointVIPImpact
	hostConfiguration          *HostConfigurationChangePlan
	kubernetesMetadataGuidance string
}

func (a *domainAccumulator) add(domain string) {
	if a.seen == nil {
		a.seen = map[string]struct{}{}
	}
	if _, ok := a.seen[domain]; ok {
		return
	}
	a.seen[domain] = struct{}{}
	a.domains = append(a.domains, domain)
}

func (a *domainAccumulator) addEndpointVIP(impact EndpointVIPImpact) {
	a.add(DomainControlPlaneEndpointVIP)
	a.endpointVIPImpact = &impact
}

func (a *domainAccumulator) addHostConfiguration(plan HostConfigurationChangePlan) {
	a.add(DomainHostConfiguration)
	a.hostConfiguration = &plan
}

func (a *domainAccumulator) changes(overlays ...NodeOverlay) []Change {
	preflight := map[string]bool{}
	for _, overlay := range overlays {
		for domain, ok := range overlay.LivePreflight {
			if ok {
				preflight[domain] = true
			}
		}
	}
	changes := make([]Change, 0, len(a.domains))
	for _, domain := range a.domains {
		change := Change{Domain: domain, LivePreflightOK: preflight[domain]}
		if domain == DomainControlPlaneEndpointVIP {
			change.EndpointVIPImpact = a.endpointVIPImpact
		}
		if domain == DomainKubernetesNodeMetadata && a.kubernetesMetadataGuidance != "" {
			change.Warnings = []string{a.kubernetesMetadataGuidance}
		}
		if domain == DomainHostConfiguration && a.hostConfiguration != nil {
			change.LivePreflightOK = a.hostConfiguration.Live
			change.Sets = slices.Clone(a.hostConfiguration.Sets)
			change.Paths = slices.Clone(a.hostConfiguration.Paths)
			change.PathKinds = maps.Clone(a.hostConfiguration.PathKinds)
			change.Message = a.hostConfiguration.Message
			change.Warnings = slices.Clone(a.hostConfiguration.warnings)
			change.Effects = slices.Clone(a.hostConfiguration.Effects)
			change.LiveNotices = a.hostConfiguration.netdevs.notices(true)
			change.NextBootNotices = append(a.hostConfiguration.netdevs.notices(false), a.hostConfiguration.nextBootNotices...)
		}
		changes = append(changes, change)
	}
	return changes
}

func containsChangeDomain(changes []Change, domain string) bool {
	for _, change := range changes {
		if change.Domain == domain {
			return true
		}
	}
	return false
}

func endpointVIPImpact(current, desired controlplaneendpoint.Config) EndpointVIPImpact {
	return EndpointVIPImpact{MayInterruptEndpoint: true}
}

func (request TrustedBundleRequest) kubeadmActionRequired(changes []Change) generation.KubeadmActionRequired {
	for _, change := range changes {
		if KubeadmOperationDomain(change.Domain) {
			previous := request.CurrentManifest.Node.Kubernetes.Kubeadm.ConfigRef
			selected := previous
			for _, overlay := range []NodeOverlay{request.ClusterDefaults, request.SystemRoleOverrides[request.CurrentManifest.Node.SystemRole], request.NodeOverrides[request.NodeName]} {
				if overlay.Kubernetes != nil {
					selected = overlay.Kubernetes.Kubeadm.ConfigRef
				}
			}
			return generation.KubeadmActionRequired{
				Required:           true,
				PreviousConfigName: previous,
				SelectedConfigName: selected,
				Reason:             "rendered kubeadm desired input changed; live kubeadm cluster state remains operator-owned and requires an explicit kubeadm-aware action",
			}
		}
	}
	return generation.KubeadmActionRequired{}
}

func initialPhase(mode string) string {
	if mode == generation.ApplyModeNextBoot {
		return generation.ConfigApplyPhaseNextBoot
	}
	return generation.ConfigApplyPhaseRendered
}

func materializeSysexts(root, generationID string, refs []generation.ExtensionRef) ([]generation.ExtensionRef, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	targetDir := filepath.Join(filepath.Clean(root), strings.TrimPrefix(generation.GenerationRecordsDir, "/"), generationID, "sysext")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, fmt.Errorf("create candidate sysext directory: %w", err)
	}
	out := make([]generation.ExtensionRef, 0, len(refs))
	for _, ref := range refs {
		source := filepath.Join(filepath.Clean(root), strings.TrimPrefix(ref.Path, "/"))
		name := filepath.Base(ref.Path)
		if name == "." || name == "/" || name == "" {
			return nil, fmt.Errorf("sysext %q source path is invalid", ref.Name)
		}
		target := filepath.Join(targetDir, name)
		if err := linkOrCopyFile(source, target); err != nil {
			return nil, fmt.Errorf("materialize sysext %q: %w", ref.Name, err)
		}
		next := ref
		next.Path = filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, generationID, "sysext", name))
		out = append(out, next)
	}
	return out, nil
}

func linkOrCopyFile(source, target string) error {
	if filepath.Clean(source) == filepath.Clean(target) {
		return nil
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file")
	}
	if targetInfo, err := os.Stat(target); err == nil {
		if os.SameFile(info, targetInfo) {
			return nil
		}
		if err := os.Remove(target); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Link(source, target); err == nil {
		return nil
	}
	return copyFile(source, target, info.Mode().Perm())
}

func copyFile(source, target string, mode os.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func (request TrustedBundleRequest) audit(sourceID, desiredVersion, decision string, changes []Change, diagnostics []Diagnostic, cause error, now time.Time) ConfigRequestAudit {
	if decision == "" {
		if cause != nil {
			decision = DecisionRejected
		} else {
			decision = DecisionAccepted
		}
	}
	domains := make([]string, 0, len(changes))
	for _, change := range changes {
		domains = append(domains, change.Domain)
	}
	return ConfigRequestAudit{
		APIVersion:         generation.APIVersion,
		Kind:               ConfigRequestAuditKind,
		SourceID:           sourceID,
		DesiredVersion:     desiredVersion,
		RequestDigest:      requestDigest(request),
		RequestedApplyMode: request.ApplyMode,
		ChangedDomains:     domains,
		PreviousGeneration: request.CurrentRecord.GenerationID,
		Decision:           decision,
		Diagnostics:        diagnostics,
		Kubeadm:            request.kubeadmActionRequired(changes),
		FailureReason:      generation.RedactConfigApplyMessage(errorString(cause)),
		UpdatedAt:          now.UTC(),
	}
}

func writeAudit(root, sourceID, desiredVersion string, audit ConfigRequestAudit) (string, error) {
	path := auditPath(root, sourceID, desiredVersion)
	data, err := marshalAudit(audit)
	if err != nil {
		return "", fmt.Errorf("marshal config request audit: %w", err)
	}
	if err := persistedrecord.WriteFileAtomic(path, data, 0o644); err != nil {
		return "", fmt.Errorf("write config request audit: %w", err)
	}
	return path, nil
}

func joinAuditError(cause error, auditErr error) error {
	if auditErr == nil {
		return cause
	}
	if cause == nil {
		return auditErr
	}
	return errors.Join(cause, auditErr)
}

func auditPath(root, sourceID, desiredVersion string) string {
	return filepath.Join(filepath.Clean(root), "var/lib/katl/config-requests", sourceID, desiredVersion+".json")
}

func (request TrustedBundleRequest) checkFreshness(sourceID, desiredVersion string, now time.Time) (TrustedBundleResult, bool, error) {
	path := auditPath(request.Root, sourceID, desiredVersion)
	existing, err := readAudit(path)
	if err == nil {
		if existing.RequestDigest != requestDigest(request) {
			return TrustedBundleResult{Audit: existing, AuditPath: path}, false, fmt.Errorf("desiredVersion %s for sourceID %s already has a different request digest", desiredVersion, sourceID)
		}
		return replayResult(request.Root, existing, path), true, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return TrustedBundleResult{}, false, err
	}
	latest, ok, err := latestVersion(request.Root, sourceID)
	if err != nil {
		return TrustedBundleResult{}, false, err
	}
	if ok && compareVersion(desiredVersion, latest) < 0 {
		staleErr := fmt.Errorf("desiredVersion %s for sourceID %s is older than recorded version %s", desiredVersion, sourceID, latest)
		audit := request.audit(sourceID, desiredVersion, DecisionRejected, nil, nil, staleErr, now)
		auditPath, auditErr := writeAudit(request.Root, sourceID, desiredVersion, audit)
		return TrustedBundleResult{Audit: audit, AuditPath: auditPath}, false, joinAuditError(staleErr, auditErr)
	}
	return TrustedBundleResult{}, false, nil
}

func rejectRuntimeSelectionOverrides(request TrustedBundleRequest) error {
	if strings.TrimSpace(request.KubernetesVersion) != "" {
		return fmt.Errorf("runtime config apply does not accept Kubernetes sysext version selection")
	}
	if strings.TrimSpace(request.KubernetesActivationPath) != "" {
		return fmt.Errorf("runtime config apply does not accept raw Kubernetes sysext activation paths")
	}
	return nil
}

func readAudit(path string) (ConfigRequestAudit, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ConfigRequestAudit{}, err
	}
	audit, err := decodeAudit(data)
	if err != nil {
		return ConfigRequestAudit{}, fmt.Errorf("decode config request audit: %w", err)
	}
	return audit, nil
}

func marshalAudit(audit ConfigRequestAudit) ([]byte, error) {
	payload, err := json.MarshalIndent(audit, "", "  ")
	if err != nil {
		return nil, err
	}
	return persistedrecord.MarshalEnvelope(persistedrecord.Envelope{
		RecordType:    ConfigRequestDecisionRecordType,
		RecordVersion: configRequestDecisionVersion,
		Payload:       append(payload, '\n'),
	})
}

func decodeAudit(data []byte) (ConfigRequestAudit, error) {
	if looksLikeAuditEnvelope(data) {
		envelope, err := persistedrecord.DecodeEnvelope(data)
		if err != nil {
			return ConfigRequestAudit{}, err
		}
		if envelope.RecordType != ConfigRequestDecisionRecordType || envelope.RecordVersion != configRequestDecisionVersion {
			return ConfigRequestAudit{}, fmt.Errorf("%w: %s/v%d", persistedrecord.ErrUnsupportedRecord, envelope.RecordType, envelope.RecordVersion)
		}
		return persistedrecord.DecodePayload[ConfigRequestAudit](envelope)
	}
	var audit ConfigRequestAudit
	if err := json.Unmarshal(data, &audit); err != nil {
		return ConfigRequestAudit{}, err
	}
	return audit, nil
}

func looksLikeAuditEnvelope(data []byte) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return false
	}
	_, ok := fields["recordType"]
	return ok
}

func replayResult(root string, audit ConfigRequestAudit, auditPath string) TrustedBundleResult {
	result := TrustedBundleResult{
		Audit:     audit,
		AuditPath: auditPath,
	}
	if strings.TrimSpace(audit.CandidateGeneration) == "" {
		return result
	}
	metadataPath, err := generation.MetadataPath(root, audit.CandidateGeneration)
	if err == nil {
		if record, readErr := generation.ReadRecord(metadataPath); readErr == nil {
			result.Plan.GenerationRecord = record
			result.MetadataPath = metadataPath
		}
	}
	statusPath, err := generation.ConfigApplyStatusPath(root, audit.CandidateGeneration)
	if err == nil {
		if status, readErr := generation.ReadConfigApplyStatus(statusPath); readErr == nil {
			result.Status = status
			result.StatusPath = statusPath
		}
	}
	return result
}

func latestVersion(root, sourceID string) (string, bool, error) {
	dir := filepath.Join(filepath.Clean(root), "var/lib/katl/config-requests", sourceID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read config request audit directory: %w", err)
	}
	var latest string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		version := strings.TrimSuffix(entry.Name(), ".json")
		if _, err := cleanDesiredVersion(version); err != nil {
			continue
		}
		if latest == "" || compareVersion(version, latest) > 0 {
			latest = version
		}
	}
	if latest == "" {
		return "", false, nil
	}
	return latest, true, nil
}

func compareVersion(left, right string) int {
	left = normalizeVersion(left)
	right = normalizeVersion(right)
	if len(left) < len(right) {
		return -1
	}
	if len(left) > len(right) {
		return 1
	}
	if left < right {
		return -1
	}
	if left > right {
		return 1
	}
	return 0
}

func normalizeVersion(value string) string {
	value = strings.TrimLeft(strings.TrimSpace(value), "0")
	if value == "" {
		return "0"
	}
	return value
}

func cleanAuditSegment(name, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	if value != filepath.Base(value) || value == "." || value == ".." {
		return "", fmt.Errorf("%s %q must be a single path segment", name, value)
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._+-", r) {
			continue
		}
		return "", fmt.Errorf("%s %q contains unsupported character %q", name, value, r)
	}
	return value, nil
}

func cleanDesiredVersion(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("desiredVersion is required")
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return "", fmt.Errorf("desiredVersion %q must be an unsigned decimal sequence number", value)
		}
	}
	if len(value) > 1 && value[0] == '0' {
		return "", fmt.Errorf("desiredVersion %q must not contain leading zeroes", value)
	}
	return value, nil
}

func requestDigest(request TrustedBundleRequest) string {
	type digestInput struct {
		SourceID                  string
		DesiredVersion            string
		NodeName                  string
		ApplyMode                 string
		GenerationID              string
		CurrentManifest           manifest.Manifest
		ClusterDefaults           NodeOverlay
		SystemRoleOverrides       map[string]NodeOverlay
		NodeOverrides             map[string]NodeOverlay
		KubeadmConfigs            map[string]kubeadmconfig.Plan
		KubernetesVersion         string
		KubernetesActivation      string
		RuntimeVersion            string
		RuntimeActivation         string
		KubernetesInitialized     bool
		KubeletRegistered         bool
		EndpointAdvertiser        *generation.ExtensionRef
		SystemExtensionPayloads   []SystemExtensionPayload
		SystemExtensionAdmissions []extensionprovenance.Record `json:",omitempty"`
		SystemExtensionPolicy     *extensionprovenance.Policy  `json:",omitempty"`
	}
	data, _ := json.Marshal(digestInput{
		SourceID:                  request.SourceID,
		DesiredVersion:            request.DesiredVersion,
		NodeName:                  request.NodeName,
		ApplyMode:                 request.ApplyMode,
		GenerationID:              request.GenerationID,
		CurrentManifest:           request.CurrentManifest,
		ClusterDefaults:           request.ClusterDefaults,
		SystemRoleOverrides:       request.SystemRoleOverrides,
		NodeOverrides:             request.NodeOverrides,
		KubeadmConfigs:            request.KubeadmConfigs,
		KubernetesVersion:         request.KubernetesVersion,
		KubernetesActivation:      request.KubernetesActivationPath,
		RuntimeVersion:            request.RuntimeKubernetesVersion,
		RuntimeActivation:         request.RuntimeKubernetesActivationPath,
		KubernetesInitialized:     request.KubernetesInitialized,
		KubeletRegistered:         request.KubeletRegistered,
		EndpointAdvertiser:        request.EndpointAdvertiserSysext,
		SystemExtensionPayloads:   request.SystemExtensionPayloads,
		SystemExtensionAdmissions: extensionprovenance.NewRecords(request.SystemExtensionAdmissions).Records,
		SystemExtensionPolicy:     request.SystemExtensionPolicy,
	})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// nodeKubeadmInput returns the kubeadm input the node holds under the merged
// configuration, the form its generation stores whatever form the request
// carries. Inline input that sets registration fields Katl owns has them
// replaced rather than rejected; planning warns about the replaced values.
func (request TrustedBundleRequest) nodeKubeadmInput(merged manifest.Manifest) (kubeadmconfig.NodeInput, error) {
	ref := strings.TrimSpace(merged.Node.Kubernetes.Kubeadm.ConfigRef)
	if ref == "" {
		return kubeadmconfig.NodeInput{}, nil
	}
	plan, ok := request.KubeadmConfigs[ref]
	if !ok {
		return kubeadmconfig.NodeInput{}, fmt.Errorf("node.kubernetes.kubeadm.configRef %q was not resolved", ref)
	}
	return kubeadmconfig.ForNode(plan, merged.Node)
}

// replacedRegistrationWarning returns the warning for inline kubeadm input
// that sets registration fields Katl replaces, or "" when it sets none.
// Installed input the request did not carry is already registered for the
// node, so only inline input is checked.
func (request TrustedBundleRequest) replacedRegistrationWarning(merged manifest.Manifest) (string, error) {
	ref := strings.TrimSpace(merged.Node.Kubernetes.Kubeadm.ConfigRef)
	if _, inline := request.inlineKubeadmRefs[ref]; !inline {
		return "", nil
	}
	plan, ok := request.KubeadmConfigs[ref]
	if !ok {
		return "", nil
	}
	replaced, err := kubeadmconfig.ReplacedRegistration(plan, merged.Node)
	if err != nil || len(replaced) == 0 {
		return "", err
	}
	return fmt.Sprintf("kubeadm config %q sets %s; Katl sets these from the node's configuration and replaces the inline values. Remove them from the inline kubeadm config.", ref, strings.Join(replaced, ", ")), nil
}

func (request TrustedBundleRequest) now() time.Time {
	if request.Now != nil {
		return request.Now()
	}
	return time.Now().UTC()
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

func runtimeKubernetesPayloadVersion(request TrustedBundleRequest) string {
	return firstNonEmpty(request.KubernetesVersion, selectedKubernetesPayloadVersion(request.CurrentRecord), request.RuntimeKubernetesVersion)
}

func runtimeKubernetesActivationPath(request TrustedBundleRequest) string {
	return firstNonEmpty(request.KubernetesActivationPath, selectedKubernetesActivationPath(request.CurrentRecord), request.RuntimeKubernetesActivationPath)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
