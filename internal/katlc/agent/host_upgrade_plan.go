package agent

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/imagemount"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/runtimecapability"
	"github.com/katl-dev/katl/internal/systemdunit"
	"github.com/katl-dev/katl/internal/targetfacts"
)

type preparedHostUpgrade struct {
	plan       katlosimage.HostUpgradePlan
	extensions hostExtensionPlan
	records    generation.ExtensionRecords
	// warnings are what an operator should know about the candidate before
	// upgrading to it.
	warnings []string
	// containerdRuntimes is the effective configuration of the handlers that
	// the candidate's extensions define.
	containerdRuntimes []configapply.RuntimeField
	slots              rootSlots
	previous           generation.GenerationSpec
	workDir            string
	domains            []string
	indexes            configapply.PreparedModuleIndexes
}

func (p preparedHostUpgrade) close() error {
	if err := p.indexes.Close(); err != nil {
		return err
	}
	if p.workDir != "" {
		return os.RemoveAll(p.workDir)
	}
	return nil
}

// Preparation acquires and validates the complete future selection without
// writing an inactive slot, changing live configuration, or selecting a boot.
func (e *Executor) planHostUpgrade(ctx context.Context, record operation.OperationRecord, payload katlosimage.Payload) (preparedHostUpgrade, error) {
	return e.planHostUpgradeWithHandoff(ctx, record, payload, false)
}

func (e *Executor) planHostUpgradeWithHandoff(ctx context.Context, record operation.OperationRecord, payload katlosimage.Payload, handoff bool) (preparedHostUpgrade, error) {
	if !handoff {
		if err := e.validateMutationBase(record.ExpectedCurrentGenerationID); err != nil {
			return preparedHostUpgrade{}, err
		}
	}
	currentID := record.ExpectedCurrentGenerationID
	if !handoff {
		var err error
		currentID, err = currentGenerationID(e.Root)
		if err != nil {
			return preparedHostUpgrade{}, err
		}
	}
	previous, previousStatus, err := generation.ReadGeneration(e.Root, currentID)
	if err != nil {
		return preparedHostUpgrade{}, fmt.Errorf("read current generation: %w", err)
	}
	configuration, err := configapply.ReadGenerationConfiguration(e.Root, currentID)
	if err != nil {
		return preparedHostUpgrade{}, fmt.Errorf("read current generation configuration: %w", err)
	}
	current := configuration.Manifest
	if !handoff {
		if err := validateHostUpgradeBootEvidence(e.Root, currentID, previous); err != nil {
			return preparedHostUpgrade{}, err
		}
	}
	inactiveSlot, err := inactiveRoot(previous.Root.Slot)
	if err != nil {
		return preparedHostUpgrade{}, err
	}
	var slots rootSlots
	if handoff {
		staged, err := generation.ReadUpgradeHandoff(e.Root, record.HostUpgradeRequest.CandidateGenerationID)
		if err != nil {
			return preparedHostUpgrade{}, err
		}
		if staged.SourceGenerationID != currentID || staged.OperationID != record.OperationID {
			return preparedHostUpgrade{}, fmt.Errorf("target preparation does not match staged upgrade")
		}
		slots.InactivePartUUID = staged.RootPartitionUUID
	} else {
		slots, err = e.findRootSlots(ctx, previous.Root.PartitionUUID)
		if err != nil {
			return preparedHostUpgrade{}, err
		}
	}
	kubernetesState := kubernetesNodeState{}
	if handoff {
		staged, err := generation.ReadUpgradeHandoff(e.Root, record.HostUpgradeRequest.CandidateGenerationID)
		if err != nil {
			return preparedHostUpgrade{}, err
		}
		kubernetesState.bootstrapped = staged.KubernetesBootstrapped
	} else {
		kubernetesState, err = inspectKubernetesNodeState(e.Root, e.Store)
		if err != nil {
			return preparedHostUpgrade{}, fmt.Errorf("inspect Kubernetes node state: %w", err)
		}
	}
	candidate := record.HostUpgradeRequest.CandidateGenerationID
	var extensions hostExtensionPlan
	var files []confext.NativeEtcFile
	var domains []string
	if record.HostUpgradeRequest.ConfigYAML != "" {
		extensions, files, domains, err = e.planUpgradeConfig(ctx, candidate, record.HostUpgradeRequest.ConfigYAML, payload)
	}
	if record.HostUpgradeRequest.ConfigYAML == "" || errors.Is(err, configapply.ErrNoChanges) {
		document := extensions.document
		extensions, err = planHostExtensions(ctx, e.Root, previous, current, payload, candidate, e.ResolveSystemExtension)
		extensions.document = document
	}
	if err != nil {
		return preparedHostUpgrade{}, err
	}
	extensions.kubeadm = configuration.Kubeadm
	ukiPath := generation.UKIDirectory + "/katl-" + inactiveSlot + "-1.efi"
	if ukiPath == previous.Boot.UKIPath {
		return preparedHostUpgrade{}, fmt.Errorf("inactive root slot UKI path is still used by the active generation")
	}
	plan, err := payload.HostUpgradePlan(katlosimage.HostUpgradeRequest{
		ReplaceExtensions: extensions.replace,
		Sysexts:           extensions.sysexts,
		BundledConfexts:   extensions.confexts,
		GenerationID:      candidate,
		PreviousSpec:      previous,
		PreviousStatus:    previousStatus,
		RootSlot:          inactiveSlot,
		RootPartitionUUID: slots.InactivePartUUID,
		UKIPath:           ukiPath,
		LoaderEntryPath:   generation.HostUpgradeEntryPath(candidate),
		OperationID:       record.OperationID,
		Bootstrapped:      kubernetesState.bootstrapped,
		CreatedAt:         e.clock(),
		Requirements:      nodeRequirements(e.readStateVolume, e.Root, previous.GenerationID),
	})
	if err != nil {
		return preparedHostUpgrade{}, err
	}
	records, err := configapply.CarriedExtensionRecords(configapply.CarriedExtensions{
		Root: e.Root, Source: previous, SourceManifest: current, Node: extensions.manifest.Node,
		Target: plan.Spec, TargetFacts: payload.MeasuredFacts,
		Materials: extensions.materials, Admissions: extensions.admissions,
		Rerun: upgradeCommand(extensions.manifest.Node.Identity.Hostname, payload, record.HostUpgradeRequest.ConfigYAML != ""),
	})
	if err != nil {
		return preparedHostUpgrade{}, refuseUpgradeExtensions(payload, err)
	}
	// An upgrade admits nothing, so a required policy needs the records that the
	// candidate carries.
	if err := systemextensionbundle.RequireAdmissions(extensions.manifest.Node, records.Admissions, payload.Index.ExtensionRelease); err != nil {
		name := extensions.manifest.Node.Identity.Hostname
		return preparedHostUpgrade{}, fmt.Errorf("node %s: %w; the upgrade stopped before staging. Run katlctl cluster apply --config CLUSTER.yaml --node %s, then retry katlctl node upgrade %s", name, err, name, name)
	}
	selectedRecords := records.Extensions
	var warnings []string
	// An image without measured facts states no rule.
	if facts, err := payload.MeasuredFacts(); err == nil {
		warnings = systemextensionbundle.LegacyWarnings(facts.Policy, extensions.manifest.Node.SystemExtensions, selectedRecords)
	}
	// The candidate boots the target runtime, which may be older than this one.
	records = generation.RuntimeExtensionRecords(records, runtimecapability.Declares(payload.ReadRuntimeMember, targetfacts.ExtensionRecordsV2Capability))
	// The carried target is read before the carried layer is replaced.
	_, carried, err := e.carriedActivationTarget(&plan)
	if err != nil {
		return preparedHostUpgrade{}, err
	}
	extensions.actions = configapply.UpgradeUnitActions(extensions.actions, systemdunit.TargetUnits(carried), extensions.manifest.Node)
	var work string
	if files != nil {
		work, err = e.prepareUpgradeConfig(&plan, extensions.manifest, files)
	} else {
		work, err = e.prepareUpgradeActivation(&plan, extensions.manifest.Node)
	}
	if err != nil {
		return preparedHostUpgrade{}, err
	}
	if err := katlosimage.ValidateUpgradeAssets(e.Root, plan); err != nil {
		if work != "" {
			_ = os.RemoveAll(work)
		}
		return preparedHostUpgrade{}, err
	}
	indexes, err := e.prepareHostModuleIndexes(ctx, payload, &plan, extensions)
	if err != nil {
		if work != "" && !imagemount.Retained(err) {
			_ = os.RemoveAll(work)
		}
		return preparedHostUpgrade{}, err
	}
	extensionReport, err := e.checkHostExtensionPaths(ctx, payload, plan, extensions, selectedRecords, indexes)
	if err != nil {
		closeErr := indexes.Close()
		if work != "" && !imagemount.Retained(closeErr) {
			_ = os.RemoveAll(work)
		}
		return preparedHostUpgrade{}, errors.Join(refuseUpgradeExtensions(payload, err), closeErr)
	}
	return preparedHostUpgrade{
		indexes:    indexes,
		workDir:    work,
		domains:    domains,
		plan:       plan,
		extensions: extensions,
		records:    records,
		warnings:   append(warnings, extensionReport.Warnings...),

		containerdRuntimes: extensionReport.ContainerdRuntimes,
		slots:              slots,
		previous:           previous,
	}, nil
}
