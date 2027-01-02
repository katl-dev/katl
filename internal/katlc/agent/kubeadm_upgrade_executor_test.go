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

	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/apivip"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle/bundletest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/nodeidentity"
	"github.com/katl-dev/katl/internal/targetfacts"
	"google.golang.org/protobuf/proto"
)

// A live upgrade relinks only the Kubernetes sysext, so an unchanged extension
// stays merged from the previous generation while the new one records its own
// copy.
func TestUpgradeLeavesUnchangedExtensionActive(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "apply")
	booted, _, err := generation.ReadGeneration(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}
	ref := booted.Sysexts[1]
	link := filepath.Join(root, ref.ActivationPath)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ref.Path, link); err != nil {
		t.Fatal(err)
	}

	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
	executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
	var commands [][]string
	executor.RunTool = successfulUpgradeTool(&commands)
	executor.RunTool = mountingTool(executor.RunTool)
	if err := executor.Execute(context.Background(), record); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	upgraded, _, err := generation.ReadGeneration(root, "gen1")
	if err != nil {
		t.Fatal(err)
	}
	extension := manifest.SystemExtension{Payloads: []manifest.SystemExtensionPayloadRef{{
		Name: filepath.Base(ref.ActivationPath), Role: "systemd-sysext", Digest: "sha256:" + ref.SHA256,
	}}}
	observe := func() runningExtensions {
		return observeRunningExtensions(context.Background(), root, "gen1", nil, mergeReports(root, executor.RunTool))
	}
	if got := observe().state(upgraded, extension); got != "active" {
		t.Fatalf("activation state = %q, want active", got)
	}
	payloads := extensionPayloadStatus(upgraded, upgraded, observe(), extension)
	if !payloads[0].GetSelected() || !payloads[0].GetActive() {
		t.Fatalf("payload status = %v, want selected and active", payloads[0])
	}

	// The image still merged is not the one this generation selects.
	writeTestFile(t, filepath.Join(root, ref.Path), "another build")
	if got := observe().state(upgraded, extension); got != "inactive" {
		t.Fatalf("activation state with other content merged = %q, want inactive", got)
	}
}

func TestExecutorRunsApplyUpgradeWithPrivateKubeadmAndGate(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "apply")
	writeTestFile(t, filepath.Join(root, apivip.OwnershipEnabledPath), "enabled\n")
	var commands [][]string
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.WaitBeforeKubeadm = func(_ context.Context, delay time.Duration) error {
		if delay != kubeAPIServerDrainDelay {
			t.Fatalf("API server drain delay = %s", delay)
		}
		return nil
	}
	mover, efi := newBootMover(t, root, "boot-1", "gen0")
	executor.BootMover = mover
	executor.RunTool = mountingTool(successfulUpgradeTool(&commands))
	// The node runs from the source payload, as booting mounts it.
	booted, _, err := generation.ReadGeneration(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.mountKubernetes(context.Background(), booted.Sysexts[0]); err != nil {
		t.Fatal(err)
	}
	commands = nil
	if err := executor.Execute(context.Background(), record); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	assertKubernetesPayload(t, root, record.KubernetesSysextUpdate.TargetSysextSHA256)
	superseded := filepath.Join(root, "run/katl/extensions/kubernetes", booted.Sysexts[0].SHA256)
	if _, err := os.Lstat(superseded); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source payload is still mounted: %v", err)
	}
	if slices.ContainsFunc(commands, func(argv []string) bool { return argv[0] == "systemd-sysext" }) {
		t.Fatalf("the upgrade changed the sysext merge: %v", commands)
	}
	completed, err := store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !completed.Terminal || completed.Result != operation.ResultSucceeded || completed.RecoveryRequired {
		t.Fatalf("completed operation = %+v", completed)
	}
	if !completed.ExternalMutationStarted || !completed.MutatingToolRan || len(completed.PreExecMutationMarkers) != 1 {
		t.Fatalf("mutation evidence = external %v ran %v markers %+v", completed.ExternalMutationStarted, completed.MutatingToolRan, completed.PreExecMutationMarkers)
	}
	if !slices.Contains(completed.CompletedPhases, "apiserver-drain-complete") {
		t.Fatalf("completed phases = %v", completed.CompletedPhases)
	}
	if completed.KubeadmUpgradeEvidence.TargetKubeadmAccessMode != kubeadmAccessOperationPrivate || completed.KubeadmUpgradeEvidence.KubeletGateState != "target-observed" || completed.KubeadmUpgradeEvidence.GlobalTargetActiveBeforeKubeadm {
		t.Fatalf("upgrade evidence = %+v", completed.KubeadmUpgradeEvidence)
	}
	if completed.KubeadmUpgradeEvidence.AlternateAPIEndpoint != "10.0.0.2:6443" {
		t.Fatalf("alternate API endpoint = %q", completed.KubeadmUpgradeEvidence.AlternateAPIEndpoint)
	}
	assertCommandOrder(
		t, commands,
		"kubeadm upgrade plan v1.36.2",
		"systemctl stop "+endpointAdvertiserUnit,
		endpointAdvertiserCommand+" withdraw",
		"--server https://10.0.0.1:6443 -n default get endpoints kubernetes -o json",
		"--server https://10.0.0.2:6443 --request-timeout=10s get --raw=/readyz",
		"--kubeconfig /var/lib/katl/operations/kubeadm-upgrade-1/kubeadm-peer.conf --request-timeout=10s get --raw=/readyz",
		"systemctl restart kubelet.service",
		"systemctl show --property=Environment --value kubelet.service",
		"/usr/bin/killall -s SIGTERM kube-apiserver",
		"kubeadm upgrade apply --yes v1.36.2 --kubeconfig /var/lib/katl/operations/kubeadm-upgrade-1/kubeadm-peer.conf",
		"systemctl stop kubelet.service",
		"umount --lazy --recursive",
		"systemctl restart kubelet.service",
		"pod/etcd-cp-1 pod/kube-apiserver-cp-1 pod/kube-controller-manager-cp-1 pod/kube-scheduler-cp-1",
		"--server https://10.0.0.1:6443 get node cp-1 -o json",
		"systemctl start "+endpointAdvertiserUnit,
	)
	if _, err := os.Stat(filepath.Join(root, "var/lib/katl/operations/kubeadm-upgrade-1/kubeadm-peer.conf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary peer kubeconfig still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/katl/operations/kubeadm-upgrade-1/kubelet-peer.conf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary kubelet peer config still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "run/systemd/system/kubelet.service.d/25-katl-upgrade-api-handoff.conf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary kubelet API handoff still exists: %v", err)
	}
	spec, status, err := generation.ReadGeneration(root, "gen1")
	if err != nil {
		t.Fatal(err)
	}
	if status.CommitState != generation.CommitStateCommitted || status.BootState != generation.BootStateGood || status.HealthState != generation.HealthStateHealthy || spec.Sysexts[0].PayloadVersion != "v1.36.2" {
		t.Fatalf("candidate = spec %+v status %+v", spec, status)
	}
	assertLayer(t, root, "gen1", record.KubernetesSysextUpdate.TargetSysextSHA256)
	if _, err := generation.PlanActivation(generation.RecordFromSplit(spec, status)); err != nil {
		t.Fatalf("candidate activation plan: %v", err)
	}
	if completed.BootHealthPending || completed.ActivationMode != operation.ActivationModeLive || completed.ActivationState != operation.ActivationStateActiveLive {
		t.Fatalf("online lifecycle = mode %q state %q bootPending %v", completed.ActivationMode, completed.ActivationState, completed.BootHealthPending)
	}
	selection, err := generation.ReadBootSelection(root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "gen1" || selection.ActiveGenerationID != "gen1" || selection.BootedGenerationID != "gen0" || selection.TargetBootGenerationID != "" || selection.TrialGenerationID != "" || selection.PendingHealthValidation || selection.PersistentDefaultPromotion != generation.DefaultPromotionDone || selection.PreviousKnownGoodGenerationID != "gen0" {
		t.Fatalf("live selection = %#v", selection)
	}
	if got := efi.observed(); got.Default != "katl-gen1.conf" || got.OneShot != "" {
		t.Fatalf("firmware boot variables = %+v, want gen1 as default without a one-shot", got)
	}
	armTrialAfterLivePromotion(t, root, mover, efi, "gen1")
	if len(spec.Confexts) != 1 || spec.Confexts[0].Path != "/var/lib/katl/generations/gen1/confext" {
		t.Fatalf("candidate confext refs = %+v", spec.Confexts)
	}
	if data, err := os.ReadFile(filepath.Join(root, "var/lib/katl/generations/gen1/confext/etc/systemd/network/20-node.network")); err != nil || !strings.Contains(string(data), "DHCP=yes") {
		t.Fatalf("candidate inherited confext = %q, %v", data, err)
	}
	// A candidate confext that widens an operator file's mode would also
	// widen it in /etc after activation, and no longer matches its recorded digest.
	for name, want := range map[string]os.FileMode{"etc/katl/private.conf": 0o600, "etc/katl/group.conf": 0o640, "etc/systemd/network/20-node.network": 0o644} {
		info, err := os.Stat(filepath.Join(root, "var/lib/katl/generations/gen1/confext", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("candidate confext %s mode = %04o, want %04o", name, got, want)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "var/lib/katl/generations/gen1/confext/etc/katl/kubeadm/default/config.yaml")); err != nil || !strings.Contains(string(data), "kubernetesVersion: v1.36.2") || strings.Contains(string(data), "v1.36.1") {
		t.Fatalf("candidate rendered kubeadm input = %q, %v", data, err)
	}
	if digest, err := generation.DigestDirectory(filepath.Join(root, "var/lib/katl/generations/gen1/confext")); err != nil || digest != spec.Confexts[0].SHA256 {
		t.Fatalf("candidate confext digest = %q, %v, want recorded %q", digest, err, spec.Confexts[0].SHA256)
	}
	if len(spec.Sysexts) != 2 || spec.Sysexts[1].Name != "endpoint-advertiser" || spec.Sysexts[1].Path != "/var/lib/katl/generations/gen1/sysext/endpoint-advertiser.raw" {
		t.Fatalf("candidate inherited sysext refs = %+v", spec.Sysexts)
	}
	inherited, err := os.ReadFile(filepath.Join(root, "var/lib/katl/generations/gen0/sysext/endpoint-advertiser.raw"))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "var/lib/katl/generations/gen1/sysext/endpoint-advertiser.raw")); err != nil || !bytes.Equal(data, inherited) {
		t.Fatalf("candidate inherited sysext = %q, %v", data, err)
	}
	if len(spec.BundledConfexts) != 1 || spec.BundledConfexts[0].Path != "/var/lib/katl/generations/gen1/bundled-confext/runtime.raw" {
		t.Fatalf("candidate inherited bundled confext refs = %+v", spec.BundledConfexts)
	}
	if data, err := os.ReadFile(filepath.Join(root, "var/lib/katl/generations/gen1/bundled-confext/runtime.raw")); err != nil || string(data) != "runtime bundled confext" {
		t.Fatalf("candidate inherited bundled confext = %q, %v", data, err)
	}
	gate := filepath.Join(root, "run/katl/operation-gates/kubeadm-upgrade-1/target-kubelet-released")
	if data, err := os.ReadFile(gate); err != nil || strings.TrimSpace(string(data)) != record.OperationID {
		t.Fatalf("gate = %q, %v", data, err)
	}
	dropIn := filepath.Join(root, "run/systemd/system/kubelet.service.d/20-katl-upgrade-gate.conf")
	if _, err := os.Stat(dropIn); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("completed kubelet gate drop-in still exists: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(root, "var/lib/katl/generations/gen0")); err != nil {
		t.Fatal(err)
	}
	configuration, err := configapply.ReadLocalGenerationConfiguration(root, "gen1")
	if err != nil {
		t.Fatalf("candidate depends on configuration ancestry: %v", err)
	}
	if got := string(configuration.Kubeadm.Plan().Config.Content); got != "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n---\napiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nkubernetesVersion: v1.36.2\n" {
		t.Fatalf("candidate lost desired kubeadm input: %s", got)
	}
}

func TestKubeadmUpgradeCarriesExtensionRecords(t *testing.T) {
	var selected generation.ExtensionRecords
	root, store, record, now := kubeadmUpgradeFixture(t, "apply", func(root string, spec *generation.GenerationSpec, node *manifest.NodeConfig) generation.ExtensionRecords {
		selected = bundletest.Select(t, root, spec, node)
		return selected
	})
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
	executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
	var commands [][]string
	executor.RunTool = mountingTool(successfulUpgradeTool(&commands))

	if err := executor.Execute(t.Context(), record); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	records, err := generation.ReadExtensionRecords(root, "gen1")
	if records != nil {
		// Layers describe the images the writer selected, not what it carried.
		records.Layers = nil
	}
	if err != nil || !reflect.DeepEqual(records, &selected) {
		t.Fatalf("candidate extension records = %+v, %v; want %+v", records, err, selected)
	}
}

func TestKubeadmUpgradeRefusedWhileStagingLeavesNoCandidate(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "apply", func(root string, spec *generation.GenerationSpec, node *manifest.NodeConfig) generation.ExtensionRecords {
		return bundletest.Select(t, root, spec, node)
	})
	if err := os.Remove(filepath.Join(root, "var/lib/katl/generations/gen0/extensions.json")); err != nil {
		t.Fatal(err)
	}
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
	var commands [][]string
	executor.RunTool = mountingTool(successfulUpgradeTool(&commands))

	if err := executor.Execute(t.Context(), record); !errors.Is(err, generation.ErrExtensionRecordsDamaged) {
		t.Fatalf("Execute() error = %v, want damaged extension records", err)
	}

	if _, err := os.Stat(filepath.Join(root, "var/lib/katl/generations/gen1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate exists after refusal: %v", err)
	}
	items, _, err := executor.BootMover.Inspect()
	if err != nil || len(items) != 1 || items[0].Spec.GenerationID != "gen0" {
		t.Fatalf("Inspect() = %+v, %v; want gen0 alone", items, err)
	}
}

// A live upgrade leaves the extension mounted from the booted generation, and
// the new generation has to record it as mounted to report it.
func TestKubeadmUpgradeLeavesAMountedExtensionActive(t *testing.T) {
	var spec *generation.GenerationSpec
	root, store, record, now := kubeadmUpgradeFixture(t, "apply", func(root string, previous *generation.GenerationSpec, node *manifest.NodeConfig) generation.ExtensionRecords {
		records := bundletest.Select(t, root, previous, node)
		records.Extensions[0].Record.ArtifactKind = systemextensionbundle.ABIArtifactKind
		spec = previous
		return records
	})
	facts, err := json.Marshal(targetfacts.Facts{SchemaVersion: 1, Architecture: "x86_64", Kernel: targetfacts.Kernel{Release: "6.18.0", Flavour: "standard"}, Policy: targetfacts.ExtensionPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, targetfacts.RecordPath), string(facts))
	mount := "/run/katl/extensions/driver/" + spec.Sysexts[len(spec.Sysexts)-1].SHA256
	writeTestFile(t, filepath.Join(root, "proc/self/mountinfo"), "36 35 7:0 / "+mount+" ro,nodev,nosuid - erofs /dev/loop0 ro\n")
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
	executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
	var commands [][]string
	executor.RunTool = mountingTool(successfulUpgradeTool(&commands))

	if err := executor.Execute(t.Context(), record); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	// The extension stays mounted from the copy that gen0 holds.
	driver := spec.Sysexts[len(spec.Sysexts)-1]
	image, err := os.ReadFile(filepath.Join(root, driver.Path))
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "sys/dev/block/7:0/loop/backing_file"), driver.Path+"\n")
	writeTestFile(t, filepath.Join(root, "dev/7:0"), string(image))
	statuses, err := nodeSystemExtensionStatus(t.Context(), root, "gen1", "gen1", targetfacts.Policy{}, mergeReports(root, executor.RunTool))
	if err != nil || len(statuses) != 1 || statuses[0].ActivationState != "active" {
		t.Fatalf("extension status = %+v, %v; want one active extension", statuses, err)
	}
}

func TestKubeadmUpgradeDNSOwnership(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dns        string
		check      string
		wantError  bool
		wantIgnore bool
	}{
		{name: "external DNS", dns: "dns:\n  disabled: true\n", check: "CoreDNSMigration", wantIgnore: true},
		{name: "managed DNS", dns: "dns:\n  disabled: false\n"},
		{name: "default DNS"},
		{name: "managed DNS migration fails", dns: "dns:\n  disabled: false\n", check: "CoreDNSMigration", wantError: true},
		{name: "default DNS migration fails", check: "CoreDNSUnsupportedPlugins", wantError: true},
		{name: "external DNS preserves other checks", dns: "dns:\n  disabled: true\n", check: "Swap", wantIgnore: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, store, record, now := kubeadmUpgradeFixture(t, "apply")
			executor := newUpgradeExecutor(root, store)
			executor.Async = false
			executor.Now = func() time.Time { return now.Add(time.Minute) }
			executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
			var upgradeCommands []string
			executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if store.Unstarted(record.OperationID) {
					t.Error("executor ran a tool before recording its start")
				}
				joined := strings.Join(argv, " ")
				switch {
				case strings.Contains(joined, "kubeadm version"):
					return ToolResult{Stdout: []byte("v1.36.2\n")}
				case strings.Contains(joined, "get configmap kubeadm-config"):
					return ToolResult{Stdout: []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\n" + tc.dns)}
				case strings.Contains(joined, "get endpoints kubernetes"):
					return ToolResult{Stdout: testKubeAPIServerEndpoints("10.0.0.1")}
				case strings.Contains(joined, "kubelet --version"):
					return ToolResult{Stdout: []byte("Kubernetes v1.36.2\n")}
				case strings.Contains(joined, "kubeadm upgrade"):
					upgradeCommands = append(upgradeCommands, argv[2])
					ignore := ""
					for _, arg := range argv {
						if strings.HasPrefix(arg, "--ignore-preflight-errors") {
							ignore = arg
						}
					}
					want := ""
					if tc.wantIgnore {
						want = "--ignore-preflight-errors=CoreDNSUnsupportedPlugins,CoreDNSMigration"
					}
					if ignore != want {
						t.Errorf("%s preflight flag = %q, want %q", argv[2], ignore, want)
					}
					if tc.check != "" && !strings.Contains(ignore, tc.check) {
						return ToolResult{Err: errors.New(tc.check), ExitStatus: 1}
					}
				}
				return ToolResult{}
			}

			executor.RunTool = mountingTool(observingTool(executor.RunTool))
			err := executor.Execute(context.Background(), record)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), tc.check) {
					t.Fatalf("Execute() = %v, want %s failure", err, tc.check)
				}
				if !slices.Equal(upgradeCommands, []string{"plan"}) {
					t.Fatalf("commands after failed preflight = %v", upgradeCommands)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(upgradeCommands, []string{"plan", "apply"}) {
					t.Fatalf("upgrade commands = %v", upgradeCommands)
				}
			}
		})
	}
}

func TestKubeadmUpgradeRejectsUnknownDNSOwnership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result ToolResult
	}{
		{name: "API unavailable", result: ToolResult{ExitStatus: 1, Err: errors.New("API unavailable")}},
		{name: "empty"},
		{name: "malformed", result: ToolResult{Stdout: []byte("dns: [")}},
		{name: "wrong kind", result: ToolResult{Stdout: []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\ndns: {disabled: true}\n")}},
		{name: "invalid disabled", result: ToolResult{Stdout: []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\ndns: {disabled: invalid}\n")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, store, record, _ := kubeadmUpgradeFixture(t, "apply")
			executor := newUpgradeExecutor(root, store)
			executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				joined := strings.Join(argv, " ")
				switch {
				case strings.Contains(joined, "kubeadm version"):
					return ToolResult{Stdout: []byte("v1.36.2\n")}
				case strings.Contains(joined, "get configmap kubeadm-config"):
					return tc.result
				case strings.Contains(joined, "kubeadm upgrade"), joined == "systemctl stop kubelet.service":
					t.Fatalf("upgrade proceeded with unknown ownership: %s", joined)
				}
				return ToolResult{}
			}

			executor.RunTool = mountingTool(observingTool(executor.RunTool))
			if err := executor.Execute(context.Background(), record); err == nil || !strings.Contains(err.Error(), "live kubeadm") {
				t.Fatalf("Execute() = %v, want live config failure", err)
			}
			failed, err := store.Read(record.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			if !failed.Terminal || failed.RecoveryRequired || failed.ExternalMutationStarted {
				t.Fatalf("failure must permit a corrected retry: %+v", failed)
			}
		})
	}
}

func TestLocalKubeAPIServerEndpointUsesManifestAddressAndPort(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "etc/kubernetes/manifests/kube-apiserver.yaml"), "apiVersion: v1\nkind: Pod\nspec:\n  containers:\n    - name: kube-apiserver\n      command:\n        - kube-apiserver\n        - --secure-port=7443\n        - --advertise-address=2001:db8::1\n")

	endpoint, err := localKubeAPIServerEndpoint(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := endpoint.URL(), "https://[2001:db8::1]:7443"; got != want {
		t.Fatalf("local API endpoint = %q, want %q", got, want)
	}
}

func TestInstallKubeletGate(t *testing.T) {
	root := t.TempDir()
	executor := NewExecutor(root, operation.Store{}, "agent-test")
	gate := "/run/katl/operation-gates/upgrade-1/target-kubelet-released"
	unit := "kubelet.service.d/20-katl-upgrade-gate.conf"
	if err := executor.installKubeletGate(gate, unit); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "run/systemd/system", unit))
	if err != nil || string(data) != "[Unit]\nConditionPathExists="+gate+"\n" {
		t.Fatalf("kubelet gate drop-in = %q, %v", data, err)
	}
}

func TestActivateKubeletAPIHandoffClearsUpgradeGate(t *testing.T) {
	root := t.TempDir()
	executor := NewExecutor(root, operation.Store{}, "agent-test")
	drain := kubeAPIServerDrain{
		KubeletConfig: "/var/lib/katl/operations/upgrade-1/kubelet-peer.conf",
		KubeletDropIn: "/run/systemd/system/kubelet.service.d/25-katl-upgrade-api-handoff.conf",
	}
	var commands [][]string
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		commands = append(commands, append([]string(nil), argv...))
		if strings.Join(argv, " ") == "systemctl show --property=Environment --value kubelet.service" {
			return ToolResult{Stdout: []byte("KUBELET_KUBECONFIG_ARGS=--kubeconfig=" + drain.KubeletConfig + "\n")}
		}
		return ToolResult{}
	}
	if err := executor.activateKubeletAPIHandoff(context.Background(), drain); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(rootedRuntimePath(root, drain.KubeletDropIn))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[Unit]\nConditionPathExists=\n", "[Service]\n", "--kubeconfig=" + drain.KubeletConfig} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("kubelet API handoff missing %q:\n%s", want, data)
		}
	}
	assertCommandOrder(
		t, commands,
		"systemctl daemon-reload",
		"systemctl restart kubelet.service",
		"systemctl is-active --quiet kubelet.service",
		"systemctl show --property=Environment --value kubelet.service",
	)
}

func TestExecutorKeepsRecoveryRequiredAfterKubeadmMutationFailure(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "worker")
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	if _, err := nodeidentity.WriteEnrollment(root, "worker-1", "0123456789abcdef0123456789abcdef", nil); err != nil {
		t.Fatal(err)
	}
	sawAPIServerDrain := false
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "/usr/bin/killall") {
			sawAPIServerDrain = true
		}
		if strings.Contains(joined, "/usr/bin/kubeadm version") {
			return ToolResult{Stdout: []byte("v1.36.2\n")}
		}
		if strings.Contains(joined, "kubeadm upgrade node") {
			return ToolResult{Err: errors.New("interrupted"), ExitStatus: 1, Stderr: []byte("token=abcdef.0123456789abcdef\n")}
		}
		return ToolResult{}
	}
	executor.RunTool = mountingTool(observingTool(executor.RunTool))
	if err := executor.Execute(context.Background(), record); err == nil {
		t.Fatal("Execute() error = nil")
	}
	failed, err := store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !failed.Terminal || !failed.RecoveryRequired || failed.Result != operation.ResultFailedNeedsRepair || failed.HostRollback != "gen0" || !failed.PostMutationRollbackAllowed {
		t.Fatalf("failed operation = %+v", failed)
	}
	if !strings.Contains(failed.NextAction, "host rollback does not repair") {
		t.Fatalf("next action = %q", failed.NextAction)
	}
	// The candidate left behind refuses the retry, so the failure and the
	// refusal both give the command that removes it.
	remove := "'katlctl node generations remove " + failed.CandidateGenerationID + " worker-1 --config cluster.yaml'"
	if !strings.Contains(failed.NextAction, remove) {
		t.Fatalf("next action = %q, want %s", failed.NextAction, remove)
	}
	executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
	if err := executor.validateMutationBase(""); err == nil || !strings.Contains(err.Error(), remove) {
		t.Fatalf("retry refusal = %v, want %s", err, remove)
	}
	if len(failed.DiagnosticArtifacts) == 0 {
		t.Fatal("missing redacted diagnostic artifact")
	}
	data, err := os.ReadFile(filepath.Join(root, "var/lib/katl/operations", record.OperationID, strings.TrimPrefix(failed.DiagnosticArtifacts[0].Path, "/")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "0123456789abcdef") {
		t.Fatalf("diagnostic leaked secret: %q", data)
	}
	if sawAPIServerDrain {
		t.Fatal("worker upgrade drained kube-apiserver")
	}
}

func TestExecutorStopsBeforeKubeadmWhenAPIServerDrainFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  ToolRunner
		wait ContextWaiter
		want string
	}{
		{
			name: "signal",
			run: func(_ context.Context, argv []string, _ func(int)) ToolResult {
				joined := strings.Join(argv, " ")
				if strings.Contains(joined, "/usr/bin/kubeadm version") {
					return ToolResult{Stdout: []byte("v1.36.2\n")}
				}
				if strings.Contains(joined, "get endpoints kubernetes") {
					return ToolResult{Stdout: testKubeAPIServerEndpoints("10.0.0.1", "10.0.0.2")}
				}
				if joined == "systemctl show --property=Environment --value kubelet.service" {
					return ToolResult{Stdout: []byte("KUBELET_KUBECONFIG_ARGS=--kubeconfig=/var/lib/katl/operations/kubeadm-upgrade-1/kubelet-peer.conf\n")}
				}
				if strings.Contains(joined, "/usr/bin/killall") {
					return ToolResult{ExitStatus: 1, Stderr: []byte("no process found")}
				}
				return ToolResult{}
			},
			want: "gracefully terminate kube-apiserver",
		},
		{
			name: "wait",
			run: func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if strings.Contains(strings.Join(argv, " "), "/usr/bin/kubeadm version") {
					return ToolResult{Stdout: []byte("v1.36.2\n")}
				}
				if strings.Contains(strings.Join(argv, " "), "get endpoints kubernetes") {
					return ToolResult{Stdout: testKubeAPIServerEndpoints("10.0.0.1", "10.0.0.2")}
				}
				if strings.Join(argv, " ") == "systemctl show --property=Environment --value kubelet.service" {
					return ToolResult{Stdout: []byte("KUBELET_KUBECONFIG_ARGS=--kubeconfig=/var/lib/katl/operations/kubeadm-upgrade-1/kubelet-peer.conf\n")}
				}
				return ToolResult{}
			},
			wait: func(_ context.Context, delay time.Duration) error {
				if delay != kubeAPIServerDrainDelay {
					t.Fatalf("API server drain delay = %s", delay)
				}
				return context.Canceled
			},
			want: "wait for kube-apiserver connections to drain",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, store, record, now := kubeadmUpgradeFixture(t, "control-plane")
			executor := newUpgradeExecutor(root, store)
			executor.Async = false
			executor.Now = func() time.Time { return now.Add(time.Minute) }
			executor.RunTool = tc.run
			if tc.wait != nil {
				executor.WaitBeforeKubeadm = tc.wait
			}
			executor.RunTool = mountingTool(observingTool(executor.RunTool))
			if err := executor.Execute(context.Background(), record); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Execute() error = %v, want %q", err, tc.want)
			}
			failed, err := store.Read(record.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			if !failed.Terminal || failed.RecoveryRequired || failed.ExternalMutationStarted || failed.Result != "failed" {
				t.Fatalf("failed operation = %+v", failed)
			}
			for _, invocation := range failed.Invocations {
				if strings.Contains(strings.Join(invocation.ChildProcess, " "), "kubeadm upgrade node") {
					t.Fatalf("kubeadm ran after API server drain failure: %+v", invocation)
				}
			}
		})
	}
}

func TestExecutorKeepsSingleControlPlaneAvailableForKubeadm(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "control-plane")
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
	executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error {
		t.Fatal("single control plane waited for API connection drain")
		return nil
	}
	var commands [][]string
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		commands = append(commands, append([]string(nil), argv...))
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "/usr/bin/kubeadm version"):
			return ToolResult{Stdout: []byte("v1.36.2\n")}
		case strings.Contains(joined, "get endpoints kubernetes"):
			return ToolResult{Stdout: testKubeAPIServerEndpoints("10.0.0.1")}
		case strings.Contains(joined, "kubelet --version"):
			return ToolResult{Stdout: []byte("Kubernetes v1.36.2\n")}
		default:
			return ToolResult{}
		}
	}
	executor.RunTool = mountingTool(observingTool(executor.RunTool))
	if err := executor.Execute(context.Background(), record); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	for _, command := range commands {
		if strings.Contains(strings.Join(command, " "), "/usr/bin/killall") {
			t.Fatalf("single control plane was terminated before kubeadm: %v", command)
		}
	}
}

func TestExecutorKeepsLocalAPIServerWhenNoPeerIsReady(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "control-plane")
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	killed := false
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "/usr/bin/kubeadm version"):
			return ToolResult{Stdout: []byte("v1.36.2\n")}
		case strings.Contains(joined, "get endpoints kubernetes"):
			return ToolResult{Stdout: testKubeAPIServerEndpoints("10.0.0.1", "10.0.0.2")}
		case strings.Contains(joined, "--server https://10.0.0.2:6443"):
			return ToolResult{ExitStatus: 1, Stderr: []byte("peer unavailable")}
		case strings.Contains(joined, "/usr/bin/killall"):
			killed = true
		}
		return ToolResult{}
	}
	executor.RunTool = mountingTool(observingTool(executor.RunTool))
	err := executor.Execute(context.Background(), record)
	if err == nil || !strings.Contains(err.Error(), "no alternate Kubernetes API endpoint passed authenticated readiness") {
		t.Fatalf("Execute() error = %v", err)
	}
	if killed {
		t.Fatal("local kube-apiserver was terminated without a ready peer")
	}
	failed, err := store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !failed.Terminal || failed.RecoveryRequired || failed.ExternalMutationStarted || failed.Result != "failed" {
		t.Fatalf("failed operation = %+v", failed)
	}
}

func TestExecutorRestoresKubeletAfterHandoffActivationFailure(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "control-plane")
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	var commands [][]string
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		commands = append(commands, append([]string(nil), argv...))
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "/usr/bin/kubeadm version"):
			return ToolResult{Stdout: []byte("v1.36.2\n")}
		case strings.Contains(joined, "get endpoints kubernetes"):
			return ToolResult{Stdout: testKubeAPIServerEndpoints("10.0.0.1", "10.0.0.2")}
		case joined == "systemctl is-active --quiet kubelet.service":
			return ToolResult{Err: errors.New("condition failed"), ExitStatus: 3}
		default:
			return ToolResult{}
		}
	}
	executor.RunTool = mountingTool(observingTool(executor.RunTool))
	err := executor.Execute(context.Background(), record)
	if err == nil || !strings.Contains(err.Error(), "activate alternate kubelet API access") {
		t.Fatalf("Execute() error = %v", err)
	}
	failed, err := store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !failed.Terminal || failed.RecoveryRequired || failed.Result != "failed" {
		t.Fatalf("failed operation = %+v", failed)
	}
	restarts := 0
	for _, command := range commands {
		if strings.Join(command, " ") == "systemctl restart kubelet.service" {
			restarts++
		}
	}
	if restarts != 2 {
		t.Fatalf("kubelet restarts = %d, want attempted handoff and source restoration", restarts)
	}
	for _, path := range []string{
		"var/lib/katl/operations/kubeadm-upgrade-1/kubeadm-peer.conf",
		"var/lib/katl/operations/kubeadm-upgrade-1/kubelet-peer.conf",
		"run/systemd/system/kubelet.service.d/25-katl-upgrade-api-handoff.conf",
	} {
		if _, err := os.Stat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary handoff path %s still exists: %v", path, err)
		}
	}
}

func TestExecutorPreservesKubeletAfterKubeadmFailure(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "apply")
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
	var commands [][]string
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		commands = append(commands, append([]string(nil), argv...))
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "/usr/bin/kubeadm version"):
			return ToolResult{Stdout: []byte("v1.36.2\n")}
		case strings.Contains(joined, "get endpoints kubernetes"):
			return ToolResult{Stdout: testKubeAPIServerEndpoints("10.0.0.1", "10.0.0.2")}
		case joined == "systemctl show --property=Environment --value kubelet.service":
			return ToolResult{Stdout: []byte("KUBELET_KUBECONFIG_ARGS=--kubeconfig=/var/lib/katl/operations/kubeadm-upgrade-1/kubelet-peer.conf\n")}
		case strings.Contains(joined, "kubeadm upgrade apply"):
			return ToolResult{Err: errors.New("health check failed"), ExitStatus: 1}
		case strings.Contains(joined, "get configmap kubeadm-config"):
			return ToolResult{Stdout: []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\n")}
		default:
			return ToolResult{}
		}
	}
	executor.RunTool = mountingTool(observingTool(executor.RunTool))
	if err := executor.Execute(context.Background(), record); err == nil || !strings.Contains(err.Error(), "health check failed") {
		t.Fatalf("Execute() error = %v", err)
	}
	failed, err := store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !failed.Terminal || !failed.RecoveryRequired || failed.Result != operation.ResultFailedNeedsRepair {
		t.Fatalf("failed operation = %+v", failed)
	}
	assertCommandOrder(
		t, commands,
		"systemctl restart kubelet.service",
		"/usr/bin/killall -s SIGTERM kube-apiserver",
		"kubeadm upgrade apply --yes v1.36.2",
		"systemctl daemon-reload",
	)
	for _, path := range []string{
		"var/lib/katl/operations/kubeadm-upgrade-1/kubeadm-peer.conf",
		"var/lib/katl/operations/kubeadm-upgrade-1/kubelet-peer.conf",
		"run/systemd/system/kubelet.service.d/25-katl-upgrade-api-handoff.conf",
	} {
		if _, err := os.Stat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary handoff path %s still exists: %v", path, err)
		}
	}
}

// An upgrade stopped after its payload is active ends with the candidate
// disposition and advice of one that fails at that step, and neither recovery
// nor removal deletes the candidate. A stop that took the node down with it
// leaves no mount, and the candidate stays all the same.
func TestUpgradeStoppedAfterActivationKeepsItsCandidate(t *testing.T) {
	// upgrade runs a control-plane upgrade that reaches health checking on the
	// target payload, where check ends it.
	upgrade := func(t *testing.T, check func() ToolResult) (*Executor, operation.OperationRecord) {
		root, store, record, now := kubeadmUpgradeFixture(t, "apply")
		executor := newUpgradeExecutor(root, store)
		executor.Async = false
		executor.Now = func() time.Time { return now.Add(time.Minute) }
		executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
		var commands [][]string
		healthy := successfulUpgradeTool(&commands)
		executor.RunTool = mountingTool(func(ctx context.Context, argv []string, started func(int)) ToolResult {
			if strings.Join(argv, " ") == "systemctl is-active --quiet containerd.service" {
				return check()
			}
			return healthy(ctx, argv, started)
		})
		executor.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
		func() {
			defer func() { _ = recover() }()
			_ = executor.Execute(context.Background(), record)
		}()
		return executor, record
	}
	read := func(t *testing.T, executor *Executor, id string) operation.OperationRecord {
		t.Helper()
		record, err := executor.Store.Read(id)
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	assertKept := func(t *testing.T, executor *Executor, got operation.OperationRecord, advice string) {
		t.Helper()
		if !got.Terminal || !got.RecoveryRequired || got.GenerationCommitState != operation.GenerationCommitCandidate || got.NextAction != advice {
			t.Fatalf("operation = %+v, want the candidate kept with advice %q", got, advice)
		}
		_, status, err := generation.ReadGeneration(executor.Root, "gen1")
		if err != nil || status.CommitState != generation.CommitStateCandidate {
			t.Fatalf("candidate = %+v, %v", status, err)
		}
	}
	assertInUse := func(t *testing.T, executor *Executor) {
		t.Helper()
		if err := executor.BootMover.Remove("gen1"); err == nil || !strings.Contains(err.Error(), "in use") {
			t.Fatalf("Remove(candidate) error = %v, want a refusal of a generation in use", err)
		}
	}

	t.Run("release failed", func(t *testing.T) {
		executor, record := upgrade(t, func() ToolResult { return ToolResult{ExitStatus: 1} })
		current := read(t, executor, record.OperationID)
		current.KubeadmUpgradeEvidence.KubeletGateState = upgradeGateReleaseFailed

		next := keptUpgradeNextAction(executor.Root, &current)

		if strings.Count(next, "katlctl node reboot") != 1 || !strings.Contains(next, "--config cluster.yaml', then run 'katlctl node generations remove gen1") {
			t.Fatalf("next action = %q, want one reboot ahead of the removal", next)
		}
	})

	failed, record := upgrade(t, func() ToolResult { return ToolResult{ExitStatus: 1} })
	inProcess := read(t, failed, record.OperationID)
	if !strings.Contains(inProcess.NextAction, "katlctl node reboot") || !strings.Contains(inProcess.NextAction, "generations remove gen1") {
		t.Fatalf("next action = %q, want a reboot before removing the candidate", inProcess.NextAction)
	}
	assertKept(t, failed, inProcess, inProcess.NextAction)
	assertInUse(t, failed)

	for _, rebooted := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped, rebooted=%t", rebooted), func(t *testing.T) {
			executor, record := upgrade(t, func() ToolResult { panic("agent stopped") })
			want := inProcess.NextAction
			if rebooted {
				if err := os.RemoveAll(filepath.Join(executor.Root, "run/katl")); err != nil {
					t.Fatal(err)
				}
				want = strings.Replace(want, "run 'katlctl node reboot <node> --config cluster.yaml', then ", "", 1)
				want = strings.Replace(want, "run 'katlctl node reboot cp-1 --config cluster.yaml', then ", "", 1)
			}
			if _, err := executor.Store.Update(record.OperationID, "interrupted", "interrupted", func(current operation.OperationRecord) (operation.OperationRecord, error) {
				current.Interruption = "agent stopped"
				return current, nil
			}); err != nil {
				t.Fatal(err)
			}

			if err := recoverInterruptedOperations(executor.BootMover, executor.Store, executor.Now()); err != nil {
				t.Fatalf("recoverInterruptedOperations() error = %v", err)
			}

			assertKept(t, executor, read(t, executor, record.OperationID), want)
			if !rebooted {
				assertInUse(t, executor)
			}
		})
	}
}

func TestWriteKubeadmPeerConfigPreservesCredentials(t *testing.T) {
	root := t.TempDir()
	source := "apiVersion: v1\nkind: Config\nclusters:\n  - name: kubernetes\n    cluster:\n      certificate-authority-data: Y2E=\n      server: https://172.31.250.1:6443\ncontexts:\n  - name: admin\n    context:\n      cluster: kubernetes\n      user: admin\ncurrent-context: admin\nusers:\n  - name: admin\n    user:\n      client-certificate-data: Y2VydA==\n      client-key-data: a2V5\n"
	writeTestFile(t, filepath.Join(root, "etc/kubernetes/admin.conf"), source)
	if err := os.MkdirAll(filepath.Join(root, "var/lib/katl/operations/upgrade-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	logicalPath, err := writeKubeadmPeerConfig(root, "upgrade-1", "https://10.1.1.111:6443")
	if err != nil {
		t.Fatal(err)
	}
	hostPath := rootedRuntimePath(root, logicalPath)
	data, err := os.ReadFile(hostPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"server: https://10.1.1.111:6443", "certificate-authority-data: Y2E=", "client-certificate-data: Y2VydA==", "client-key-data: a2V5"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("peer kubeconfig missing %q:\n%s", want, data)
		}
	}
	info, err := os.Stat(hostPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("peer kubeconfig mode = %#o, want 0600", info.Mode().Perm())
	}
	if err := os.WriteFile(hostPath, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := writeKubeadmPeerConfig(root, "upgrade-1", "https://10.1.1.112:6443"); err != nil {
		t.Fatalf("replace stale peer kubeconfig: %v", err)
	}
	data, err = os.ReadFile(hostPath)
	if err != nil || !strings.Contains(string(data), "server: https://10.1.1.112:6443") {
		t.Fatalf("replaced peer kubeconfig = %q, %v", data, err)
	}
}

func TestWriteKubeletPeerConfigPreservesCredentials(t *testing.T) {
	root := t.TempDir()
	source := "apiVersion: v1\nkind: Config\nclusters:\n  - name: kubernetes\n    cluster:\n      certificate-authority-data: Y2E=\n      server: https://10.1.1.110:6443\ncontexts:\n  - name: system:node:cp-1@kubernetes\n    context:\n      cluster: kubernetes\n      user: system:node:cp-1\ncurrent-context: system:node:cp-1@kubernetes\nusers:\n  - name: system:node:cp-1\n    user:\n      client-certificate-data: Y2VydA==\n      client-key-data: a2V5\n"
	writeTestFile(t, filepath.Join(root, "etc/kubernetes/kubelet.conf"), source)
	if err := os.MkdirAll(filepath.Join(root, "var/lib/katl/operations/upgrade-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	logicalPath, err := writeKubeletPeerConfig(root, "upgrade-1", "https://10.1.1.111:6443")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(rootedRuntimePath(root, logicalPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"server: https://10.1.1.111:6443", "certificate-authority-data: Y2E=", "client-certificate-data: Y2VydA==", "client-key-data: a2V5"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("peer kubelet config missing %q:\n%s", want, data)
		}
	}
}

func TestCleanupManagedKubernetesUpgradeArtifact(t *testing.T) {
	root := t.TempDir()
	digest := strings.Repeat("a", 64)
	logicalPath := filepath.ToSlash(filepath.Join("/var/lib/katl/artifacts", kubernetesUpgradeUploadDirectory, digest+".raw"))
	managed := rootedRuntimePath(root, logicalPath)
	if err := os.MkdirAll(filepath.Dir(managed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managed, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	request := operation.KubernetesSysextUpdate{TargetSysextPath: logicalPath, TargetSysextSHA256: digest}
	if err := cleanupManagedKubernetesUpgradeArtifact(root, request); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(managed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed artifact stat error = %v, want not exist", err)
	}
	unmanaged := rootedRuntimePath(root, "/var/lib/katl/artifacts/operator.raw")
	if err := os.WriteFile(unmanaged, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	request.TargetSysextPath = "/var/lib/katl/artifacts/operator.raw"
	if err := cleanupManagedKubernetesUpgradeArtifact(root, request); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unmanaged); err != nil {
		t.Fatalf("unmanaged artifact was removed: %v", err)
	}
}

func TestExecutorRestoresSourcePayloadAndKubeletWhenLiveActivationFails(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "worker")
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	restarts := 0
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "/usr/bin/kubeadm version"):
			return ToolResult{Stdout: []byte("v1.36.2\n")}
		case joined == "systemctl restart kubelet.service":
			restarts++
			if restarts == 1 {
				return ToolResult{Err: errors.New("target kubelet failed"), ExitStatus: 1}
			}
		}
		return ToolResult{}
	}
	executor.RunTool = mountingTool(observingTool(executor.RunTool))
	if err := executor.Execute(context.Background(), record); err == nil {
		t.Fatal("Execute() error = nil")
	}
	if restarts != 2 {
		t.Fatalf("kubelet restarts = %d, want failed target restart and source recovery restart", restarts)
	}
	source, _, err := generation.ReadGeneration(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}
	assertKubernetesPayload(t, root, source.Sysexts[0].SHA256)
	target := filepath.Join(root, "run/katl/extensions/kubernetes", record.KubernetesSysextUpdate.TargetSysextSHA256)
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target payload is still mounted: %v", err)
	}
	failed, err := store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !failed.RecoveryRequired || failed.Result != operation.ResultFailedNeedsRepair {
		t.Fatalf("failed operation = %+v", failed)
	}
}

func TestValidateKubeadmUpgradeExecutionSafetyInputs(t *testing.T) {
	base := &agentapi.KubernetesSysextUpdateOperationRequest{
		TargetPayloadVersion: "v1.36.2", TargetSysextPath: "/var/lib/katl/artifacts/kubernetes.raw", TargetSysextSha256: strings.Repeat("a", 64),
		CandidateGenerationId: "gen1", UpgradeRole: "apply", SourcePayloadVersion: "v1.36.1", SnapshotRef: "snapshot-1", SnapshotDigest: strings.Repeat("b", 64),
		SnapshotCreatedAt: "2026-07-11T12:00:00Z", CapturedMemberListDigest: strings.Repeat("c", 64), SnapshotStorageLocation: "/var/lib/katl/etcd-snapshots/snapshot-1.db", SnapshotOperatorIdentity: "operator-a",
	}
	if err := validateKubernetesSysextUpdateRequest(OperationKindKubeadmUpgrade, base); err != nil {
		t.Fatalf("valid request: %v", err)
	}
	bundle := proto.Clone(base).(*agentapi.KubernetesSysextUpdateOperationRequest)
	bundle.TargetSysextPath = ""
	bundle.TargetSysextSha256 = ""
	bundle.TargetSysextSizeBytes = 0
	bundle.SnapshotRef = ""
	bundle.SnapshotDigest = ""
	bundle.SnapshotCreatedAt = ""
	bundle.CapturedMemberListDigest = ""
	bundle.SnapshotStorageLocation = ""
	bundle.SnapshotOperatorIdentity = ""
	bundle.KubernetesBundleSource = "https://ghcr.io/v2/katl-dev/kubernetes"
	bundle.KubernetesBundleRef = "ghcr.io/katl-dev/kubernetes@sha256:" + strings.Repeat("d", 64)
	if err := validateKubernetesSysextUpdateRequest(OperationKindKubeadmUpgrade, bundle); err != nil {
		t.Fatalf("valid bundle request: %v", err)
	}
	bundle.TargetSysextPath = base.TargetSysextPath
	bundle.TargetSysextSha256 = base.TargetSysextSha256
	if err := validateKubernetesSysextUpdateRequest(OperationKindKubeadmUpgrade, bundle); err == nil || !strings.Contains(err.Error(), "resolved by the node") {
		t.Fatalf("operator-resolved target error = %v", err)
	}
	missing := proto.Clone(base).(*agentapi.KubernetesSysextUpdateOperationRequest)
	missing.SnapshotDigest = ""
	if err := validateKubernetesSysextUpdateRequest(OperationKindKubeadmUpgrade, missing); err == nil || !strings.Contains(err.Error(), "snapshotDigest is required") {
		t.Fatalf("missing snapshot error = %v", err)
	}
	skip := proto.Clone(base).(*agentapi.KubernetesSysextUpdateOperationRequest)
	skip.TargetPayloadVersion = "v1.38.0"
	if err := validateKubernetesSysextUpdateRequest(OperationKindKubeadmUpgrade, skip); err == nil || !strings.Contains(err.Error(), "only a newer patch or the next minor") {
		t.Fatalf("skip error = %v", err)
	}
}

func TestExecutorResolvesUpgradeBundleInsideNode(t *testing.T) {
	root := t.TempDir()
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	executor := newUpgradeExecutor(root, store)
	source, ref := configureExecutorBundle(t, executor, "v1.35.1", "target-payload")
	record := createUnresolvedUpgradeRecord(t, store, "resolve-upgrade", &operation.KubernetesSysextUpdate{TargetPayloadVersion: "v1.35.1", CandidateGenerationID: "gen1", UpgradeRole: "worker", SourcePayloadVersion: "v1.35.0", KubernetesBundleSource: source, KubernetesBundleRef: ref})
	resolved, err := executor.resolveKubernetesUpgradePayload(context.Background(), record)
	if err != nil {
		t.Fatal(err)
	}
	request := resolved.KubernetesSysextUpdate
	if request.TargetSysextPath == "" || request.TargetSysextSHA256 == "" || request.TargetSysextSize == 0 || request.BundleManifestDigest == "" {
		t.Fatalf("resolved request = %#v", request)
	}
	if strings.HasPrefix(request.TargetSysextPath, root) {
		t.Fatalf("resolved path leaked host root: %s", request.TargetSysextPath)
	}
	if err := verifyFileDigest(rootedRuntimePath(root, request.TargetSysextPath), request.TargetSysextSHA256, request.TargetSysextSize); err != nil {
		t.Fatalf("resolved payload: %v", err)
	}
	events, err := store.EventsAfter(record.OperationID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[1].EventType != "target-resolving" || events[1].Record.Phase != "target-resolving" || events[2].EventType != "target-resolved" {
		t.Fatalf("resolution events = %#v", events)
	}
}

func TestExecutorCapturesUpgradeSnapshotInsideNode(t *testing.T) {
	root := t.TempDir()
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	record := createUnresolvedUpgradeRecord(t, store, "snapshot-upgrade", &operation.KubernetesSysextUpdate{TargetPayloadVersion: "v1.36.2", TargetSysextPath: "/var/lib/katl/artifacts/kubernetes.raw", TargetSysextSHA256: strings.Repeat("a", 64), CandidateGenerationID: "gen1", UpgradeRole: "apply", SourcePayloadVersion: "v1.36.1"})
	executor := newUpgradeExecutor(root, store)
	executor.Now = func() time.Time { return time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC) }
	executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		joined := strings.Join(argv, " ")
		switch {
		case joined == "crictl ps --state Running --name etcd -q":
			return ToolResult{Stdout: []byte("etcd-container\n")}
		case strings.Contains(joined, "snapshot save"):
			location := argv[len(argv)-1]
			path := rootedRuntimePath(root, location)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return ToolResult{Err: err, ExitStatus: 1}
			}
			if err := os.WriteFile(path, testEtcdSnapshot(), 0o600); err != nil {
				return ToolResult{Err: err, ExitStatus: 1}
			}
			return ToolResult{}
		case strings.Contains(joined, "snapshot status"):
			// The etcd container sees only the data directory.
			location := argv[len(argv)-2]
			if _, err := os.Stat(rootedRuntimePath(root, location)); err != nil || !strings.HasPrefix(location, "/var/lib/etcd/") {
				return ToolResult{Err: errors.New("cannot open " + location), ExitStatus: 1}
			}
			return ToolResult{Stdout: []byte(`{"hash":123,"revision":42,"totalKey":7}`)}
		default:
			return ToolResult{Err: errors.New("unexpected command: " + joined), ExitStatus: 1}
		}
	}
	record, err = store.Update(record.OperationID, "etcd-observed", "etcd-observed", func(current operation.OperationRecord) (operation.OperationRecord, error) {
		current.KubeadmUpgradeEvidence.Etcd = testUpgradeEtcdEvidence()
		return current, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := executor.prepareKubeadmUpgradeSnapshot(context.Background(), record)
	if err != nil {
		t.Fatal(err)
	}
	request := resolved.KubernetesSysextUpdate
	if request.SnapshotRef == "" || request.SnapshotDigest == "" || request.SnapshotCreatedAt == "" || request.CapturedMemberListDigest == "" || request.SnapshotStorageLocation == "" || request.SnapshotOperatorIdentity != "katlctl" {
		t.Fatalf("snapshot request = %#v", request)
	}
	if err := verifyFileDigest(rootedRuntimePath(root, request.SnapshotStorageLocation), request.SnapshotDigest, 0); err != nil {
		t.Fatalf("snapshot evidence: %v", err)
	}
	if want := "/var/lib/katl/etcd-snapshots/snapshot-upgrade.db"; request.SnapshotStorageLocation != want {
		t.Fatalf("snapshot location = %q, want %q", request.SnapshotStorageLocation, want)
	}
	// kubeadm copies the data directory into its backup.
	if left, err := os.ReadDir(filepath.Join(root, "var/lib/etcd/katl-snapshots")); err != nil || len(left) != 0 {
		t.Fatalf("snapshots left in the etcd data directory = %v, %v", left, err)
	}
}

func createUnresolvedUpgradeRecord(t *testing.T, store operation.Store, id string, request *operation.KubernetesSysextUpdate) operation.OperationRecord {
	t.Helper()
	now := time.Date(2026, 7, 12, 11, 0, 0, 0, time.UTC)
	record, err := store.Create(operation.OperationRecord{OperationID: id, OperationKind: OperationKindKubeadmUpgrade, Scope: "kubeadm-state", Actor: "katlctl", RequestDigest: strings.Repeat("f", 64), Phase: "accepted", PhasePlan: kubeadmUpgradePhasePlan(request.UpgradeRole), CompletedPhases: []string{"accepted"}, PhaseIndex: 1, CandidateGenerationID: request.CandidateGenerationID, KubernetesSysextUpdate: request, KubeadmUpgradeEvidence: &operation.KubeadmUpgradeEvidence{TargetKubeadmAccessMode: kubeadmAccessOperationPrivate, KubeletActivationGate: kubeletGateOperationReleased, KubeletGateState: "locked", SourceKubeletPolicy: "keep-running"}, ActivationMode: operation.ActivationModeLive, ActivationState: operation.ActivationStatePending, GenerationCommitState: operation.GenerationCommitCandidate, PostKubeadmHealthState: operation.PostKubeadmHealthNotRun, ResourceLocks: []string{"generation-state.lock", "kubeadm-state.lock"}}, "accepted", now)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestExecutorRefusesUpgradeBeforeMutationWhenSafetyGateFails(t *testing.T) {
	for _, tc := range []struct {
		name        string
		prepare     func(t *testing.T, root string, record operation.OperationRecord)
		failCommand string
		want        string
	}{
		{name: "snapshot digest", prepare: func(t *testing.T, root string, record operation.OperationRecord) {
			if err := os.WriteFile(filepath.Join(root, strings.TrimPrefix(record.KubernetesSysextUpdate.SnapshotStorageLocation, "/")), []byte("corrupt"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, want: "verify referenced etcd snapshot"},
		{name: "target payload mount", failCommand: "--mount --mkdir", want: "mount target Kubernetes payload"},
		{name: "kubelet gate reload", failCommand: "systemctl daemon-reload", want: "load target kubelet activation gate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, store, record, now := kubeadmUpgradeFixture(t, "control-plane")
			if tc.prepare != nil {
				tc.prepare(t, root, record)
			}
			executor := newUpgradeExecutor(root, store)
			executor.Async = false
			executor.Now = func() time.Time { return now.Add(time.Minute) }
			executor.RunTool = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				joined := strings.Join(argv, " ")
				if tc.failCommand != "" && strings.Contains(joined, tc.failCommand) {
					return ToolResult{Err: errors.New("refused"), ExitStatus: 1}
				}
				if strings.Contains(joined, "/usr/bin/kubeadm version") {
					return ToolResult{Stdout: []byte("v1.36.2\n")}
				}
				return ToolResult{}
			}
			executor.RunTool = mountingTool(observingTool(executor.RunTool))
			if err := executor.Execute(context.Background(), record); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Execute() error = %v, want %q", err, tc.want)
			}
			failed, err := store.Read(record.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			if !failed.Terminal || failed.RecoveryRequired || failed.ExternalMutationStarted || failed.MutatingToolRan || failed.GenerationCommitState != operation.GenerationCommitAbandoned {
				t.Fatalf("pre-mutation failure = %+v", failed)
			}
			if _, status, err := generation.ReadGeneration(root, "gen1"); err == nil && status.CommitState != generation.CommitStateAbandoned {
				t.Fatalf("candidate status = %+v", status)
			}
		})
	}
}

// assertLayer checks that generation id records the path inventory of the Katl
// image with digest.
func assertLayer(t *testing.T, root, id, digest string) {
	t.Helper()
	records, err := generation.ReadExtensionRecords(root, id)
	if err != nil {
		t.Fatalf("ReadExtensionRecords(%s) error = %v", id, err)
	}
	if records != nil {
		for _, layer := range records.Layers {
			if layer.SHA256 != digest {
				continue
			}
			if _, ok := layer.Image.Paths["usr/bin/kubelet"]; !ok {
				t.Fatalf("generation %s layer %s paths = %v, want usr/bin/kubelet", id, digest, layer.Image.Paths)
			}
			return
		}
	}
	t.Fatalf("generation %s records = %+v, want a layer for %s", id, records, digest)
}

// kubeadmUpgradeFixture builds a node that runs gen0. selecting, when given,
// adds to gen0 before publication and returns the extension records it holds.
func kubeadmUpgradeFixture(t *testing.T, role string, selecting ...func(string, *generation.GenerationSpec, *manifest.NodeConfig) generation.ExtensionRecords) (string, operation.Store, operation.OperationRecord, time.Time) {
	t.Helper()
	external := role == "external-worker"
	if external {
		role = "worker"
	}
	root := t.TempDir()
	now := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/machine-id"), []byte("0123456789abcdef0123456789abcdef\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "etc/hostname"), "cp-1\n")
	writeTestFile(t, filepath.Join(root, "proc/self/mountinfo"), "")
	writeKubeletStartup(t, root)
	writeTestFile(t, filepath.Join(root, "etc/kubernetes/admin.conf"), "apiVersion: v1\nkind: Config\nclusters:\n  - name: kubernetes\n    cluster:\n      certificate-authority-data: Y2E=\n      server: https://10.0.0.100:6443\ncontexts:\n  - name: kubernetes-admin@kubernetes\n    context:\n      cluster: kubernetes\n      user: kubernetes-admin\ncurrent-context: kubernetes-admin@kubernetes\nusers:\n  - name: kubernetes-admin\n    user:\n      client-certificate-data: Y2VydA==\n      client-key-data: a2V5\n")
	writeTestFile(t, filepath.Join(root, "etc/kubernetes/kubelet.conf"), "apiVersion: v1\nkind: Config\nclusters:\n  - name: kubernetes\n    cluster:\n      certificate-authority-data: Y2E=\n      server: https://10.0.0.1:6443\ncontexts:\n  - name: system:node:cp-1@kubernetes\n    context:\n      cluster: kubernetes\n      user: system:node:cp-1\ncurrent-context: system:node:cp-1@kubernetes\nusers:\n  - name: system:node:cp-1\n    user:\n      client-certificate-data: Y2VydA==\n      client-key-data: a2V5\n")
	writeTestFile(t, filepath.Join(root, "etc/kubernetes/manifests/kube-apiserver.yaml"), "apiVersion: v1\nkind: Pod\nspec:\n  containers:\n    - name: kube-apiserver\n      command:\n        - kube-apiserver\n        - --advertise-address=10.0.0.1\n")
	writeTestFile(t, filepath.Join(root, "etc/kubernetes/manifests/etcd.yaml"), "apiVersion: v1\nkind: Pod\nspec:\n  containers:\n    - name: etcd\n      image: registry.k8s.io/etcd:3.6.5-0\n")
	target := extensionimagetest.KatlSysext(t, "katl-kubernetes", "target")
	targetDigest := sha256.Sum256(target)
	targetSHA := hex.EncodeToString(targetDigest[:])
	snapshot := testEtcdSnapshot()
	snapshotDigest := sha256.Sum256(snapshot)
	snapshotSHA := hex.EncodeToString(snapshotDigest[:])
	confextPath := filepath.Join(root, "var/lib/katl/generations/gen0/confext")
	if err := os.MkdirAll(filepath.Join(confextPath, "etc/systemd/network"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confextPath, "etc/systemd/network/20-node.network"), []byte("[Network]\nDHCP=yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Operator host configuration files may be restricted to root or its group.
	for name, mode := range map[string]os.FileMode{"etc/katl/private.conf": 0o600, "etc/katl/group.conf": 0o640} {
		if err := os.MkdirAll(filepath.Join(confextPath, filepath.Dir(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(confextPath, name), []byte("operator content\n"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(confextPath, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	// The generated confext carries the rendered kubeadm input of the node.
	kubeadmFile := filepath.Join(confextPath, "etc/katl/kubeadm/default/config.yaml")
	if err := os.MkdirAll(filepath.Dir(kubeadmFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kubeadmFile, withKubernetesVersion(bootstrapRuntimeKubeadmConfigs("control-plane")["default"], "v1.36.1").Config.Content, 0o600); err != nil {
		t.Fatal(err)
	}
	confextSHA, err := generation.DigestDirectory(confextPath)
	if err != nil {
		t.Fatal(err)
	}
	endpointAdvertiser := extensionimagetest.KatlSysext(t, "katl-endpoint-advertiser")
	endpointAdvertiserDigest := sha256.Sum256(endpointAdvertiser)
	endpointAdvertiserPath := filepath.Join(root, "var/lib/katl/generations/gen0/sysext/endpoint-advertiser.raw")
	if err := os.MkdirAll(filepath.Dir(endpointAdvertiserPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(endpointAdvertiserPath, endpointAdvertiser, 0o600); err != nil {
		t.Fatal(err)
	}
	source := extensionimagetest.KatlSysext(t, "katl-kubernetes")
	sourceDigest := sha256.Sum256(source)
	if err := os.WriteFile(filepath.Join(root, "var/lib/katl/generations/gen0/sysext/kubernetes.raw"), source, 0o600); err != nil {
		t.Fatal(err)
	}
	bundledConfext := []byte("runtime bundled confext")
	bundledConfextDigest := sha256.Sum256(bundledConfext)
	bundledConfextPath := filepath.Join(root, "var/lib/katl/generations/gen0/bundled-confext/runtime.raw")
	if err := os.MkdirAll(filepath.Dir(bundledConfextPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundledConfextPath, bundledConfext, 0o600); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(root, "var/lib/katl/artifacts/kubernetes.raw")
	if err := os.MkdirAll(filepath.Dir(artifact), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifact, target, 0o600); err != nil {
		t.Fatal(err)
	}
	snapshotPath := filepath.Join(root, "var/lib/katl/etcd-snapshots/snapshot-1.db")
	if err := os.MkdirAll(filepath.Dir(snapshotPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshotPath, snapshot, 0o600); err != nil {
		t.Fatal(err)
	}
	previous := generation.GenerationSpec{
		APIVersion: generation.APIVersion, Kind: generation.SpecKind, GenerationID: "gen0", RuntimeVersion: "2026.11.6", CreatedAt: now.Add(-time.Hour),
		Root: generation.RootSelection{Slot: "root-a", PartitionUUID: "aaaaaaaa-1111-2222-3333-444444444444", RuntimeVersion: "2026.11.6", RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", RuntimeArtifactSHA256: testSHA(testBootRootImage())},
		Boot: generation.BootSelection{UKIPath: "/efi/EFI/Linux/katl.efi", LoaderEntryPath: "loader/entries/katl-gen0.conf"},
		Sysexts: []generation.ExtensionRef{
			{Name: "kubernetes", Path: "/var/lib/katl/generations/gen0/sysext/kubernetes.raw", ActivationPath: "/run/extensions/katl-kubernetes.raw", SHA256: hex.EncodeToString(sourceDigest[:]), ArtifactVersion: "v1.36.1", PayloadVersion: "v1.36.1", Architecture: "x86_64", Compatibility: generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}}},
			{Name: "endpoint-advertiser", Path: "/var/lib/katl/generations/gen0/sysext/endpoint-advertiser.raw", ActivationPath: "/run/extensions/katl-endpoint-advertiser.raw", SHA256: hex.EncodeToString(endpointAdvertiserDigest[:]), ArtifactVersion: "2026.7.0-dev.0", PayloadVersion: "2026.7.0-dev.0", Architecture: "x86_64", Compatibility: generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}}},
		},
		BundledConfexts: []generation.ExtensionRef{{Name: "runtime", Path: "/var/lib/katl/generations/gen0/bundled-confext/runtime.raw", ActivationPath: "/run/confexts/katl-runtime.raw", SHA256: hex.EncodeToString(bundledConfextDigest[:]), ArtifactVersion: "2026.7.0-dev.0", PayloadVersion: "2026.7.0-dev.0", Architecture: "x86_64", Compatibility: generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}}}},
		Confexts:        []generation.GeneratedConfext{{Name: "katl-node", Path: "/var/lib/katl/generations/gen0/confext", ActivationPath: "/run/confexts/katl-node", SHA256: confextSHA, Compatibility: generation.ConfextCompatibility{ID: "katlos", VersionID: "1", ConfextLevel: 1}}},
	}
	configuration := validVolumeStatusManifest()
	var records generation.ExtensionRecords
	for _, add := range selecting {
		records = add(root, &previous, &configuration.Node)
	}
	status, err := generation.NewGenerationStatus(previous, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, previous.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, previous, status, records); err != nil {
		t.Fatal(err)
	}
	writeTestBootDisk(t, root, previous.Root.PartitionUUID)
	writeTestBootArtifacts(t, root, previous)
	configuration.Node.Kubernetes.Kubeadm.ConfigRef = "default"
	if role != "worker" {
		configuration.Node.SystemRole = "control-plane"
	}
	if err := configapply.WriteGenerationConfiguration(root, previous.GenerationID, configapply.GenerationConfiguration{
		Manifest: configuration, Kubeadm: testNodeInput(t, withKubernetesVersion(bootstrapRuntimeKubeadmConfigs("control-plane")["default"], "v1.36.1")),
	}); err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteBootSelection(root, generation.BootSelectionRecord{APIVersion: generation.APIVersion, Kind: generation.BootSelectionKind, DefaultGenerationID: "gen0", BootedGenerationID: "gen0", Generation0FallbackID: "gen0", DefaultBootEntry: "loader/entries/katl-gen0.conf", BootedBootEntry: "loader/entries/katl-gen0.conf", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	request := &operation.KubernetesSysextUpdate{TargetPayloadVersion: "v1.36.2", TargetSysextPath: "/var/lib/katl/artifacts/kubernetes.raw", TargetSysextSHA256: targetSHA, TargetSysextSize: uint64(len(target)), CandidateGenerationID: "gen1", UpgradeRole: role, SourcePayloadVersion: "v1.36.1", SnapshotRef: "snapshot-1", SnapshotDigest: snapshotSHA, SnapshotCreatedAt: now.Format(time.RFC3339), CapturedMemberListDigest: strings.Repeat("c", 64), SnapshotStorageLocation: "/var/lib/katl/etcd-snapshots/snapshot-1.db", SnapshotOperatorIdentity: "operator-a"}
	request.ExternalWorker = external
	if external {
		request.APIServerVersion = "v1.36.1"
		for _, path := range []string{"etc/kubernetes/admin.conf", "etc/kubernetes/manifests/kube-apiserver.yaml", "etc/kubernetes/manifests/etcd.yaml"} {
			if err := os.Remove(filepath.Join(root, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if role != "worker" {
		preparedRequest := *request
		completedAt := now
		preparedEvidence := &operation.KubeadmUpgradeEvidence{TargetKubeadmAccessMode: kubeadmAccessOperationPrivate, KubeletActivationGate: kubeletGateOperationReleased, KubeletGateState: "locked", SourceKubeletPolicy: "keep-running", Etcd: testUpgradeEtcdEvidence()}
		preparedEvidence.Etcd.Snapshot = &operation.EtcdSnapshot{Path: request.SnapshotStorageLocation, SHA256: request.SnapshotDigest, Revision: 42, Hash: 123, TotalKeys: 7, CreatedAt: now.Format(time.RFC3339)}
		if _, err := store.Create(operation.OperationRecord{OperationID: "prepared-1", OperationKind: OperationKindKubeadmUpgradePrepare, Scope: "kubeadm-state", RequestDigest: strings.Repeat("a", 64), Phase: "etcd-prepared", Terminal: true, Result: operation.ResultSucceeded, CompletedAt: &completedAt, PreviousGenerationID: "gen0", KubernetesSysextUpdate: &preparedRequest, KubeadmUpgradeEvidence: preparedEvidence}, "etcd-prepared", now); err != nil {
			t.Fatal(err)
		}
		request.PreparedOperationID = "prepared-1"
	}
	record, err := store.Create(operation.OperationRecord{OperationID: "kubeadm-upgrade-1", OperationKind: OperationKindKubeadmUpgrade, Scope: "kubeadm-state", RequestDigest: strings.Repeat("f", 64), Phase: "accepted", PhasePlan: kubeadmUpgradePhasePlan(role), CompletedPhases: []string{"accepted"}, PhaseIndex: 1, CandidateGenerationID: "gen1", PreviousGenerationID: "gen0", KubernetesSysextUpdate: request, KubeadmUpgradeEvidence: &operation.KubeadmUpgradeEvidence{TargetKubeadmAccessMode: kubeadmAccessOperationPrivate, KubeletActivationGate: kubeletGateOperationReleased, KubeletGateState: "locked", SourceKubeletPolicy: "keep-running"}, ActivationMode: operation.ActivationModeLive, ActivationState: operation.ActivationStatePending, GenerationCommitState: operation.GenerationCommitCandidate, PostKubeadmHealthState: operation.PostKubeadmHealthNotRun, ResourceLocks: []string{"generation-state.lock", "kubeadm-state.lock"}}, "accepted", now)
	if err != nil {
		t.Fatal(err)
	}
	return root, store, record, now
}

func testKubeAPIServerEndpoints(addresses ...string) []byte {
	var entries []string
	for _, address := range addresses {
		entries = append(entries, `{"ip":"`+address+`"}`)
	}
	return []byte(`{"subsets":[{"addresses":[` + strings.Join(entries, ",") + `],"ports":[{"name":"https","port":6443,"protocol":"TCP"}]}]}`)
}

func assertCommandOrder(t *testing.T, commands [][]string, needles ...string) {
	t.Helper()
	index := -1
	for _, needle := range needles {
		found := -1
		for i := index + 1; i < len(commands); i++ {
			if strings.Contains(strings.Join(commands[i], " "), needle) {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("command %q not found after %d in %v", needle, index, commands)
		}
		index = found
	}
}

func testEtcdSnapshot() []byte {
	data := make([]byte, 512)
	copy(data, []byte("test snapshot database"))
	sum := sha256.Sum256(data)
	return append(data, sum[:]...)
}

func testUpgradeEtcdEvidence() *operation.EtcdUpgradeEvidence {
	before := &operation.EtcdObservation{ObservedAt: "2026-11-01T12:00:00Z", ClusterID: "cluster-1", LocalMemberID: "member-1", LeaderID: "member-2", BarrierIndex: 100, LocalImage: "registry.k8s.io/etcd:3.6.5-0", LocalContainerID: "container-1"}
	for i, name := range []string{"cp-1", "cp-2", "cp-3"} {
		before.Members = append(before.Members, operation.EtcdMemberObservation{ID: fmt.Sprintf("member-%d", i+1), Name: name, Endpoint: fmt.Sprintf("https://10.0.0.%d:2379", i+1), PeerURLs: []string{fmt.Sprintf("https://10.0.0.%d:2380", i+1)}, Healthy: true, Version: "3.6.5", ClusterVersion: "3.6.0", StorageVersion: "3.6.0", RaftTerm: 9, AppliedIndex: 100, Revision: 42})
	}
	return &operation.EtcdUpgradeEvidence{SourceImage: "registry.k8s.io/etcd:3.6.5-0", TargetImage: "registry.k8s.io/etcd:3.6.5-0", Before: before}
}

// successfulUpgradeTool answers the tool calls of a healthy control-plane
// upgrade from v1.36.1 to v1.36.2 and records each command.
func successfulUpgradeTool(commands *[][]string) ToolRunner {
	return func(_ context.Context, argv []string, _ func(int)) ToolResult {
		*commands = append(*commands, append([]string(nil), argv...))
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "/usr/bin/kubeadm version"):
			return ToolResult{Stdout: []byte("v1.36.2\n")}
		case strings.Contains(joined, "get configmap kubeadm-config"):
			return ToolResult{Stdout: []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\n")}
		case strings.Contains(joined, "get endpoints kubernetes"):
			return ToolResult{Stdout: testKubeAPIServerEndpoints("10.0.0.1", "10.0.0.2")}
		case joined == "systemctl show --property=Environment --value kubelet.service":
			return ToolResult{Stdout: []byte("KUBELET_KUBECONFIG_ARGS=--bootstrap-kubeconfig=/etc/kubernetes/bootstrap-kubelet.conf --kubeconfig=/var/lib/katl/operations/kubeadm-upgrade-1/kubelet-peer.conf\n")}
		case strings.Contains(joined, "kubelet --version"):
			return ToolResult{Stdout: []byte("Kubernetes v1.36.2\n")}
		default:
			if result, ok := readyUpgradeNodeProbe(argv); ok {
				return result
			}
			return ToolResult{}
		}
	}
}

// readyUpgradeNodeProbe answers the health observations of a Ready node.
func readyUpgradeNodeProbe(argv []string) (ToolResult, bool) {
	if slices.Contains(argv, "nodes") {
		return ToolResult{Stdout: []byte(`{"items":[]}`)}, true
	}
	return readyKubeletHealthProbe(argv)
}

// observingTool answers the Node observations of a Ready node and passes every
// other command, including service state changes, to next.
func observingTool(next ToolRunner) ToolRunner {
	return func(ctx context.Context, argv []string, started func(int)) ToolResult {
		if !slices.Contains(argv, "is-active") {
			if result, ok := readyUpgradeNodeProbe(argv); ok {
				return result
			}
		}
		return next(ctx, argv, started)
	}
}

func newUpgradeExecutor(root string, store operation.Store) *Executor {
	executor := NewExecutor(root, store, "agent-test")
	executor.inspectUpgradeEtcd = func(context.Context, operation.OperationRecord, string) (*operation.EtcdUpgradeEvidence, error) {
		return testUpgradeEtcdEvidence(), nil
	}
	executor.observeUpgradeEtcd = func(context.Context, *operation.EtcdObservation) (*operation.EtcdObservation, error) {
		return testUpgradeEtcdEvidence().Before, nil
	}

	return executor
}

func withKubernetesVersion(plan kubeadmconfig.Plan, version string) kubeadmconfig.Plan {
	plan.Config.Content = []byte(strings.Replace(string(plan.Config.Content), "kind: ClusterConfiguration\n", "kind: ClusterConfiguration\nkubernetesVersion: "+version+"\n", 1))
	return plan
}

// Rejects an upgrade that stages the candidate with the source version in its
// kubeadm input: the next apply would plan a kubeadm-config change the operator
// did not make, and refuse to stage a host change in next-boot mode with it.
func TestUpgradedGenerationPlansHostOnlyApplyWithoutKubeadmChange(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "apply")
	executor := newUpgradeExecutor(root, store)
	executor.Async = false
	executor.Now = func() time.Time { return now.Add(time.Minute) }
	executor.WaitBeforeKubeadm = func(context.Context, time.Duration) error { return nil }
	mover, _ := newBootMover(t, root, "boot-1", "gen0")
	executor.BootMover = mover
	var commands [][]string
	executor.RunTool = successfulUpgradeTool(&commands)
	executor.RunTool = mountingTool(executor.RunTool)
	if err := executor.Execute(context.Background(), record); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	base, err := configApplyBase(root, "", "gen2", func() time.Time { return now.Add(time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	// The operator's kubeadm config names the version the cluster runs now.
	change := `
apiVersion: katl.dev/v1alpha1
kind: NodeConfigurationChange
metadata:
  sourceID: operator
  desiredVersion: "2"
apply:
  mode: next-boot
spec:
  kubeadmConfigs:
    default:
      config: |
        apiVersion: kubeadm.k8s.io/v1beta4
        kind: InitConfiguration
        ---
        apiVersion: kubeadm.k8s.io/v1beta4
        kind: ClusterConfiguration
        kubernetesVersion: v1.36.2
  clusterDefaults:
    kubernetes:
      address: ` + base.CurrentManifest.Node.Kubernetes.Address + `
      kubeadm:
        configRef: default
    hostConfiguration:
      enabledUnits:
        - chronyd.service
`
	request, err := configapply.DecodeNodeConfigurationChange(strings.NewReader(change), base)
	if err != nil {
		t.Fatal(err)
	}
	result, err := configapply.PlanTrustedBundle(request)
	if err != nil {
		t.Fatalf("PlanTrustedBundle() error = %v", err)
	}

	decision := result.Plan.Decision
	if slices.Contains(decision.ChangedDomains, configapply.DomainKubeadmConfig) {
		t.Fatalf("changed domains = %v, want no %s", decision.ChangedDomains, configapply.DomainKubeadmConfig)
	}
	if decision.AcceptedMode != generation.ApplyModeNextBoot || len(decision.ChangedDomains) == 0 {
		t.Fatalf("decision = %+v, want a next-boot plan with the host change", decision)
	}
}
