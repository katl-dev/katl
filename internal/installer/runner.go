package installer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/nodeidentity"
	"github.com/katl-dev/katl/internal/persistedrecord"
	"github.com/katl-dev/katl/internal/recoverykey"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/imagemount"
	"github.com/katl-dev/katl/internal/installer/confext"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/discovery"
	"github.com/katl-dev/katl/internal/installer/disk"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/kubernetesbundle"
	"github.com/katl-dev/katl/internal/installer/manifest"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/runtimecapability"
	"github.com/katl-dev/katl/internal/targetfacts"
)

type StepID string

const (
	DiscoverInstallerInput StepID = "DiscoverInstallerInput"
	WaitForLocalConfig     StepID = "WaitForLocalConfig"
	LoadManifest           StepID = "LoadManifest"
	SelectNode             StepID = "SelectNode"
	CollectHardwareFacts   StepID = "CollectHardwareFacts"
	VerifyTrust            StepID = "VerifyTrust"
	PlanInstall            StepID = "PlanInstall"
	PrepareDisk            StepID = "PrepareDisk"
	CreatePartitions       StepID = "CreatePartitions"
	FormatFilesystems      StepID = "FormatFilesystems"
	MountTarget            StepID = "MountTarget"
	InstallRootSlot        StepID = "InstallRootSlot"
	InstallBootArtifacts   StepID = "InstallBootArtifacts"
	InstallExtensions      StepID = "InstallExtensions"
	InstallSeed            StepID = "InstallSeed"
	InstallMountUnits      StepID = "InstallMountUnits"
	WriteInstallRecord     StepID = "WriteInstallRecord"
	VerifyTarget           StepID = "VerifyTarget"
	Reboot                 StepID = "Reboot"
)

type Context struct {
	ManifestPath                       string
	StateDir                           string
	TargetRoot                         string
	BootRoot                           string
	Commands                           CommandRunner
	Store                              StateStore
	Manifest                           manifest.Manifest
	LoaderRecord                       *generation.Record
	KatlosImage                        *katlosimage.Payload
	KatlosResolver                     KatlosImageResolver
	MediaKatlosResolver                KatlosImageResolver
	DefaultKatlosImage                 manifest.KatlosImage
	KatlosImageFromMedia               bool
	Discovery                          discovery.DiscoverySource
	HardwareFacts                      discovery.HardwareFacts
	RootProfile                        manifest.RootDiskProfile
	DiskLayout                         *disk.DiskLayoutPlan
	RootSlotPlan                       *disk.RootSlotWritePlan
	RootSlotTarget                     disk.RootSlotDevice
	RootSlotOpener                     disk.RootSlotDeviceOpener
	RootSlotInstaller                  disk.RootSlotInstaller
	CurrentRootSlot                    disk.RootSlot
	RootPartitionUUID                  string
	VolumeBindings                     []generation.VolumeBinding
	GenerationID                       string
	KubeadmConfigs                     map[string]kubeadmconfig.Plan
	NativeEtcFiles                     []confext.NativeEtcFile
	SystemExtensionPayloads            []configapply.SystemExtensionPayload
	SystemExtensionAdmissions          []extensionprovenance.Record
	IdentityRandom                     io.Reader
	EnrollmentRandom                   io.Reader
	Completed                          []StepID
	Chown                              func(path string, uid int, gid int) error
	InputMode                          string
	InputSource                        string
	RequestDigest                      string
	BundleDigest                       string
	SourceDigest                       string
	NodeMaterialDigest                 string
	InstallMaterialDigest              string
	DestructiveStorageAcknowledgements []string
	// RecoveryKeys holds the keys of the volumes this install encrypts. They
	// are never written to the manifest, the records or a log.
	RecoveryKeys map[string]recoverykey.Key
	warnings     []string
	// containerdRuntimes is the effective configuration of the handlers that
	// the selected extensions define.
	containerdRuntimes []configapply.RuntimeField
	encryptedVolumes   []installstatus.EncryptedVolume
	// encryptionDir overrides disk.DefaultKeyDir.
	encryptionDir    string
	HaltIfInstalled  bool
	binding          *DiskBinding
	ReportStep       func(StepID)
	progress         *installProgress
	moduleIndexes    configapply.PreparedModuleIndexes
	extensionEntries []generation.ExtensionEntry
	// runtimeReadsUninventoried says that the selected runtime reads an image
	// recorded without an inventory.
	runtimeReadsUninventoried bool
	imageReleaseAttempted     bool
}

type Step interface {
	ID() StepID
	Run(context.Context, *Context) error
}

type KatlosImageResolver interface {
	ResolveKatlosImage(context.Context, manifest.KatlosImage) (katlosimage.Payload, error)
}

var (
	ErrInstallRefused  = errors.New("install refused")
	ErrInstalledTarget = errors.New("installed KatlOS target detected")
)

type Plan []Step

func DefaultPlan() Plan {
	return NewPlan(PlanOptions{})
}

type PlanOptions struct {
	PreseededManifest bool
}

func NewPlan(options PlanOptions) Plan {
	plan := Plan{
		stubStep{id: DiscoverInstallerInput},
	}

	if !options.PreseededManifest {
		plan = append(plan, stubStep{id: WaitForLocalConfig})
	}

	plan = append(
		plan,
		loadManifestStep{},
		stubStep{id: SelectNode},
		collectHardwareFactsStep{},
		verifyKatlosImageStep{},
		planInstallStep{},
		prepareDiskStep{},
		createPartitionsStep{},
		formatFilesystemsStep{},
		mountTargetStep{},
		installRootSlotStep{},
		installBootArtifactsStep{},
		installExtensionsStep{},
		installSeedStep{},
		installMountUnitsStep{},
		writeInstallRecordStep{},
		verifyTargetStep{},
		rebootStep{},
	)

	return plan
}

func PreseededManifestPlan() Plan {
	return NewPlan(PlanOptions{PreseededManifest: true})
}

func (p Plan) IDs() []StepID {
	ids := make([]StepID, 0, len(p))
	for _, step := range p {
		ids = append(ids, step.ID())
	}
	return ids
}

type Runner struct {
	plan Plan
	ctx  *Context
}

func NewRunner(plan Plan, ctx *Context) Runner {
	return Runner{plan: plan, ctx: ctx}
}

func (r Runner) Run(ctx context.Context) (resultErr error) {
	if r.ctx == nil {
		return fmt.Errorf("installer context is required")
	}
	var currentStep StepID
	defer func() {
		if !r.ctx.imageReleaseAttempted && !imagemount.Retained(resultErr) {
			resultErr = errors.Join(resultErr, r.ctx.closeImage())
		}
		if resultErr != nil && currentStep != "" {
			record, statusErr := recordFailure(context.WithoutCancel(ctx), r.ctx, currentStep, resultErr)
			if statusErr != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("record failure status: %w", statusErr))
			}
			resultErr = &AttemptError{Record: record, Err: fmt.Errorf("%s: %w", currentStep, resultErr)}
		}
	}()
	if r.ctx.Commands == nil {
		return fmt.Errorf("command runner is required")
	}
	if r.ctx.Store == nil {
		return fmt.Errorf("state store is required")
	}
	binding, err := loadDiskBinding(ctx, r.ctx.Store)
	if err != nil {
		return err
	}
	r.ctx.binding = binding

	for _, step := range r.plan {
		currentStep = step.ID()
		if err := r.ctx.startProgress(ctx, step.ID()); err != nil {
			return err
		}
		if r.ctx.ReportStep != nil {
			r.ctx.ReportStep(step.ID())
		}
		err := step.Run(ctx, r.ctx)
		err = errors.Join(err, r.ctx.stopProgress())
		if err != nil {
			return err
		}
	}

	return nil
}

func (install *Context) closeImage() error {
	install.imageReleaseAttempted = true
	// Module preparation must release its consumers before their source image.
	if err := install.moduleIndexes.Close(); err != nil {
		return err
	}
	if install.KatlosImage != nil {
		return install.KatlosImage.Close()
	}
	return nil
}

type loadManifestStep struct{}

func (loadManifestStep) ID() StepID {
	return LoadManifest
}

func (loadManifestStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.ManifestPath == "" {
		return fmt.Errorf("manifest path is required")
	}
	data, err := os.ReadFile(install.ManifestPath)
	if err != nil {
		return fmt.Errorf("open manifest: %w", err)
	}
	install.RequestDigest = installstatus.Digest(data)
	if install.InputSource == "" {
		install.InputSource = install.ManifestPath
	}
	decoded, defaulted, err := manifest.DecodeWithDefaultImage(bytes.NewReader(data), install.DefaultKatlosImage)
	if err != nil {
		return err
	}
	install.Manifest = decoded
	install.KatlosImageFromMedia = defaulted || (!manifest.KatlosImageEmpty(install.DefaultKatlosImage) && decoded.KatlosImage.Equal(install.DefaultKatlosImage))
	digest, err := installstatus.DigestManifest(decoded)
	if err != nil {
		return err
	}
	install.RequestDigest = digest
	if err := refuseChangedInterruptedRequest(install); err != nil {
		return err
	}
	return recordStep(ctx, install, LoadManifest)
}

type collectHardwareFactsStep struct{}

func (collectHardwareFactsStep) ID() StepID {
	return CollectHardwareFacts
}

func (collectHardwareFactsStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.Discovery != nil {
		facts, err := install.Discovery.Discover(ctx)
		if err != nil {
			return err
		}
		install.HardwareFacts = facts
	}
	return recordStep(ctx, install, CollectHardwareFacts)
}

type verifyKatlosImageStep struct{}

func (verifyKatlosImageStep) ID() StepID {
	return VerifyTrust
}

func (verifyKatlosImageStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if err := systemextensionbundle.ValidateAdmissions(install.Manifest.Node, install.SystemExtensionAdmissions); err != nil {
		return fmt.Errorf("verify extension admissions before disk preparation: %w", err)
	}
	resolver := install.KatlosResolver
	if install.KatlosImageFromMedia && install.MediaKatlosResolver != nil {
		resolver = install.MediaKatlosResolver
	}
	if resolver != nil {
		payload, err := resolver.ResolveKatlosImage(ctx, install.Manifest.KatlosImage)
		if err != nil {
			return err
		}
		install.KatlosImage = &payload
		install.imageReleaseAttempted = false
	}
	if err := verifyRuntimeCapabilities(install); err != nil {
		return err
	}
	release := install.Manifest.KatlosImage.ExtensionRelease
	if install.KatlosImage != nil {
		release = install.KatlosImage.Index.ExtensionRelease
	}
	if err := systemextensionbundle.RequireAdmissions(install.Manifest.Node, install.SystemExtensionAdmissions, release); err != nil {
		return fmt.Errorf("verify extension admissions before disk preparation: %w; recompile the original ClusterConfig with the current katlctl, then run katlctl install apply again", err)
	}
	if install.KatlosImage != nil {
		payload := install.KatlosImage
		target := generation.RootSelection{
			RuntimeVersion:        payload.Index.Version,
			Architecture:          payload.Index.Architecture,
			Flavour:               payload.Index.Flavour,
			RuntimeInterface:      payload.Index.RuntimeInterface,
			RuntimeArtifactSHA256: payload.Runtime.SHA256,
		}
		if err := configapply.ValidateSystemExtensionMaterials(target, payload.Index.ExtensionRelease, install.Manifest.Node.SystemExtensions, install.SystemExtensionPayloads); err != nil {
			return fmt.Errorf("verify selected extensions before disk preparation: %w", err)
		}
		sysexts, _, err := configapply.PlanSystemExtensions("0", target, payload.Index.ExtensionRelease, install.Manifest.Node.SystemExtensions, install.SystemExtensionPayloads)
		if err != nil {
			return err
		}
		// Recorded before the disk is touched, so that no record failure can
		// follow disk preparation. The materials are validated, so each holds
		// the bytes of its digest.
		runtime := systemextensionbundle.Runtime{
			Root:        target,
			TargetFacts: payload.MeasuredFacts,
		}
		install.extensionEntries, err = systemextensionbundle.CandidateRecords(install.Manifest.Node.SystemExtensions, systemextensionbundle.SourceGeneration{}, configapply.RecordContent(install.SystemExtensionPayloads), runtime)
		if err != nil {
			return fmt.Errorf("record selected extensions before disk preparation: %w. Remove the extension from systemExtensions or select another bundle of it, then run katlctl install apply again", err)
		}
		if err := systemextensionbundle.Decide(runtime, install.Manifest.Node, install.extensionEntries); err != nil {
			return fmt.Errorf("check selected extensions before disk preparation: %w", err)
		}
		// An image without readable facts states no legacy rule.
		if facts, err := payload.MeasuredFacts(); err == nil {
			install.warnings = systemextensionbundle.LegacyWarnings(facts.Policy, install.Manifest.Node.SystemExtensions, install.extensionEntries)
		}
		install.runtimeReadsUninventoried = runtimecapability.Declares(payload.ReadRuntimeMember, targetfacts.ExtensionRecordsV2Capability)
		sources := map[string]string{}
		if install.Manifest.Node.ControlPlaneEndpoint != nil {
			ref, err := payload.EndpointAdvertiserExtensionRef("/var/lib/katl/generations/0/sysext/endpoint-advertiser.raw")
			if err != nil {
				return err
			}
			sysexts = append(sysexts, ref)
			sources[ref.Path] = payload.ComponentPath(payload.EndpointAdvertiser)
		}
		install.moduleIndexes, err = configapply.PrepareModuleIndexes(ctx, configapply.ModuleIndexRequest{
			Root:             install.TargetRoot,
			GenerationID:     "0",
			Runtime:          target,
			Release:          payload.Index.ExtensionRelease,
			RuntimeImagePath: payload.ComponentPath(payload.Runtime),
			Extensions:       install.Manifest.Node.SystemExtensions,
			Sysexts:          sysexts,
			Sources:          sources,
			Materials:        install.SystemExtensionPayloads,
			WorkDir:          install.StateDir,
		})
		if err != nil {
			return fmt.Errorf("prepare selected modules before disk preparation: %w", err)
		}
		report, err := checkInstallExtensionPaths(ctx, install, runtime, sysexts, sources)
		if err != nil {
			return fmt.Errorf("check selected extensions before disk preparation: %w", err)
		}
		install.warnings = append(install.warnings, report.Warnings...)
		install.containerdRuntimes = report.ContainerdRuntimes
	}
	return recordStep(ctx, install, VerifyTrust)
}

// checkInstallExtensionPaths refuses a selection whose paths conflict on the
// image being installed, and returns what the operator is told about one that it
// admits. sources holds the Katl images that are not yet at their generation
// paths.
func checkInstallExtensionPaths(ctx context.Context, install *Context, runtime systemextensionbundle.Runtime, sysexts []generation.ExtensionRef, sources map[string]string) (configapply.SystemExtensionReport, error) {
	if len(install.extensionEntries) == 0 {
		return configapply.SystemExtensionReport{}, nil
	}
	layers, err := generation.RecordStagedLayers(ctx, sysexts, sources, nil, install.moduleIndexes.Generated())
	if err != nil {
		return configapply.SystemExtensionReport{}, err
	}
	return configapply.CheckSystemExtensionPaths(configapply.SystemExtensionPaths{
		TargetFacts: runtime.TargetFacts,
		Node:        install.Manifest.Node,
		Records:     install.extensionEntries,
		Layers:      layers,
	})
}

type planInstallStep struct{}

func (planInstallStep) ID() StepID {
	return PlanInstall
}

func (planInstallStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.KatlosImage != nil && len(install.HardwareFacts.BlockDevices) > 0 {
		// Plan against disks as they are now, not as they were before the
		// image download, so nothing slow separates planning from mutation.
		if install.Discovery != nil {
			facts, err := install.Discovery.Discover(ctx)
			if err != nil {
				return fmt.Errorf("rediscover hardware before planning: %w", err)
			}
			install.HardwareFacts = facts
		}
		if err := planInstall(install); err != nil {
			return err
		}
		if install.HaltIfInstalled && targetHasKatlOS(install.HardwareFacts, install.DiskLayout.TargetDiskPath) {
			return fmt.Errorf("%w on %s; boot the installed disk, or explicitly reinstall with katlctl install apply", ErrInstalledTarget, install.DiskLayout.TargetDiskPath)
		}
	}
	return recordStep(ctx, install, PlanInstall)
}

func targetHasKatlOS(facts discovery.HardwareFacts, targetPath string) bool {
	for _, device := range facts.BlockDevices {
		if device.Path != targetPath {
			continue
		}
		for _, partition := range device.Partitions {
			switch partition.GPTLabel {
			case disk.GPTLabelESP, disk.GPTLabelRootA, disk.GPTLabelRootB, disk.GPTLabelState:
				return true
			}
		}
	}
	return false
}

func planInstall(install *Context) error {
	profile := install.RootProfile
	layoutRequest, err := manifest.BuildDiskLayoutRequest(install.Manifest, profile, runtimeRootSizeMiB(install.KatlosImage.Runtime.SizeBytes))
	if err != nil {
		return err
	}
	// A rerun after destructive mutation must reuse the disk the first attempt
	// resolved: its GPT GUID is gone, and a weak selector could now match
	// another disk.
	if install.binding != nil {
		retained := install.binding.TargetDisk
		layoutRequest.RetainedTarget = &retained
		for i, volume := range layoutRequest.Volumes {
			if target, ok := install.binding.Volumes[volume.Name]; ok {
				layoutRequest.Volumes[i].Retained = &target
			}
		}
	}
	layout, err := disk.PlanDiskLayout(install.HardwareFacts, layoutRequest)
	if err != nil {
		if install.binding != nil {
			return fmt.Errorf("%w; %s", err, diskChangeNote(install))
		}
		return err
	}
	rootPlan, err := disk.PlanRootSlotWrite(layout, disk.RootSlotWriteRequest{
		RuntimeArtifact: install.KatlosImage.RuntimeArtifact(),
		CurrentSlot:     install.CurrentRootSlot,
	})
	if err != nil {
		return err
	}
	install.DiskLayout = &layout
	install.RootSlotPlan = &rootPlan

	if strings.TrimSpace(install.RootPartitionUUID) != "" {
		record, err := firstInstallRecordFromImage(*install.KatlosImage, rootPlan, install)
		if err != nil {
			return err
		}
		install.LoaderRecord = &record
	}
	return nil
}

func firstInstallRecordFromImage(payload katlosimage.Payload, rootPlan disk.RootSlotWritePlan, install *Context) (generation.Record, error) {
	generationID := "0"
	request, err := payload.FirstInstallRequest(katlosimage.FirstInstallRequest{
		GenerationID:             generationID,
		RootSlot:                 string(rootPlan.Slot),
		RootPartitionUUID:        install.RootPartitionUUID,
		UKIPath:                  generation.UKIDirectory + "/katl-" + generationID + ".efi",
		CreatedAt:                timeNow(),
		EnableEndpointAdvertiser: install.Manifest.Node.ControlPlaneEndpoint != nil,
		KernelCommandLine:        install.Manifest.Node.Kernel.CommandLine,
	})
	if err != nil {
		return generation.Record{}, err
	}
	record := generation.Record{
		ExtensionRelease:            request.ExtensionRelease,
		APIVersion:                  generation.APIVersion,
		Kind:                        generation.Kind,
		GenerationID:                request.GenerationID,
		RuntimeVersion:              request.Root.RuntimeVersion,
		Root:                        request.Root,
		Boot:                        generation.BootSelection{UKIPath: request.UKIPath},
		Sysexts:                     request.Sysexts,
		KernelCommandLine:           request.KernelCommandLine,
		ConfiguredKernelCommandLine: request.ConfiguredKernelCommandLine,
		VolumeBindings:              append([]generation.VolumeBinding(nil), install.VolumeBindings...),
		CreatedAt:                   request.CreatedAt,
		BootState:                   "pending",
		HealthState:                 "unknown",
	}
	for _, sysext := range record.Sysexts {
		if err := generation.ValidatePair(record.Root, sysext); err != nil {
			return generation.Record{}, err
		}
	}
	return record, nil
}

func runtimeRootSizeMiB(sizeBytes int64) uint64 {
	if sizeBytes <= 0 {
		return 0
	}
	const mib = 1024 * 1024
	return uint64((sizeBytes + mib - 1) / mib)
}

type prepareDiskStep struct{}

func (prepareDiskStep) ID() StepID {
	return PrepareDisk
}

func (prepareDiskStep) Run(ctx context.Context, install *Context) error {
	if err := revalidateTargetDisk(ctx, install); err != nil {
		return fmt.Errorf("%w: before wiping, %w; %s. Check the disks attached to the node, then rerun katlctl install apply", ErrInstallRefused, err, diskChangeNote(install))
	}
	if err := checkEncryption(ctx, install); err != nil {
		return err
	}
	// The only destructive command here is the first one, after every volume
	// check, so a volume refused here has changed nothing.
	if err := executeDiskGroup(ctx, install, disk.PrepareOperations); err != nil {
		if !errors.Is(err, disk.ErrVolumeRefused) {
			return err
		}
		return fmt.Errorf("%w: before wiping, %w; %s. Check the disks attached to the node, then rerun katlctl install apply", ErrInstallRefused, err, diskChangeNote(install))
	}
	return recordStep(ctx, install, PrepareDisk)
}

// revalidateTargetDisk rediscovers hardware immediately before a destructive
// disk group and fails unless the planned disk is still the same, still
// matches the selector, and is still safe to overwrite. udev settles first so
// aliases dropped while the kernel rereads partitions are back.
func revalidateTargetDisk(ctx context.Context, install *Context) error {
	if install.DiskLayout == nil {
		return nil
	}
	if install.Discovery == nil {
		return fmt.Errorf("hardware discovery is required to revalidate target disk %s", install.DiskLayout.TargetDiskPath)
	}
	if err := install.Commands.Run(ctx, "udevadm", "settle"); err != nil {
		return fmt.Errorf("settle udev before revalidating target disk: %w", err)
	}
	facts, err := install.Discovery.Discover(ctx)
	if err != nil {
		return fmt.Errorf("rediscover target disk: %w", err)
	}
	if _, err := discovery.MatchRetainedDisk(facts, install.DiskLayout.TargetDisk, install.Manifest.Install.TargetDisk.Target()); err != nil {
		return fmt.Errorf("revalidate target disk: %w", err)
	}
	return nil
}

type createPartitionsStep struct{}

func (createPartitionsStep) ID() StepID {
	return CreatePartitions
}

func (createPartitionsStep) Run(ctx context.Context, install *Context) error {
	if err := revalidateTargetDisk(ctx, install); err != nil {
		return fmt.Errorf("before partitioning, %w; the disk was wiped but not repartitioned. Check the disks attached to the node, then boot the installer again and rerun katlctl install apply", err)
	}
	if err := executeDiskGroup(ctx, install, disk.PartitionOperations); err != nil {
		return volumeRefusedAfterWipe(err)
	}
	if err := bindSystemPartitions(ctx, install); err != nil {
		return fmt.Errorf("after partitioning, %w; nothing was mounted and no root image or boot files were written. Check the disks attached to the node, then boot the installer again and rerun katlctl install apply", err)
	}
	return recordStep(ctx, install, CreatePartitions)
}

// bindSystemPartitions pins every later install step to the PARTUUIDs of the
// partitions just created on the target disk.
func bindSystemPartitions(ctx context.Context, install *Context) error {
	if install.DiskLayout == nil {
		return nil
	}
	if install.Discovery == nil {
		return fmt.Errorf("hardware discovery is required to bind the partitions on target disk %s", install.DiskLayout.TargetDiskPath)
	}
	facts, err := install.Discovery.Discover(ctx)
	if err != nil {
		return fmt.Errorf("rediscover target disk partitions: %w", err)
	}
	bound, err := disk.BindSystemPartitions(facts, *install.DiskLayout)
	if err != nil {
		return err
	}
	install.DiskLayout.PartitionUUIDs = bound
	return nil
}

// volumeRefusedAfterWipe adds the recovery an operator needs when a volume
// disk check fails after the system disk was wiped.
func volumeRefusedAfterWipe(err error) error {
	if errors.Is(err, disk.ErrVolumeRefused) {
		return fmt.Errorf("%w; the system disk was wiped. Check the disks attached to the node, then boot the installer again and rerun katlctl install apply", err)
	}
	return err
}

type formatFilesystemsStep struct{}

func (formatFilesystemsStep) ID() StepID {
	return FormatFilesystems
}

func (formatFilesystemsStep) Run(ctx context.Context, install *Context) error {
	if err := executeDiskGroup(ctx, install, disk.FormatOperations); err != nil {
		return volumeRefusedAfterWipe(err)
	}
	if err := bindInstalledVolumes(ctx, install); err != nil {
		return fmt.Errorf("after formatting, %w; no volume was mounted. Check the disks attached to the node, then boot the installer again and rerun katlctl install apply", err)
	}
	return recordStep(ctx, install, FormatFilesystems)
}

func bindInstalledVolumes(ctx context.Context, install *Context) error {
	if install.DiskLayout != nil && len(install.DiskLayout.VolumeMounts) > 0 {
		if install.Discovery == nil {
			return fmt.Errorf("hardware discovery is required to bind installed volumes")
		}
		if err := install.Commands.Run(ctx, "udevadm", "settle"); err != nil {
			return fmt.Errorf("settle udev before binding installed volumes: %w", err)
		}
		facts, err := install.Discovery.Discover(ctx)
		if err != nil {
			return fmt.Errorf("rediscover installed volumes: %w", err)
		}
		plans, diskBindings, err := disk.BindVolumePlans(facts, install.DiskLayout.VolumeMounts)
		if err != nil {
			return err
		}
		bindings := make([]generation.VolumeBinding, 0, len(diskBindings))
		for _, binding := range diskBindings {
			bindings = append(bindings, generation.VolumeBinding{
				Name: binding.Name, PartitionUUID: binding.PartitionUUID, FilesystemUUID: binding.FilesystemUUID,
			})
		}
		install.HardwareFacts = facts
		install.DiskLayout.VolumeMounts = plans
		install.VolumeBindings = bindings
	}
	return nil
}

type mountTargetStep struct{}

func (mountTargetStep) ID() StepID {
	return MountTarget
}

func (mountTargetStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	result, err := executeDiskGroupResult(ctx, install, disk.MountOperations)
	if err != nil {
		return volumeRefusedAfterWipe(err)
	}
	if result.Boot != nil && strings.TrimSpace(result.Boot.RootPartitionUUID) != "" {
		install.RootPartitionUUID = result.Boot.RootPartitionUUID
	}
	if install.KatlosImage != nil && install.RootSlotPlan != nil && install.LoaderRecord == nil {
		if strings.TrimSpace(install.RootPartitionUUID) == "" {
			label := install.RootSlotPlan.TargetPartition.GPTLabel
			var uuid string
			if install.DiskLayout != nil {
				uuid = install.DiskLayout.PartitionUUIDs[label]
			}
			if uuid == "" {
				return fmt.Errorf("root partition %s is not bound to the target disk", label)
			}
			install.RootPartitionUUID = uuid
		}
		record, err := firstInstallRecordFromImage(*install.KatlosImage, *install.RootSlotPlan, install)
		if err != nil {
			return err
		}
		install.LoaderRecord = &record
	}
	return recordStep(ctx, install, MountTarget)
}

func executeDiskGroup(ctx context.Context, install *Context, group disk.DiskOperationGroup) error {
	_, err := executeDiskGroupResult(ctx, install, group)
	return err
}

func executeDiskGroupResult(ctx context.Context, install *Context, group disk.DiskOperationGroup) (disk.DiskExecutionResult, error) {
	select {
	case <-ctx.Done():
		return disk.DiskExecutionResult{}, ctx.Err()
	default:
	}
	if install.DiskLayout == nil {
		return disk.DiskExecutionResult{}, nil
	}
	executor := diskExecutor(install)
	executor.BeforeOperation = func(operation disk.DiskOperation) error {
		if operation.Destructive {
			// Saved before the command runs, so a change is never unrecorded.
			if err := bindDisk(ctx, install); err != nil {
				return err
			}
		}
		return install.reportDiskOperation(operation)
	}
	result, err := executor.ExecuteGroup(ctx, diskExecutionRequest(install), group)
	if err != nil {
		return disk.DiskExecutionResult{}, err
	}
	return result, nil
}

func diskExecutor(install *Context) disk.DiskExecutor {
	return disk.DiskExecutor{Commands: install.Commands, Discovery: install.Discovery, KeyDir: install.encryptionDir}
}

func diskExecutionRequest(install *Context) disk.DiskExecutionRequest {
	return disk.DiskExecutionRequest{
		Plan:              *install.DiskLayout,
		AllowDestructive:  install.Manifest.Install.WipeTarget,
		TargetMountPrefix: install.TargetRoot,
		Keys:              install.RecoveryKeys,
	}
}

type installRootSlotStep struct{}

func (installRootSlotStep) ID() StepID {
	return InstallRootSlot
}

func (installRootSlotStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.KatlosImage == nil && install.RootSlotPlan == nil {
		return recordStep(ctx, install, InstallRootSlot)
	}
	if install.KatlosImage == nil {
		return fmt.Errorf("KatlOS image payload is required to install root slot")
	}
	if install.RootSlotPlan == nil {
		return fmt.Errorf("root slot plan is required")
	}
	target := install.RootSlotTarget
	var closeTarget func() error
	if target == nil && install.RootSlotOpener != nil {
		if install.DiskLayout == nil {
			return fmt.Errorf("disk layout is required to locate root slot %s", install.RootSlotPlan.TargetPartition.GPTLabel)
		}
		device, err := disk.SystemPartitionDevice(*install.DiskLayout, install.RootSlotPlan.TargetPartition.GPTLabel)
		if err != nil {
			return err
		}
		opened, err := install.RootSlotOpener.OpenRootSlotDevice(ctx, device)
		if err != nil {
			return err
		}
		target = opened
		if closer, ok := opened.(io.Closer); ok {
			closeTarget = closer.Close
		}
	}
	if target == nil {
		return fmt.Errorf("root slot target is required")
	}
	if closeTarget != nil {
		defer closeTarget()
	}
	source, err := os.Open(install.KatlosImage.ComponentPath(install.KatlosImage.Runtime))
	if err != nil {
		return fmt.Errorf("open runtime root component: %w", err)
	}
	defer source.Close()
	installer := install.RootSlotInstaller
	if installer == nil {
		installer = func(context.Context, disk.RootSlotInstallRequest) (disk.RootSlotInstallResult, error) {
			return disk.WriteRootSlot(disk.RootSlotInstallRequest{
				Plan:     *install.RootSlotPlan,
				Artifact: source,
				Target:   target,
			})
		}
	}
	if _, err := installer(ctx, disk.RootSlotInstallRequest{
		Plan:     *install.RootSlotPlan,
		Artifact: source,
		Target:   target,
	}); err != nil {
		return err
	}
	return recordStep(ctx, install, InstallRootSlot)
}

type installBootArtifactsStep struct{}

func (installBootArtifactsStep) ID() StepID {
	return InstallBootArtifacts
}

func (installBootArtifactsStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.KatlosImage == nil {
		return recordStep(ctx, install, InstallBootArtifacts)
	}
	if install.LoaderRecord == nil {
		return fmt.Errorf("loader generation record is required to install boot artifacts")
	}
	target, err := targetPathForAbsolute(install.TargetRoot, install.LoaderRecord.Boot.UKIPath)
	if err != nil {
		return err
	}
	if err := copyVerifiedComponent(install.KatlosImage.ComponentPath(install.KatlosImage.Boot), target, install.KatlosImage.Boot); err != nil {
		return err
	}
	return recordStep(ctx, install, InstallBootArtifacts)
}

type installExtensionsStep struct{}

func (installExtensionsStep) ID() StepID {
	return InstallExtensions
}

func (installExtensionsStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.LoaderRecord == nil {
		return fmt.Errorf("loader generation record is required to install extensions")
	}
	if install.KatlosImage != nil && install.Manifest.Node.SystemRole == "control-plane" {
		artifact, err := endpointAdvertiserArtifact(*install.KatlosImage)
		if err != nil {
			return err
		}
		cacheTarget, err := targetPathForAbsolute(install.TargetRoot, artifact.Extension.Path)
		if err != nil {
			return err
		}
		if err := copyVerifiedComponent(install.KatlosImage.ComponentPath(install.KatlosImage.EndpointAdvertiser), cacheTarget, install.KatlosImage.EndpointAdvertiser); err != nil {
			return err
		}
		if err := writeEndpointAdvertiserArtifact(install.TargetRoot, artifact); err != nil {
			return err
		}
		for _, extension := range install.LoaderRecord.Sysexts {
			if extension.Name != katlosimage.EndpointAdvertiserName {
				continue
			}
			target, err := targetPathForAbsolute(install.TargetRoot, extension.Path)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create endpoint advertiser sysext directory: %w", err)
			}
			if err := linkOrCopyInstalledArtifact(cacheTarget, target); err != nil {
				return err
			}
		}
	}
	userSysexts, bundledConfexts, err := configapply.MaterializeSystemExtensions(
		install.TargetRoot,
		install.LoaderRecord.GenerationID,
		install.LoaderRecord.Root,
		install.LoaderRecord.ExtensionRelease,
		install.Manifest.Node.SystemExtensions,
		install.SystemExtensionPayloads,
	)
	if err != nil {
		return err
	}
	install.LoaderRecord.Sysexts = append(install.LoaderRecord.Sysexts, userSysexts...)
	if err := install.moduleIndexes.Materialize(install.TargetRoot); err != nil {
		return err
	}
	if install.moduleIndexes.Path != "" {
		install.LoaderRecord.Sysexts = append(install.LoaderRecord.Sysexts, install.moduleIndexes.Ref)
	}
	install.LoaderRecord.BundledConfexts = bundledConfexts
	if err := generation.ValidateRecord(*install.LoaderRecord); err != nil {
		return err
	}
	return recordStep(ctx, install, InstallExtensions)
}

func linkOrCopyInstalledArtifact(source, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	sourceInfo, err := os.Stat(source)
	if err != nil {
		return err
	}
	if targetInfo, err := os.Stat(target); err == nil {
		if os.SameFile(sourceInfo, targetInfo) {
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
	sourceFile, err := os.Open(source)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	targetFile, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(targetFile, sourceFile)
	closeErr := targetFile.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func targetPathForAbsolute(root string, path string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("target root is required")
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("target path %q must be absolute", path)
	}
	clean := filepath.Clean(path)
	if clean == string(filepath.Separator) {
		return "", fmt.Errorf("target path must not be root")
	}
	return filepath.Join(root, strings.TrimPrefix(clean, string(filepath.Separator))), nil
}

func copyVerifiedComponent(source string, target string, component katlosimage.Component) error {
	info, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("stat %s component: %w", component.Name, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s component is not a regular file", component.Name)
	}
	if info.Size() != component.SizeBytes {
		return fmt.Errorf("%s component size %d does not match index %d", component.Name, info.Size(), component.SizeBytes)
	}
	src, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open %s component: %w", component.Name, err)
	}
	defer src.Close()
	hash := sha256.New()
	// The UKI must be durable before the loader entry that names it is written.
	if err := persistedrecord.WriteReaderAtomic(target, io.TeeReader(src, hash), 0o644); err != nil {
		return fmt.Errorf("copy %s component: %w", component.Name, err)
	}
	copied, err := os.Stat(target)
	if err != nil {
		return fmt.Errorf("stat %s target: %w", component.Name, err)
	}
	if written := copied.Size(); written != component.SizeBytes {
		return fmt.Errorf("copy %s component wrote %d bytes, want %d", component.Name, written, component.SizeBytes)
	}
	got := hex.EncodeToString(hash.Sum(nil))
	if got != component.SHA256 {
		return fmt.Errorf("%s component digest %s does not match index %s", component.Name, got, component.SHA256)
	}
	return nil
}

type installSeedStep struct{}

func (installSeedStep) ID() StepID {
	return InstallSeed
}

func (installSeedStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.TargetRoot == "" {
		return fmt.Errorf("target root is required")
	}
	request := nodeidentity.IdentityRequest{
		AuthorizedKeys:    install.Manifest.Node.Identity.SSH.AuthorizedKeys,
		InventoryNodeName: inventoryNodeName(install.Manifest),
		Management:        managementidentity.NodeCredentials(install.Manifest.Node.Identity.Management),
		Random:            install.IdentityRandom,
		EnrollmentRandom:  install.EnrollmentRandom,
	}
	identity, err := nodeidentity.WriteIdentity(install.TargetRoot, request)
	if err != nil {
		return err
	}
	if install.LoaderRecord != nil {
		bootRoot := install.BootRoot
		if bootRoot == "" {
			bootRoot = filepath.Join(install.TargetRoot, "efi")
		}
		path, err := generation.WriteEntry(bootRoot, generation.LoaderRequest{Record: *install.LoaderRecord, MachineID: identity.MachineID})
		if err != nil {
			return err
		}
		entryPath, err := bootRelativePath(bootRoot, path)
		if err != nil {
			return err
		}
		install.LoaderRecord.Boot.LoaderEntryPath = entryPath
	}

	return recordStep(ctx, install, InstallSeed)
}

type installMountUnitsStep struct{}

func (installMountUnitsStep) ID() StepID {
	return InstallMountUnits
}

func (installMountUnitsStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.LoaderRecord == nil {
		return fmt.Errorf("loader generation record is required to install mount units")
	}
	extraMounts, err := installedExtraMounts(install)
	if err != nil {
		return err
	}
	if _, err := generation.WriteState(install.TargetRoot, generation.StateRequest{
		ExtraMounts: extraMounts,
	}); err != nil {
		return err
	}
	return recordStep(ctx, install, InstallMountUnits)
}

type writeInstallRecordStep struct{}

func (writeInstallRecordStep) ID() StepID {
	return WriteInstallRecord
}

func (writeInstallRecordStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.LoaderRecord == nil {
		return fmt.Errorf("loader generation record is required to materialize generated confext")
	}
	extraMounts, err := installedExtraMounts(install)
	if err != nil {
		return err
	}
	result, err := renderInstallGeneration(installGenerationRequest{
		TargetRoot:        install.TargetRoot,
		Manifest:          install.Manifest,
		ExtraMounts:       extraMounts,
		KubeadmConfigs:    install.KubeadmConfigs,
		NativeEtcFiles:    install.NativeEtcFiles,
		KubernetesVersion: installedKubernetesPayloadVersion(install),
		Record:            *install.LoaderRecord,
		Chown:             install.Chown,
	})
	if err != nil {
		return err
	}
	install.LoaderRecord = &result.Record
	if err := writeInstalledManifest(install.TargetRoot, result.Record.GenerationID, install.Manifest); err != nil {
		return err
	}
	if _, err := WriteClusterIntent(ClusterIntentRequest{
		TargetRoot:         install.TargetRoot,
		Manifest:           install.Manifest,
		KubeadmConfigs:     install.KubeadmConfigs,
		KubernetesVersion:  installedKubernetesPayloadVersion(install),
		GenerationID:       result.Record.GenerationID,
		RequestDigest:      install.RequestDigest,
		InstalledAt:        result.Record.CreatedAt,
		TargetDiskStableID: targetDiskStableID(install.Manifest.Install.TargetDisk),
	}); err != nil {
		return err
	}
	spec := generation.SpecFromRecord(result.Record)
	records, err := generation.AttachLayers(ctx, install.TargetRoot, spec, generation.RuntimeExtensionRecords(generation.ExtensionRecords{Extensions: install.extensionEntries, Admissions: install.SystemExtensionAdmissions}, install.runtimeReadsUninventoried), install.moduleIndexes.Generated())
	if err != nil {
		return err
	}
	if err := generation.Initialize(install.TargetRoot, spec, records); err != nil {
		return err
	}
	return recordStep(ctx, install, WriteInstallRecord)
}

// installedExtraMounts persists each volume by the source BindVolumePlans
// assigned, and refuses a volume that was never bound.
func installedExtraMounts(install *Context) ([]generation.ExtraMountRequest, error) {
	if install.DiskLayout == nil {
		return nil, nil
	}
	extraMounts := make([]generation.ExtraMountRequest, 0, len(install.DiskLayout.VolumeMounts))
	for _, mount := range install.DiskLayout.VolumeMounts {
		if mount.MountSource == "" {
			return nil, fmt.Errorf("volume %q is not bound to a partition on disk %s", mount.Name, mount.Disk.Path)
		}
		request := generation.ExtraMountRequest{
			Source:     mount.MountSource,
			Path:       mount.MountPath,
			Filesystem: mount.Filesystem,
		}
		if mount.Encrypted {
			request.Mapping = disk.VolumeMapping(mount.Name)
		}
		extraMounts = append(extraMounts, request)
	}
	return extraMounts, nil
}

func writeInstalledManifest(targetRoot, generationID string, installManifest manifest.Manifest) error {
	data, err := manifest.Persist(installManifest).Encode()
	if err != nil {
		return fmt.Errorf("encode install manifest: %w", err)
	}
	targets := []string{
		filepath.Join(filepath.Clean(targetRoot), "var/lib/katl/install/manifest.json"),
		filepath.Join(filepath.Clean(targetRoot), "var/lib/katl/generations", generationID, "manifest.json"),
	}
	for _, target := range targets {
		if err := persistedrecord.WriteFileAtomic(target, data, 0o644); err != nil {
			return fmt.Errorf("write install manifest: %w", err)
		}
	}
	return nil
}

type verifyTargetStep struct{}

func (verifyTargetStep) ID() StepID {
	return VerifyTarget
}

func (verifyTargetStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if install.DiskLayout != nil {
		if install.Discovery == nil {
			return fmt.Errorf("discovery source is required to verify target layout")
		}
		facts, err := install.Discovery.Discover(ctx)
		if err != nil {
			return err
		}
		install.HardwareFacts = facts
		if err := disk.ValidateAppliedLayoutAt(facts, *install.DiskLayout, install.TargetRoot); err != nil {
			return err
		}
		if err := reportEncryption(install, facts); err != nil {
			return err
		}
	}
	if install.LoaderRecord != nil {
		if err := installstatus.ValidateCleanGenerationZero(install.TargetRoot, install.LoaderRecord.GenerationID); err != nil {
			return fmt.Errorf("verify initial bootstrap state: %w", err)
		}
	}
	return recordStep(ctx, install, VerifyTarget)
}

type rebootStep struct{}

func (rebootStep) ID() StepID {
	return Reboot
}

func (rebootStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if err := install.closeImage(); err != nil {
		return fmt.Errorf("release install image before reboot: %w", err)
	}
	// The vfat boot partitions have no journal, so firmware reads whatever is
	// on disk at the reset. Unmounting flushes them and leaves nothing that can
	// write to them afterwards; the reboot is not requested if one stays mounted.
	if install.DiskLayout != nil {
		for _, path := range disk.BootMountPaths(*install.DiskLayout, install.TargetRoot) {
			if err := install.Commands.Run(ctx, "umount", path); err != nil {
				return fmt.Errorf("the node was not rebooted. Check what holds the mount open, then boot the installer again and rerun katlctl install apply; unmount %s before reboot: %w", path, err)
			}
		}
	}
	if err := install.Commands.Run(ctx, "sync"); err != nil {
		return fmt.Errorf("sync install state: %w", err)
	}
	// The delay leaves the handoff API alive long enough for operators to
	// observe the terminal state before the installer disappears. A transient
	// timer keeps it outside the installer state machine.
	if err := install.Commands.Run(ctx, "systemd-run", "--unit=katl-installer-reboot", "--on-active=2s", "systemctl", "--no-block", "reboot"); err != nil {
		return fmt.Errorf("request system reboot: %w", err)
	}
	// reboot-requested is published only once the reboot is scheduled, because
	// katlctl takes it as a finished install. An attempt that cannot publish it
	// is reported failed, so the node must then not reboot.
	if err := recordStep(ctx, install, Reboot); err != nil {
		cancelErr := install.Commands.Run(context.WithoutCancel(ctx), "systemctl", "stop", "katl-installer-reboot.timer")
		return errors.Join(fmt.Errorf("persist reboot status: %w", err), cancelErr)
	}
	return nil
}

type stubStep struct {
	id StepID
}

func (s stubStep) ID() StepID {
	return s.id
}

func (s stubStep) Run(ctx context.Context, install *Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	return recordStep(ctx, install, s.id)
}

func recordStep(ctx context.Context, install *Context, id StepID) error {
	if err := install.stopProgress(); err != nil {
		return err
	}
	install.Completed = append(install.Completed, id)
	record := statusFromContext(install, statusForStep(id), id, nil)
	if err := saveStatus(ctx, install, record); err != nil {
		return err
	}
	return writeTargetStatus(ctx, install, id, record)
}

// recordFailure returns the record even when it could not be saved.
func recordFailure(ctx context.Context, install *Context, id StepID, err error) (installstatus.Record, error) {
	record := statusFromContext(install, failureState(install, err), id, err)
	if saveErr := saveStatus(ctx, install, record); saveErr != nil {
		return record, saveErr
	}
	return record, writeTargetStatus(ctx, install, id, record)
}

// saveStatus publishes the attempt's encrypted volumes, warnings and containerd
// handlers before its record, so a reader that sees the record sees them too.
func saveStatus(ctx context.Context, install *Context, record installstatus.Record) error {
	if err := install.Store.SaveEncryptedVolumes(ctx, install.encryptedVolumes); err != nil {
		return err
	}
	if err := install.Store.SaveWarnings(ctx, install.warnings); err != nil {
		return err
	}
	if err := install.Store.SaveContainerdRuntimes(ctx, install.containerdRuntimes); err != nil {
		return err
	}
	return install.Store.SaveStatus(ctx, record)
}

func statusFromContext(install *Context, state string, current StepID, err error) installstatus.Record {
	record := installstatus.New(state, timeNow())
	record.CurrentStep = string(current)
	record.CompletedSteps = stepStrings(install.Completed)
	record.InputMode = install.InputMode
	record.InputSource = installstatus.RedactSource(install.InputSource)
	record.RequestDigest = install.RequestDigest
	record.BundleDigest = install.BundleDigest
	record.SourceDigest = install.SourceDigest
	record.NodeMaterialDigest = install.NodeMaterialDigest
	record.InstallMaterialDigest = install.InstallMaterialDigest
	record.KatlosImage = installstatus.ImageFromManifest(install.Manifest)
	record.TargetDiskStableID = targetDiskStableID(install.Manifest.Install.TargetDisk)
	switch {
	case install.binding != nil:
		target := install.binding.TargetDisk
		record.TargetDisk = &target
	case install.DiskLayout != nil:
		target := install.DiskLayout.TargetDisk
		record.TargetDisk = &target
	}
	record.WipeTargetAccepted = install.Manifest.Install.WipeTarget
	record.DestructiveMutation = install.binding != nil
	if install.LoaderRecord != nil {
		record.SelectedRootSlot = install.LoaderRecord.Root.Slot
		record.InstalledGeneration = install.LoaderRecord.GenerationID
		record.BootArtifactVersion = install.LoaderRecord.Boot.UKIPath
	}
	if err != nil {
		describeFailure(&record, err)
	}
	return record
}

func statusForStep(id StepID) string {
	if id == WaitForLocalConfig {
		return installstatus.StateWaitingForConfig
	}
	if id == Reboot {
		return installstatus.StateRebootRequested
	}
	return installstatus.StateRunning
}

func failureState(install *Context, err error) string {
	if errors.Is(err, ErrInstallRefused) || errors.Is(err, ErrInstalledTarget) {
		return installstatus.StateInstallRefused
	}
	if install.binding == nil {
		return installstatus.StateFailedBeforeMutation
	}
	return installstatus.StateFailedAfterMutation
}

func writeTargetStatus(ctx context.Context, install *Context, current StepID, record installstatus.Record) error {
	if !targetStatusReady(install, current) {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	path, err := installstatus.TargetStatusPath(install.TargetRoot)
	if err != nil {
		return err
	}
	return installstatus.WriteFile(path, record)
}

func targetStatusReady(install *Context, current StepID) bool {
	if install == nil || install.TargetRoot == "" {
		return false
	}
	if current == MountTarget {
		return true
	}
	for _, step := range install.Completed {
		if step == MountTarget {
			return true
		}
	}
	return false
}

// loadDiskBinding returns the disks this installer boot has changed, or nil
// while it has changed none. A binding that cannot be read may hide a changed
// disk, so callers must treat an error as a change.
func loadDiskBinding(ctx context.Context, store StateStore) (*DiskBinding, error) {
	binding, err := store.LoadDiskBinding(ctx)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load disk binding: %w", err)
	}
	return &binding, nil
}

// bindDisk records the system disk and every volume disk the attempt may
// change. It runs immediately before a destructive command, so its record
// means that a disk was changed: later attempts plan against these disks,
// refuse to proceed without them, and take no other configuration. Earlier
// bindings are kept, so the record only accumulates.
func bindDisk(ctx context.Context, install *Context) error {
	if install.DiskLayout == nil {
		return nil
	}
	binding := DiskBinding{RequestDigest: install.RequestDigest, TargetDisk: install.DiskLayout.TargetDisk}
	changed := install.binding == nil
	if install.binding != nil {
		binding = *install.binding
	}
	volumes := maps.Clone(binding.Volumes)
	for _, volume := range install.DiskLayout.VolumeMounts {
		if _, bound := volumes[volume.Name]; bound || !volume.Destructive() {
			continue
		}
		if volumes == nil {
			volumes = map[string]disk.VolumeTarget{}
		}
		volumes[volume.Name] = volume.Target()
		changed = true
	}
	if !changed {
		return nil
	}
	binding.Volumes = volumes
	if err := install.Store.SaveDiskBinding(ctx, binding); err != nil {
		return fmt.Errorf("%w: record the disks before wiping: %w; no disk changes were made", ErrInstallRefused, err)
	}
	install.binding = &binding
	return nil
}

// diskChangeNote tells the operator what an attempt that stopped before
// wiping has left on disk.
func diskChangeNote(install *Context) string {
	if install.binding == nil {
		return "no disk changes were made"
	}
	return fmt.Sprintf("an earlier attempt in this installer boot already changed %s, so boot the installer again before retrying", install.binding.TargetDisk.Path)
}

func refuseChangedInterruptedRequest(install *Context) error {
	if install.binding == nil || install.binding.RequestDigest == install.RequestDigest {
		return nil
	}
	return fmt.Errorf("%w: an earlier attempt in this installer boot changed %s for a different configuration (request digest %s, now %s); boot the installer again to install with this configuration", ErrInstallRefused, install.binding.TargetDisk.Path, install.binding.RequestDigest, install.RequestDigest)
}

func stepStrings(steps []StepID) []string {
	out := make([]string, 0, len(steps))
	for _, step := range steps {
		out = append(out, string(step))
	}
	return out
}

func targetDiskStableID(selector manifest.DiskSelector) string {
	switch {
	case selector.ByID != "":
		return selector.ByID
	case selector.WWN != "":
		return "wwn:" + selector.WWN
	case selector.Serial != "":
		return "serial:" + selector.Serial
	default:
		return ""
	}
}

func timeNow() time.Time {
	return time.Now().UTC()
}

func installedKubernetesPayloadVersion(install *Context) string {
	return firstNonEmpty(installedKubernetesVersionFromBootstrapBundle(install), installedKubernetesVersionFromBootstrapCatalog(install), installedKubernetesVersionFromKubeadm(install), installedKubernetesVersionFromRecord(install))
}

func installedKubernetesVersionFromBootstrapBundle(install *Context) string {
	if install == nil || install.Manifest.Node.Bootstrap == nil {
		return ""
	}
	if version := install.Manifest.Node.Bootstrap.KubernetesVersion; version != "" {
		return version
	}
	payloadVersion, err := kubernetesbundle.PayloadVersionFromRef(install.Manifest.Node.Bootstrap.KubernetesBundle)
	if err != nil {
		return ""
	}
	return payloadVersion
}

func installedKubernetesVersionFromBootstrapCatalog(install *Context) string {
	if install == nil || install.Manifest.Node.Bootstrap == nil {
		return ""
	}
	version := strings.TrimSpace(install.Manifest.Node.Bootstrap.KubernetesCatalogRef)
	if strings.HasPrefix(version, "v") && strings.Count(version, ".") == 2 {
		return version
	}
	return ""
}

func installedKubernetesVersionFromKubeadm(install *Context) string {
	if install == nil {
		return ""
	}
	ref := strings.TrimSpace(install.Manifest.Node.Kubernetes.Kubeadm.ConfigRef)
	if ref == "" {
		return ""
	}
	plan, ok := install.KubeadmConfigs[ref]
	if !ok {
		return ""
	}
	for _, document := range plan.Documents {
		if version := strings.TrimSpace(document.KubernetesVersion); version != "" {
			return version
		}
	}
	return ""
}

func installedKubernetesVersionFromRecord(install *Context) string {
	if install == nil || install.LoaderRecord == nil {
		return ""
	}
	return selectedKubernetesPayloadVersion(*install.LoaderRecord)
}

func bootRelativePath(bootRoot string, path string) (string, error) {
	bootRoot = filepath.Clean(bootRoot)
	path = filepath.Clean(path)
	rel, err := filepath.Rel(bootRoot, path)
	if err != nil {
		return "", fmt.Errorf("resolve loader entry path: %w", err)
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("loader entry path %s is not under boot root %s", path, bootRoot)
	}
	return rel, nil
}
