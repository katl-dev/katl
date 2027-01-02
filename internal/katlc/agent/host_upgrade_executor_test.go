package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/efiboot"
	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle/bundletest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/kernelcmdline"
	"github.com/katl-dev/katl/internal/pathinventory"
	"github.com/katl-dev/katl/internal/targetfacts"
)

func TestCleanupManagedHostUpgradeArtifactRemovesOnlyUploadedImage(t *testing.T) {
	root := t.TempDir()
	digest := strings.Repeat("a", 64)
	managedRef := hostUpgradeUploadDirectory + "/" + digest + ".squashfs"
	managedPath := filepath.Join(root, "var/lib/katl/artifacts", filepath.FromSlash(managedRef))
	unmanagedPath := filepath.Join(root, "var/lib/katl/artifacts/operator-image.squashfs")
	for _, path := range []string{managedPath, unmanagedPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("image"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	executor := &Executor{Root: root}
	executor.cleanupManagedHostUpgradeArtifact(operation.HostUpgrade{ImageLocalRef: managedRef})
	executor.cleanupManagedHostUpgradeArtifact(operation.HostUpgrade{ImageLocalRef: "operator-image.squashfs"})
	if _, err := os.Stat(managedPath); !os.IsNotExist(err) {
		t.Fatalf("managed artifact stat error = %v, want not exist", err)
	}
	if _, err := os.Stat(unmanagedPath); err != nil {
		t.Fatalf("unmanaged artifact was removed: %v", err)
	}
}

func TestExecutorClassifiesHostUpgradeFailureByMutationBoundary(t *testing.T) {
	for _, test := range []struct {
		name       string
		mutated    bool
		wantResult string
		wantRepair bool
	}{
		{name: "pre-mutation", wantResult: "failed"},
		{name: "post-mutation", mutated: true, wantResult: operation.ResultFailedNeedsRepair, wantRepair: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 7, 24, 6, 0, 0, 0, time.UTC)
			record, err := store.Create(operation.OperationRecord{
				OperationID:             "host-upgrade-failure",
				OperationKind:           OperationKindHostUpgrade,
				Scope:                   "host-generation",
				RequestDigest:           strings.Repeat("d", 64),
				Phase:                   "accepted",
				CandidateGenerationID:   "gen1",
				ActivationMode:          operation.ActivationModeNextBoot,
				ActivationState:         operation.ActivationStatePending,
				GenerationCommitState:   operation.GenerationCommitCandidate,
				ExternalMutationStarted: test.mutated,
				BootHealthPending:       true,
				HostUpgradeRequest: &operation.HostUpgrade{
					ImageURL:              "https://updates.example.test/katlos-upgrade.squashfs",
					CandidateGenerationID: "gen1",
				},
			}, "accepted", now)
			if err != nil {
				t.Fatal(err)
			}
			executor := NewExecutor(root, store, "agent-test")
			executor.Now = func() time.Time { return now.Add(time.Minute) }
			cause := errors.New("source generation prerequisite failed")
			if err := executor.failHostUpgrade(record, "verify-katlos-image", cause); !errors.Is(err, cause) {
				t.Fatalf("failHostUpgrade() error = %v, want cause", err)
			}
			failed, err := store.Read(record.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			if !failed.Terminal || failed.Result != test.wantResult || failed.RecoveryRequired != test.wantRepair {
				t.Fatalf("failed record = %+v, want result %q repair=%t", failed, test.wantResult, test.wantRepair)
			}
			if failed.BootHealthPending {
				t.Fatal("failed upgrade still waits for boot health")
			}
			if test.mutated {
				if failed.GenerationCommitState != operation.GenerationCommitCandidate || failed.ActivationState != operation.ActivationStateFailed {
					t.Fatalf("post-mutation lifecycle = %+v", failed)
				}
			} else if failed.GenerationCommitState != operation.GenerationCommitAbandoned || !strings.Contains(failed.NextAction, "pre-mutation") {
				t.Fatalf("pre-mutation lifecycle = %+v", failed)
			}
		})
	}
}

func TestExecutorStagesHostUpgradeAndArmsTrial(t *testing.T) {
	exerciseHostUpgrade(t, OperationKindHostUpgrade, true, "", false, "", "")
}

func TestExecutorArmsHandoffTrial(t *testing.T) {
	exerciseHostUpgrade(t, operationKindHostUpgradeHandoff, true, "", false, "", "")
}

func TestExecutorPreservesFallbackWhenBootHealthBecomesUnknown(t *testing.T) {
	for _, kind := range []string{OperationKindHostUpgrade, operationKindHostUpgradeHandoff} {
		t.Run(kind, func(t *testing.T) {
			exerciseHostUpgrade(t, kind, false, "", false, "", "")
		})
	}
}

func TestExecutorUpgradesEncryptedNodeByDeclaredCapability(t *testing.T) {
	for _, kind := range []string{OperationKindHostUpgrade, operationKindHostUpgradeHandoff} {
		for _, encrypted := range []string{"state", "volume"} {
			for _, declares := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %s declares=%t", kind, encrypted, declares), func(t *testing.T) {
					exerciseHostUpgrade(t, kind, true, encrypted, declares, "", "")
				})
			}
		}
	}
}

// Target runtimes for a node that upgrades with a selected extension.
const (
	targetReadsUninventoried = "target that reads uninventoried records"
	targetPredatesThem       = "target that predates uninventoried records"
	targetRefusesThem        = "target that does not admit the extension"
	targetChangesShim        = "target without the shim the extension needs"
	retainedDamaged          = "retained image that no longer matches its digest"
	publicationFails         = "candidate that cannot be published"
	targetWarnsAboutThem     = "target that will stop accepting the extension"
	targetLayersCollide      = "target whose layers collide with the extension"
	targetLayersOverlap      = "target with no legacy rule whose layers collide with the extension"
	requiredAdmitted         = "required policy with a verified admission"
	requiredUnadmitted       = "required policy without a verified admission"
	sourceRecordsLost        = "source generation that lost its extension records"
)

// A required policy upgrades a node from the records it already holds, and
// contacts no registry: the executor is given none.
func TestHostUpgradeUnderRequiredProvenance(t *testing.T) {
	for _, kind := range []string{OperationKindHostUpgrade, operationKindHostUpgradeHandoff} {
		t.Run(kind, func(t *testing.T) {
			exerciseHostUpgrade(t, kind, true, "", false, "", requiredAdmitted)
		})
	}
	t.Run("refused before staging", func(t *testing.T) {
		exerciseHostUpgrade(t, OperationKindHostUpgrade, true, "", false, "", requiredUnadmitted)
	})
}

// verifiedAdmission is record as a workstation writes it for an attested bundle.
func verifiedAdmission(record extensionprovenance.Record) extensionprovenance.Record {
	data := []byte(`{"bundle":"example"}`)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	revision := strings.Repeat("8", 40)
	signer := "https://github.com/katl-dev/katl/.github/workflows/extension-build.yml@" + revision
	record.Verdict = extensionprovenance.Verified
	record.Evidence = []extensionprovenance.Evidence{{Digest: digest, MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json", Class: extensionprovenance.Valid, Data: data}}
	record.Identities = []extensionprovenance.Identity{{
		EvidenceDigest: digest, CertificateIdentity: signer, Issuer: "https://token.actions.githubusercontent.com",
		SourceRepository: "https://github.com/example/extensions", SourceCommit: strings.Repeat("9", 40), SourceRef: "refs/tags/driver-1",
		WorkflowRef: signer, WorkflowRevision: revision, WorkflowTag: "extension-workflow/v2026.11.9",
	}}
	return record
}

func TestHostUpgradeCarriesExtensionRecords(t *testing.T) {
	for _, kind := range []string{OperationKindHostUpgrade, operationKindHostUpgradeHandoff} {
		for _, target := range []string{targetReadsUninventoried, targetPredatesThem} {
			t.Run(kind+" "+target, func(t *testing.T) {
				exerciseHostUpgrade(t, kind, true, "", false, "", target)
			})
		}
	}
}

func TestFailedHostUpgradeStagingLeavesNoCandidate(t *testing.T) {
	exerciseHostUpgrade(t, OperationKindHostUpgrade, true, "", false, "", publicationFails)
}

// Points at which a test cuts the power under an upgrade.
const (
	cutWhileStaging = "while staging the inactive slot"
	cutAfterArming  = "after arming the trial"
	// The trial then fails, and the fallback boots, before an agent runs.
	cutBeforeTrialFails = "before the trial fails"
)

type powerCut struct{}

func TestInterruptedHostUpgradeStagingReleasesTheNode(t *testing.T) {
	for _, kind := range []string{OperationKindHostUpgrade, operationKindHostUpgradeHandoff} {
		t.Run(kind, func(t *testing.T) {
			exerciseHostUpgrade(t, kind, true, "", false, cutWhileStaging, "")
		})
	}
}

func TestInterruptedHostUpgradeKeepsAnArmedTrial(t *testing.T) {
	for _, kind := range []string{OperationKindHostUpgrade, operationKindHostUpgradeHandoff} {
		t.Run(kind, func(t *testing.T) {
			exerciseHostUpgrade(t, kind, true, "", false, cutAfterArming, "")
		})
	}
}

// A trial that failed before an agent could record the staging must not be
// recovered as a successful upgrade.
func TestInterruptedHostUpgradeWithFailedTrialFails(t *testing.T) {
	for _, kind := range []string{OperationKindHostUpgrade, operationKindHostUpgradeHandoff} {
		t.Run(kind, func(t *testing.T) {
			exerciseHostUpgrade(t, kind, true, "", false, cutBeforeTrialFails, "")
		})
	}
}

// runUntilPowerCut leaves the node as a power loss would: whatever run made
// durable before the cut, and nothing it would have recorded afterwards.
func runUntilPowerCut(t *testing.T, run func() error) {
	t.Helper()
	defer func() {
		if cut := recover(); cut != (powerCut{}) {
			t.Fatalf("upgrade ended with %v, want a power cut", cut)
		}
	}()
	t.Fatalf("upgrade finished before the power cut: %v", run())
}

// The target image carries no facts, so it cannot judge the extension ABI that
// the node's extension needs.
func TestHostUpgradeRefusesAnExtensionTheTargetDoesNotAdmit(t *testing.T) {
	exerciseHostUpgrade(t, OperationKindHostUpgrade, true, "", false, "", targetRefusesThem)
}

func TestHostUpgradeRefusesDamagedExtensionRecords(t *testing.T) {
	for _, kind := range []string{OperationKindHostUpgrade, operationKindHostUpgradeHandoff} {
		t.Run(kind, func(t *testing.T) {
			exerciseHostUpgrade(t, kind, true, "", false, "", sourceRecordsLost)
		})
	}
}

func TestHostUpgradePlanWarnsAboutLegacyBundles(t *testing.T) {
	exerciseHostUpgrade(t, OperationKindHostUpgrade, true, "", false, "", targetWarnsAboutThem)
}

// The node's extension needs a containerd shim version that the running
// release provides and the target does not.
func TestHostUpgradeRefusesAKeptExtensionTheTargetShimDoesNotSatisfy(t *testing.T) {
	exerciseHostUpgrade(t, operationKindHostUpgradeHandoff, true, "", false, "", targetChangesShim)
}

func TestHostUpgradeStopsBeforeStagingOnADamagedKeptImage(t *testing.T) {
	exerciseHostUpgrade(t, operationKindHostUpgradeHandoff, true, "", false, "", retainedDamaged)
}

// The stored record of the node's extension provides a file that the target's
// own layer provides, which only the path check of the resulting generation
// sees.
func TestHostUpgradeRefusesAnExtensionThatCollidesWithTheTarget(t *testing.T) {
	exerciseHostUpgrade(t, OperationKindHostUpgrade, true, "", false, "", targetLayersCollide)
}

// A target that states no legacy rule admits the collision, so the plan says so.
func TestHostUpgradePlanWarnsAboutAnExtensionThatCollidesWithTheTarget(t *testing.T) {
	exerciseHostUpgrade(t, OperationKindHostUpgrade, true, "", false, "", targetLayersOverlap)
}

func exerciseHostUpgrade(t *testing.T, kind string, staysHealthy bool, encrypted string, declares bool, interrupt, extensions string) {
	t.Helper()
	nextVersion := "2026.7.0-local.version-longer-than-a-gpt-partition-label"
	refused := !staysHealthy || encrypted != "" && !declares
	const commandLine = "root=PARTUUID=aaaaaaaa-1111-2222-3333-444444444444 rootfstype=squashfs ro katl.generation=gen0 katl.root-slot=root-a"
	root := t.TempDir()
	for _, dir := range []string{"etc", "efi/EFI/Linux", "efi/EFI/katl", "dev/disk/by-partlabel"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "etc/machine-id"), []byte("0123456789abcdef0123456789abcdef\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc/cmdline"), []byte(commandLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	endpointAdvertiserBytes := extensionimagetest.KatlSysext(t, "katl-endpoint-advertiser")
	previous := generation.GenerationSpec{
		APIVersion:     generation.APIVersion,
		Kind:           generation.SpecKind,
		GenerationID:   "gen0",
		RuntimeVersion: "2026.7.0-local.previous-version-longer-than-a-gpt-partition-label",
		Root: generation.RootSelection{
			Slot:                  "root-a",
			PartitionUUID:         "aaaaaaaa-1111-2222-3333-444444444444",
			RuntimeVersion:        "2026.7.0-local.previous-version-longer-than-a-gpt-partition-label",
			RuntimeInterface:      "katl-runtime-1",
			Architecture:          "x86_64",
			RuntimeArtifactSHA256: testSHA(testBootRootImage()),
		},
		Boot: generation.BootSelection{
			UKIPath:         "/efi/EFI/Linux/katl_gen0.efi",
			LoaderEntryPath: "loader/entries/katl-gen0.conf",
		},
		Sysexts: []generation.ExtensionRef{{
			Name:            katlosimage.EndpointAdvertiserName,
			Path:            "/var/lib/katl/generations/gen0/sysext/katl-endpoint-advertiser.raw",
			ActivationPath:  "/run/extensions/katl-endpoint-advertiser.raw",
			SHA256:          testSHA(endpointAdvertiserBytes),
			ArtifactVersion: "2026.7.0-dev.0",
			PayloadVersion:  "2026.7.0-dev.0",
			Architecture:    "x86_64",
			Compatibility: generation.ExtensionCompatibility{
				RuntimeInterfaces: []string{"katl-runtime-1"},
			},
		}},
		CreatedAt: now.Add(-time.Hour),
	}
	// The host configuration layer as a release without a default time service
	// rendered it.
	previousConfext := filepath.Join(root, "var/lib/katl/generations/gen0/confext")
	writeCarriedActivation(t, previousConfext, "")
	writeTestFile(t, filepath.Join(previousConfext, "etc/hostname"), "node-a\n")
	previousConfextSHA, err := generation.DigestDirectory(previousConfext)
	if err != nil {
		t.Fatal(err)
	}
	previous.Confexts = []generation.GeneratedConfext{{
		Name: "katl-node", Path: "/var/lib/katl/generations/gen0/confext", ActivationPath: "/run/confexts/katl-node",
		SHA256: previousConfextSHA, Compatibility: generation.ConfextCompatibility{ID: "katlos", VersionID: previous.RuntimeVersion, ConfextLevel: 1},
	}}
	previousManifest := bootstrapRuntimeManifest("control-plane")
	var selected generation.ExtensionRecords
	if extensions == requiredAdmitted || extensions == requiredUnadmitted {
		previousManifest.Node.SystemExtensionPolicy.Provenance = extensionprovenance.Required
	}
	if extensions != "" {
		selected = bundletest.Select(t, root, &previous, &previousManifest.Node)
	}
	if extensions == requiredAdmitted {
		selected.Admissions[0] = verifiedAdmission(selected.Admissions[0])
	}
	if extensions == targetRefusesThem {
		selected.Extensions[0].Record.ArtifactKind = systemextensionbundle.ABIArtifactKind
	}
	if extensions == targetChangesShim {
		record := &selected.Extensions[0].Record
		record.ArtifactKind = systemextensionbundle.ABIArtifactKind
		record.Requires = []extensionfacts.Requirement{{Kind: "interface", Name: "containerd.shim", Comparison: "any-of", Operand: json.RawMessage(`["3"]`)}}
		running := targetfacts.Facts{
			SchemaVersion: 3, Architecture: "x86_64",
			Interfaces: targetfacts.Interfaces{Systemd: 262, ContainerdConfig: 3, ContainerdShim: []int{3}},
			Kernel:     targetfacts.Kernel{Flavour: "standard", Release: "6.12.0"},
			Policy:     targetfacts.ExtensionPolicy(),
		}
		data, err := json.Marshal(running)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(root, targetfacts.RecordPath), string(data))
	}
	if extensions == targetLayersCollide || extensions == targetLayersOverlap {
		image := &selected.Extensions[0].Record.Images[0]
		image.Uninventoried = ""
		image.ReleaseRecord = extensionrecord.Record{extensionrecord.ID: "katlos"}
		image.Paths = pathinventory.Inventory{
			"usr": {Type: pathinventory.Directory}, "usr/bin": {Type: pathinventory.Directory},
			"usr/bin/kubelet": {Type: pathinventory.File},
		}
	}
	previousStatus, err := generation.NewGenerationStatus(previous, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, previous.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, previous, previousStatus, selected); err != nil {
		t.Fatal(err)
	}
	if extensions == sourceRecordsLost {
		dir, err := generation.GenerationDir(root, previous.GenerationID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "extensions.json")); err != nil {
			t.Fatal(err)
		}
	}
	if extensions == retainedDamaged {
		writeTestFile(t, filepath.Join(root, previous.Sysexts[1].Path), "damaged image")
	}
	previousManifest.Node.Identity.SSH.AuthorizedKeys = []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl@example"}
	previousManifest.Install.TargetDisk.ByID = "/dev/disk/by-id/test-root"
	previousManifest.Install.WipeTarget = true
	previousManifest.KatlosImage.URL = "https://example.test/katlos-install.squashfs"
	previousManifest.KatlosImage.SizeBytes = 1
	if encrypted == "volume" {
		previousManifest.Install.Volumes = []manifest.Volume{{
			Name: "vault", Selector: manifest.VolumeSelector{Disk: &manifest.DiskSelector{Serial: "vault"}}, Filesystem: "xfs",
			Encryption: &manifest.Encryption{Type: manifest.EncryptionLUKS2, Unlock: &manifest.Unlock{TPM2: &manifest.TPM2Unlock{}}},
		}}
	}
	if err := configapply.WriteGenerationManifest(root, previous.GenerationID, previousManifest); err != nil {
		t.Fatal(err)
	}
	if err := configapply.WriteGenerationKubeadmConfig(root, previous.GenerationID, testNodeInput(t, bootstrapRuntimeKubeadmConfigs("control-plane")["default"])); err != nil {
		t.Fatal(err)
	}
	endpointAdvertiserPath := filepath.Join(root, "var/lib/katl/generations/gen0/sysext/katl-endpoint-advertiser.raw")
	if err := os.MkdirAll(filepath.Dir(endpointAdvertiserPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(endpointAdvertiserPath, endpointAdvertiserBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteBootSelection(root, generation.BootSelectionRecord{
		APIVersion: generation.APIVersion, Kind: generation.BootSelectionKind,
		DefaultGenerationID: "gen0", BootedGenerationID: "gen0", Generation0FallbackID: "gen0",
		DefaultBootEntry: "loader/entries/katl-gen0.conf", BootedBootEntry: "loader/entries/katl-gen0.conf",
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	runtimeBytes := testBootRootImage()
	if encrypted != "" {
		runtimeBytes = testRuntimeDeclaring(t, declares)
	}
	if extensions == targetReadsUninventoried || extensions == requiredAdmitted {
		runtimeBytes = []byte(runtimeHolding(t, map[string]string{"usr/lib/katl/target-facts.json": `{"schemaVersion":2,"capabilities":{"node":["extension-records-v2"]}}`}))
	}
	ukiBytes := []byte("next runtime uki")
	nextEndpointAdvertiserBytes := extensionimagetest.KatlSysext(t, "katl-endpoint-advertiser", "next")
	payloadRoot := filepath.Join(root, "payload")
	if err := os.MkdirAll(filepath.Join(payloadRoot, "components/runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(payloadRoot, "components/boot"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(payloadRoot, "components/sysext"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, "components/runtime/root.squashfs"), runtimeBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, "components/boot/katl.efi"), ukiBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, "components/sysext/endpoint-advertiser.raw"), nextEndpointAdvertiserBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	payload := katlosimage.Payload{
		Root:           payloadRoot,
		ImagePath:      filepath.Join(payloadRoot, "upgrade.squashfs"),
		ImageSHA256:    strings.Repeat("e", 64),
		ImageSizeBytes: 4096,
		Index:          katlosimage.Index{ImageRole: katlosimage.RoleUpgrade, Version: nextVersion, Architecture: "x86_64", RuntimeInterface: "katl-runtime-1"},
		Runtime:        katlosimage.Component{Name: "runtime-root", Role: katlosimage.ComponentRuntimeRoot, Path: "components/runtime/root.squashfs", SizeBytes: int64(len(runtimeBytes)), SHA256: testSHA(runtimeBytes), Version: "2026.7.0-dev.1", Architecture: "x86_64"},
		Boot:           katlosimage.Component{Name: "runtime-uki", Role: katlosimage.ComponentRuntimeUKI, Path: "components/boot/katl.efi", SizeBytes: int64(len(ukiBytes)), SHA256: testSHA(ukiBytes), Version: "2026.7.0-dev.1", Architecture: "x86_64"},
		EndpointAdvertiser: katlosimage.Component{
			Name: "endpoint-advertiser", Role: katlosimage.ComponentEndpointAdvertiser, Path: "components/sysext/endpoint-advertiser.raw",
			SizeBytes: int64(len(nextEndpointAdvertiserBytes)), SHA256: testSHA(nextEndpointAdvertiserBytes), Version: "2026.7.0-dev.1",
			PayloadVersion: "2026.7.0-dev.1", Architecture: "x86_64",
			Compatibility: katlosimage.Compatibility{RuntimeInterface: "katl-runtime-1"},
		},
	}
	if extensions == targetWarnsAboutThem {
		policy := targetfacts.ExtensionPolicy()
		policy.LegacyAcceptanceRule, policy.LegacyRefusalSeries = "accept-and-warn", "2030.2"
		metadata, err := json.Marshal(map[string]any{"sha256": payload.Runtime.SHA256, "targetFacts": targetfacts.Facts{
			SchemaVersion: 3, Architecture: "x86_64", Policy: policy,
			Kernel: targetfacts.Kernel{Flavour: "standard", Release: "6.12.0"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(payloadRoot, katlosimage.RuntimeMetadataPath), string(metadata))
	}
	if extensions == targetLayersCollide {
		writeUpgradeTargetFacts(t, payload, "accept-and-warn")
	}
	if extensions == targetLayersOverlap || extensions == targetChangesShim {
		writeUpgradeTargetFacts(t, payload, "none")
	}
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.Create(operation.OperationRecord{
		OperationID: "host-upgrade-1", OperationKind: kind, Scope: "host-generation", RequestDigest: strings.Repeat("d", 64),
		Phase: "accepted", CandidateGenerationID: "gen1", ActivationMode: operation.ActivationModeNextBoot,
		ExpectedCurrentGenerationID: previous.GenerationID,
		HostUpgradeRequest:          &operation.HostUpgrade{ImageLocalRef: "upgrade.squashfs", ImageSHA256: strings.Repeat("e", 64), CandidateGenerationID: "gen1"},
		ResourceLocks:               []string{"generation-state.lock", "sysupdate.lock"},
	}, "accepted", now)
	if err != nil {
		t.Fatal(err)
	}
	efi := &fakeEFI{root: root}
	mover := newBootMoverCommandLine(t, root, "boot-1", commandLine, efi)
	server := NewServer(root, store)
	server.BootMover = mover
	unit := &healthUnit{}
	unit.set(healthSucceeded)
	server.RunBootHealthStatus = unit.run
	server.readManagementNetwork = readReadyManagementNetwork
	if err := server.validateHostUpgradePlan(t.Context(), &agentapi.HostUpgradeOperationRequest{
		ImageLocalRef: "upgrade.squashfs", CandidateGenerationId: "gen1",
	}, false); err != nil {
		t.Fatalf("admit upgrade while healthy: %v", err)
	}
	host := newHostDisks(t, hostDisk{name: "vda", seq: 1, partitions: []hostPartition{
		{1, "KATL_ESP", "esp-partuuid", espType},
		{2, "KATL_ROOT_A", "aaaaaaaa-1111-2222-3333-444444444444", rootType},
		{3, "KATL_ROOT_B", "bbbbbbbb-1111-2222-3333-444444444444", rootType},
		{4, "KATL_STATE", "state-partuuid", stateType},
	}})
	host.mountRoot(t, root, 2)
	writeTestFile(t, filepath.Join(root, "dev/vda2"), string(testBootRootImage()))
	writeTestLoaderEntry(t, root, previous)
	// udev has not yet created the inactive partition's by-diskseq link: only
	// the kernel node exists.
	inactiveDevice := filepath.Join(root, "dev/vda3")
	host.devRoot = root
	writeTestFile(t, inactiveDevice, string(make([]byte, len(runtimeBytes)+32)))
	executor := NewExecutor(root, store, "agent-test")
	executor.nodeBootHealth = server.nodeBootHealth
	switch encrypted {
	case "state":
		executor.readStateVolume = encryptedStateVolume
	case "volume":
		executor.readStateVolume = plaintextStateVolume
	}
	executor.volumeDevices.bootedDisk = host.booted(0, 2)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.ResolveHostUpgrade = func(context.Context, operation.HostUpgrade) (katlosimage.Payload, error) {
		if !staysHealthy {
			unit.set("")
		}
		return payload, nil
	}
	executor.MountBootRoot = func(_ context.Context, path string) error {
		if path != filepath.Join(root, "efi") {
			t.Fatalf("MountBootRoot path = %q, want %q", path, filepath.Join(root, "efi"))
		}
		return nil
	}
	executor.BootMover = mover
	var toolCalls []string
	var stagedRoot []byte
	activeUKI := filepath.Join(root, "efi/EFI/Linux/katl_gen0.efi")
	if err := os.WriteFile(activeUKI, []byte("active rollback kernel"), 0o600); err != nil {
		t.Fatal(err)
	}
	inactiveUKI := filepath.Join(root, "efi/EFI/katl/katl-root-b-1.efi")
	if err := os.WriteFile(inactiveUKI, []byte("stale inactive kernel"), 0o600); err != nil {
		t.Fatal(err)
	}
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		toolCalls = append(toolCalls, strings.Join(argv, " "))
		switch filepath.Base(argv[0]) {
		case "lsblk":
			return host.run(context.Background(), argv, nil)
		case "sfdisk":
			if len(argv[len(argv)-1]) > 36 {
				return ToolResult{Err: errors.New("GPT label exceeds 36 characters"), ExitStatus: 1}
			}
			return ToolResult{}
		case "systemd-sysupdate":
			if _, err := os.Stat(inactiveUKI); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("inactive UKI still looks installed to sysupdate: %v", err)
			}
			if argv[len(argv)-1] == "vacuum" {
				return ToolResult{}
			}
			if interrupt == cutWhileStaging {
				writeTestFile(t, inactiveDevice, "partly written root")
				panic(powerCut{})
			}
			if extensions == publicationFails {
				// A directory where the spec belongs fails publication, after
				// the candidate's images are staged.
				if err := os.MkdirAll(filepath.Join(root, "var/lib/katl/generations/gen1/spec.json"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			stagedRoot = append(append([]byte(nil), runtimeBytes...), make([]byte, 32)...)
			if argv[len(argv)-1] != "1" {
				t.Fatalf("sysupdate selected release version instead of local candidate: %v", argv)
			}
			if err := os.WriteFile(filepath.Join(root, "efi/EFI/katl/katl-root-b-1.efi"), ukiBytes, 0o600); err != nil {
				return ToolResult{Err: err, ExitStatus: -1}
			}
			return ToolResult{}
		case "blockdev":
			if len(argv) != 3 || argv[1] != "--flushbufs" {
				return ToolResult{Err: errors.New("unexpected blockdev arguments"), ExitStatus: 1}
			}
			if _, err := os.Stat(argv[2]); err != nil {
				return ToolResult{Stderr: []byte("blockdev: cannot open " + argv[2] + ": No such file or directory"), ExitStatus: 1}
			}
			if argv[2] != inactiveDevice {
				return ToolResult{Err: errors.New("flushed " + argv[2] + ", not the inactive slot"), ExitStatus: 1}
			}
			if err := os.WriteFile(inactiveDevice, stagedRoot, 0o600); err != nil {
				return ToolResult{Err: err, ExitStatus: -1}
			}
			return ToolResult{}
		default:
			return ToolResult{Err: os.ErrNotExist, ExitStatus: -1}
		}
	}
	if extensions == targetWarnsAboutThem || extensions == targetLayersOverlap {
		want := "2030.2"
		if extensions == targetLayersOverlap {
			want = `Katl layer "katl-endpoint-advertiser"`
		}
		server.Dispatcher = executor
		preview, err := server.previewHostUpgrade(t.Context(), &agentapi.SubmitOperationRequest{
			OperationKind: kind, ExpectedCurrentGenerationId: previous.GenerationID, DryRun: true,
			HostUpgrade: &agentapi.HostUpgradeOperationRequest{ImageLocalRef: "upgrade.squashfs", CandidateGenerationId: "gen1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		// The path check may add its own warnings.
		matches := 0
		for _, warning := range preview.GetWarnings() {
			if strings.Contains(warning, want) {
				matches++
			}
		}
		if matches != 1 {
			t.Fatalf("upgrade plan warnings = %q, want one containing %q", preview.GetWarnings(), want)
		}
		return
	}
	execute := func(record operation.OperationRecord) error {
		if kind != operationKindHostUpgradeHandoff {
			return executor.Execute(t.Context(), record)
		}
		return executor.executeHostUpgradeHandoff(t.Context(), record, executor.ResolveHostUpgrade,
			func(_ context.Context, _ katlosimage.Payload, handoff generation.UpgradeHandoff, _ string) (preparedUpgrade, error) {
				// The target planner's output lives in a private state view.
				prepared := preparedUpgrade{root: t.TempDir(), work: t.TempDir()}
				if extensions != "" {
					// Plan and commit over a copy of the node's state, as the
					// target's preparation program does.
					if err := os.CopyFS(prepared.root, os.DirFS(root)); err != nil {
						t.Fatal(err)
					}
					if err := generation.WriteUpgradeHandoff(prepared.root, handoff); err != nil {
						t.Fatal(err)
					}
					// The source stages the entry the target must reproduce.
					source, _, err := generation.ReadGeneration(prepared.root, handoff.SourceGenerationID)
					if err != nil {
						t.Fatal(err)
					}
					machineID, err := os.ReadFile(filepath.Join(prepared.root, "etc/machine-id"))
					if err != nil {
						t.Fatal(err)
					}
					if err := generation.StagePrebootEntry(filepath.Join(prepared.root, "efi"), generation.LoaderRequest{MachineID: strings.TrimSpace(string(machineID)), Record: generation.Record{
						GenerationID: handoff.CandidateGenerationID, RuntimeVersion: payload.Index.Version,
						Root:              generation.RootSelection{Slot: handoff.RootSlot, PartitionUUID: handoff.RootPartitionUUID, Flavour: payload.Index.Flavour},
						Boot:              generation.BootSelection{UKIPath: handoff.UKIPath, LoaderEntryPath: handoff.LoaderEntryPath},
						KernelCommandLine: kernelcmdline.MergeCurrent(payload.Boot.Compatibility.KernelCommandLine, source.KernelCommandLine, nil),
						CreatedAt:         handoff.CreatedAt,
					}}); err != nil {
						t.Fatal(err)
					}
					live := executor.Root
					executor.Root = prepared.root
					defer func() { executor.Root = live }()
					planned, err := executor.planHostUpgradeWithHandoff(t.Context(), record, payload, true)
					if err != nil {
						return prepared, err
					}
					defer planned.close()
					if err := commitPreparedHostUpgrade(t.Context(), prepared.root, handoff, payload, planned.plan, planned.extensions, planned.records, planned.indexes.Generated()); err != nil {
						return prepared, err
					}
					dir, err := generation.GenerationDir(prepared.root, handoff.CandidateGenerationID)
					if err != nil {
						return prepared, err
					}
					prepared.result.CandidateSHA256, err = generation.DigestDirectory(dir)
					return prepared, err
				}
				spec := previous
				spec.GenerationID, spec.PreviousGenerationID = handoff.CandidateGenerationID, previous.GenerationID
				spec.RuntimeVersion = nextVersion
				spec.Root = generation.RootSelection{
					Slot: handoff.RootSlot, PartitionUUID: handoff.RootPartitionUUID, RuntimeVersion: nextVersion,
					RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", RuntimeArtifactSHA256: testSHA(runtimeBytes),
				}
				spec.Boot = generation.BootSelection{UKIPath: handoff.UKIPath, LoaderEntryPath: handoff.LoaderEntryPath}
				spec.Sysexts, spec.Confexts = nil, nil
				status, err := generation.NewGenerationStatus(spec, generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown, now)
				if err != nil {
					t.Fatal(err)
				}
				if err := generation.WriteGeneration(prepared.root, spec, status, generation.ExtensionRecords{}); err != nil {
					t.Fatal(err)
				}
				dir, err := generation.GenerationDir(prepared.root, spec.GenerationID)
				if err != nil {
					t.Fatal(err)
				}
				if prepared.result.CandidateSHA256, err = generation.DigestDirectory(dir); err != nil {
					t.Fatal(err)
				}
				return prepared, nil
			})
	}
	if interrupt != "" {
		if interrupt == cutAfterArming || interrupt == cutBeforeTrialFails {
			executor.updateRecord = func(id, eventID, eventType string, mutate func(operation.OperationRecord) (operation.OperationRecord, error)) (operation.OperationRecord, error) {
				if strings.HasSuffix(eventID, "-staged") {
					panic(powerCut{})
				}
				return store.Update(id, eventID, eventType, mutate)
			}
		}
		runUntilPowerCut(t, func() error { return execute(record) })
		executor.updateRecord = nil
		// The power loss restarts the node; an agent that dies after arming
		// restarts within the boot, before the node takes the trial.
		if interrupt == cutWhileStaging {
			mover = newBootMoverCommandLine(t, root, "boot-2", commandLine, efi)
			server.BootMover, executor.BootMover = mover, mover
		}
		if interrupt == cutBeforeTrialFails {
			// Firmware consumes the one-shot when it starts the trial.
			efi.mu.Lock()
			efi.entries.OneShot = ""
			efi.mu.Unlock()
			trial := newBootMoverCommandLine(t, root, "boot-2", "root=PARTUUID=bbbbbbbb-1111-2222-3333-444444444444 rootfstype=squashfs ro katl.generation=gen1 katl.root-slot=root-b", efi)
			if _, _, err := trial.Activate("gen1"); err != nil {
				t.Fatal(err)
			}
			if result, err := trial.FailTrial("boot health failed"); err != nil || !result.Failed {
				t.Fatalf("trial failure = %+v, %v", result, err)
			}
			mover = newBootMoverCommandLine(t, root, "boot-3", commandLine, efi)
			if _, _, err := mover.Activate("gen0"); err != nil {
				t.Fatal(err)
			}
			server.BootMover, executor.BootMover = mover, mover
		}
		if _, err := AuditStartup(store, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if active, err := server.activeOperationIDs(); err != nil || len(active) != 1 {
			t.Fatalf("active operations before recovery = %v, %v, want the interrupted upgrade", active, err)
		}
		if err := recoverInterruptedOperations(mover, store, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if active, err := server.activeOperationIDs(); err != nil || len(active) != 0 {
			t.Fatalf("active operations after recovery = %v, %v", active, err)
		}
		recovered, err := store.Read(record.OperationID)
		if err != nil {
			t.Fatal(err)
		}
		if interrupt == cutAfterArming {
			assertTrialArmed(t, root, efi, store, record.OperationID)
			return
		}
		if interrupt == cutBeforeTrialFails {
			if recovered.Result != operation.ResultFailed || recovered.RecoveryRequired || !strings.Contains(recovered.FailureReason, "failed its boot trial") || !strings.Contains(recovered.NextAction, "katlctl node upgrade") {
				t.Fatalf("recovered upgrade = %+v, want it failed with the node on gen0", recovered)
			}
			status, err := server.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: record.OperationID})
			if err != nil || status.GetBootHealthPending() || status.GetResult() != operation.ResultFailed {
				t.Fatalf("status = %+v, %v", status, err)
			}
			return
		}
		if recovered.Result != "failed" || recovered.RecoveryRequired || !strings.Contains(recovered.NextAction, "run the same upgrade again") {
			t.Fatalf("recovered upgrade = %+v", recovered)
		}
		if _, _, err := generation.ReadGeneration(root, "gen1"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("interrupted candidate remains: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "efi/loader/entries/katl-gen1.conf")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partly staged candidate has a boot entry: %v", err)
		}
		interrupt = ""
		retry := record
		retry.OperationID = "host-upgrade-2"
		retry.Interruption = ""
		if record, err = store.Create(retry, "accepted", now.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if kind == OperationKindHostUpgrade && !refused && interrupt == "" && extensions != targetRefusesThem && extensions != targetLayersCollide && extensions != requiredUnadmitted && extensions != sourceRecordsLost && extensions != targetChangesShim && extensions != retainedDamaged {
		// The previous release did not enable a time service, so the plan says
		// that this one will.
		planned, err := executor.planHostUpgrade(t.Context(), record, payload)
		if err != nil {
			t.Fatal(err)
		}
		want := generation.ConfigApplyEffect{Action: "enable-and-start", Target: "systemd unit systemd-timesyncd.service", Status: generation.ConfigApplyActionPlanned}
		if actions := planned.extensions.actions; len(actions) != 1 || !slices.Equal(actions[0].Effects, []generation.ConfigApplyEffect{want}) {
			t.Fatalf("planned actions = %+v, want only %+v", actions, want)
		}
		if err := planned.close(); err != nil {
			t.Fatal(err)
		}
	}
	err = execute(record)
	if refused {
		failed, readErr := store.Read(record.OperationID)
		if readErr != nil || !failed.Terminal || failed.Result != "failed" || failed.ExternalMutationStarted {
			t.Fatalf("refused upgrade record = %+v, read error = %v", failed, readErr)
		}
		wants := []string{"unknown", "cannot read boot health for this boot from systemd", "katlctl node status", "katlctl cluster apply", "katlctl node reboot"}
		if encrypted != "" {
			why := map[string]string{"state": "the state partition is encrypted", "volume": "volume vault is encrypted"}[encrypted]
			wants = []string{nextVersion + " does not declare capability storage-encryption-v1, needed because " + why}
		}
		for _, want := range wants {
			if err == nil || !strings.Contains(failed.FailureReason, want) {
				t.Fatalf("upgrade error = %v, failure reason = %q, want %q", err, failed.FailureReason, want)
			}
		}
		if got, err := os.ReadFile(inactiveDevice); err != nil || !bytes.Equal(got, make([]byte, len(runtimeBytes)+32)) {
			t.Fatalf("inactive root changed before mutation: %q, %v", got, err)
		}
		if got, err := os.ReadFile(inactiveUKI); err != nil || string(got) != "stale inactive kernel" {
			t.Fatalf("inactive UKI changed before mutation: %q, %v", got, err)
		}
		return
	}
	if extensions == publicationFails {
		if err == nil || !strings.Contains(err.Error(), "spec.json") {
			t.Fatalf("Execute() error = %v, want publication to fail", err)
		}
		if _, err := os.Stat(filepath.Join(root, "var/lib/katl/generations/gen1")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("candidate exists after failed staging: %v", err)
		}
		return
	}
	if slices.Contains([]string{targetRefusesThem, targetLayersCollide, requiredUnadmitted, sourceRecordsLost, targetChangesShim, retainedDamaged}, extensions) {
		want := "runtime " + nextVersion + " advertises no extension facts"
		if extensions == targetLayersCollide {
			want = `Katl layer "katl-endpoint-advertiser"`
		}
		if extensions == requiredUnadmitted {
			want = "has no provenance record for the current policy, and systemExtensionPolicy requires verified provenance; the upgrade stopped before staging"
		}
		if extensions == sourceRecordsLost {
			want = "then run katlctl node upgrade " + previousManifest.Node.Identity.Hostname + " --config cluster.yaml --version " + nextVersion + " again"
			if !errors.Is(err, generation.ErrExtensionRecordsDamaged) {
				t.Fatalf("Execute() error = %v, want damaged records", err)
			}
		}
		if extensions == targetChangesShim {
			want = `system extension "registry.example/driver": requirement interface "containerd.shim" any-of ["3"] is unsatisfied (target advertises ["2"])`
		}
		if extensions == retainedDamaged {
			want = "cannot be inspected for the upgrade"
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Execute() error = %v, want %q", err, want)
		}
		failed, err := store.Read(record.OperationID)
		if err != nil || failed.Phase != "verify-katlos-image" || failed.ExternalMutationStarted {
			t.Fatalf("refused upgrade record = %+v, %v; want it failed in verify-katlos-image before mutation", failed, err)
		}
		dir, err := generation.GenerationDir(root, "gen1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("candidate exists after refusal: %v", err)
		}
		if got, err := os.ReadFile(inactiveDevice); err != nil || !bytes.Equal(got, make([]byte, len(runtimeBytes)+32)) {
			t.Fatalf("inactive root changed before refusal: %q, %v", got, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if extensions != "" {
		want := selected
		// A target that cannot read the entry still learns what was admitted.
		if extensions == targetPredatesThem {
			want.Extensions = nil
		}
		records, err := generation.ReadExtensionRecords(root, "gen1")
		if records != nil {
			// Layers describe the images the writer selected, not what it carried.
			records.Layers = nil
		}
		if err != nil || !reflect.DeepEqual(records, &want) {
			t.Fatalf("candidate extension records = %+v, %v; want %+v", records, err, want)
		}
		assertTrialArmed(t, root, efi, store, record.OperationID)
		return
	}
	if kind == operationKindHostUpgradeHandoff {
		assertTrialArmed(t, root, efi, store, record.OperationID)
		return
	}
	if calls := strings.Join(toolCalls, "\n"); strings.Contains(calls, "PARTLABEL=") {
		t.Fatalf("host upgrade discovered mutable partition labels:\n%s", calls)
	}
	if calls := strings.Join(toolCalls, "\n"); strings.Contains(calls, "--sync=no") {
		t.Fatalf("host upgrade disabled sysupdate durability:\n%s", calls)
	}
	vacuumCall, sysupdateCall, flushCall := -1, -1, -1
	for index, call := range toolCalls {
		switch {
		case strings.Contains(call, "systemd-sysupdate") && strings.HasSuffix(call, " vacuum"):
			vacuumCall = index
		case strings.Contains(call, "systemd-sysupdate"):
			sysupdateCall = index
		case strings.HasPrefix(call, "blockdev --flushbufs "):
			flushCall = index
		}
	}
	if vacuumCall < 0 || vacuumCall > sysupdateCall {
		t.Fatalf("host upgrade calls = %#v, want sysupdate vacuum before update", toolCalls)
	}
	if sysupdateCall < 0 || flushCall != sysupdateCall+1 {
		t.Fatalf("host upgrade calls = %#v, want block cache flush immediately after sysupdate", toolCalls)
	}
	if got, err := os.ReadFile(activeUKI); err != nil || string(got) != "active rollback kernel" {
		t.Fatalf("active rollback kernel changed: %q, %v", got, err)
	}
	gotRoot, err := os.ReadFile(inactiveDevice)
	if err != nil || !bytes.Equal(gotRoot[:len(runtimeBytes)], runtimeBytes) {
		t.Fatalf("staged root = %q, err = %v", gotRoot, err)
	}
	spec, status, err := generation.ReadGeneration(root, "gen1")
	if err != nil {
		t.Fatal(err)
	}
	if spec.Root.Slot != "root-b" || spec.Root.PartitionUUID != "bbbbbbbb-1111-2222-3333-444444444444" || status.BootState != generation.BootStateTrying {
		t.Fatalf("candidate generation = spec %+v status %+v", spec, status)
	}
	if spec.RuntimeVersion != nextVersion || spec.Root.RuntimeVersion != nextVersion {
		t.Fatalf("full release version was not preserved: %+v", spec)
	}
	for _, call := range toolCalls {
		if strings.Contains(call, "sfdisk --part-label") && (strings.Contains(call, nextVersion) || strings.Contains(call, previous.RuntimeVersion)) {
			t.Fatalf("release version leaked into GPT label: %s", call)
		}
	}
	if len(spec.Sysexts) != 1 || spec.Sysexts[0].Name != katlosimage.EndpointAdvertiserName || spec.Sysexts[0].Path != "/var/lib/katl/generations/gen1/sysext/endpoint-advertiser.raw" || spec.Sysexts[0].SHA256 != testSHA(nextEndpointAdvertiserBytes) {
		t.Fatalf("candidate sysexts = %+v, want bundled endpoint advertiser replacement", spec.Sysexts)
	}
	candidateConfext := filepath.Join(root, "var/lib/katl/generations/gen1/confext")
	if got, err := os.ReadFile(filepath.Join(candidateConfext, "etc/systemd/system/katl-configured-units.target")); err != nil || !strings.Contains(string(got), "\nWants=systemd-timesyncd.service\n") {
		t.Fatalf("upgraded unit activation = %q, %v, want the default time service", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(candidateConfext, "etc/hostname")); err != nil || string(got) != "node-a\n" {
		t.Fatalf("carried host configuration = %q, %v", got, err)
	}
	if digest, err := generation.DigestDirectory(candidateConfext); err != nil || len(spec.Confexts) != 1 || spec.Confexts[0].SHA256 != digest {
		t.Fatalf("candidate confexts = %+v, digest = %s, %v", spec.Confexts, digest, err)
	}
	if digest, err := generation.DigestDirectory(previousConfext); err != nil || digest != previousConfextSHA {
		t.Fatalf("rollback host configuration changed: %s, %v", digest, err)
	}
	assertLayer(t, root, "gen1", testSHA(nextEndpointAdvertiserBytes))
	candidateManifest, err := configapply.ReadGenerationManifest(root, "gen1")
	if err != nil {
		t.Fatal(err)
	}
	if candidateManifest.Node.Identity.Hostname != previousManifest.Node.Identity.Hostname ||
		candidateManifest.Node.SystemRole != previousManifest.Node.SystemRole {
		t.Fatalf("candidate manifest node = %+v, want current configuration %+v", candidateManifest.Node, previousManifest.Node)
	}
	stagedEndpointAdvertiser, err := os.ReadFile(filepath.Join(root, strings.TrimPrefix(spec.Sysexts[0].Path, "/")))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stagedEndpointAdvertiser, nextEndpointAdvertiserBytes) {
		t.Fatalf("staged endpoint advertiser = %q", stagedEndpointAdvertiser)
	}
	armed, err := generation.ReadBootSelection(root)
	if err != nil {
		t.Fatal(err)
	}
	assertTrialArmed(t, root, efi, store, record.OperationID)

	t.Run("running boot fails while trial is queued", func(t *testing.T) {
		health, err := mover.FailTrial("boot health failed")
		if err != nil || !health.ReportOnly || !health.KnownGood || health.DefaultGeneration != "gen0" || health.NextBootGeneration != "gen1" || health.RebootRequested {
			t.Fatalf("boot health = %#v, %v, want gen0 reported failed with gen1 still queued", health, err)
		}
		after, err := generation.ReadBootSelection(root)
		if err != nil || after != armed {
			t.Fatalf("boot selection after recovery = %#v, %v, want original trial %#v", after, err, armed)
		}
	})
}

func testSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// assertTrialArmed checks the state a staged upgrade of gen1 leaves on a node
// that runs gen0: the owner's authority, the published selection and the
// firmware, each read independently of the owner.
func assertTrialArmed(t *testing.T, root string, efi *fakeEFI, store operation.Store, operationID string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, "var/lib/katl/boot/move-intent.json")); err != nil {
		t.Fatalf("no trial authority remains after arming: %v", err)
	}
	selection, err := generation.ReadBootSelection(root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.TargetBootGenerationID != "gen1" || selection.TrialGenerationID != "gen1" || selection.DefaultGenerationID != "gen0" || selection.PreviousKnownGoodGenerationID != "gen0" || !selection.PendingHealthValidation {
		t.Fatalf("trial selection = %+v", selection)
	}
	if got, want := efi.observed(), (efiboot.Entries{Default: "katl-gen0.conf", OneShot: "katl-gen1.conf"}); got != want {
		t.Fatalf("firmware boot variables = %+v, want %+v", got, want)
	}
	completed, err := store.Read(operationID)
	if err != nil {
		t.Fatal(err)
	}
	if !completed.Terminal || completed.Result != operation.ResultSucceeded || !completed.BootHealthPending {
		t.Fatalf("completed operation = %+v", completed)
	}
}

// writeUpgradeTargetFacts makes payload carry facts of its runtime under the
// given legacy rule.
func writeUpgradeTargetFacts(t *testing.T, payload katlosimage.Payload, legacyRule string) {
	t.Helper()
	policy := targetfacts.ExtensionPolicy()
	policy.LegacyAcceptanceRule = legacyRule
	data, err := json.Marshal(map[string]any{"sha256": payload.Runtime.SHA256, "targetFacts": targetfacts.Facts{
		SchemaVersion: 3, Architecture: payload.Index.Architecture,
		Interfaces: targetfacts.Interfaces{Systemd: 262, ContainerdConfig: 3, ContainerdShim: []int{2}},
		Kernel:     targetfacts.Kernel{Flavour: "standard", Release: "6.12.0"},
		Policy:     policy,
	}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(payload.Root, katlosimage.RuntimeMetadataPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
