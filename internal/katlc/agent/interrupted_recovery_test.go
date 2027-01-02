package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestConfigurationMutationRefusedDuringPendingBoot(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	// A boot target awaiting its first healthy boot. Pending trials are refused
	// by the trial authority; see generation.TestMutationBaseDuringTrial.
	selection.TargetBootGenerationID = "upgrade-target"
	selection.TargetBootEntry = "loader/entries/katl-upgrade-target.conf"
	selection.PendingHealthValidation = true
	selection.PendingTransactionID = "upgrade-operation"
	selection.PersistentDefaultPromotion = generation.DefaultPromotionPending
	if err := generation.WriteBootSelection(server.Root, selection); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"live", "next-boot"} {
		t.Run(mode, func(t *testing.T) {
			req := &agentapi.GenerationApplyRequest{
				ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: mode,
				Actor:                 "test",
				CandidateGenerationId: "config-" + mode, ConfigYaml: configApplyYAML(mode),
			}
			if mode == "live" {
				_, err = server.ApplyGeneration(context.Background(), req)
			} else {
				_, err = server.StageGeneration(context.Background(), req)
			}
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "the first boot of generation upgrade-target is not yet healthy") {
				t.Fatalf("pending boot apply error = %v", err)
			}
		})
	}
	ids, err := server.Store.OperationIDs()
	if err != nil || len(ids) != 0 {
		t.Fatalf("rejected configuration operations = %v, %v", ids, err)
	}
}

func TestInterruptedConfigRenderReleasesLockAndCandidate(t *testing.T) {
	server, id, candidateDir := interruptedConfigRenderFixture(t)
	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}
	before, err := server.Store.Read(id)
	if err != nil {
		t.Fatal(err)
	}
	if before.Terminal || len(before.ResourceLocks) == 0 {
		t.Fatalf("startup audit did not reproduce held lock: %+v", before)
	}

	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatalf("repeated recovery: %v", err)
	}
	if _, err := os.Stat(candidateDir); !os.IsNotExist(err) {
		t.Fatalf("partial candidate remains: %v", err)
	}
	result, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: id})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Terminal || result.Result != "failed" || result.RecoveryRequired || !strings.Contains(result.NextAction, "katlctl cluster apply") {
		t.Fatalf("recovered operation = %+v", result)
	}
	if _, err := server.StageGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "retry-after-recovery",
		Actor:                 "test",
		CandidateGenerationId: "config-retry", ConfigYaml: configApplyYAML(generation.ApplyModeNextBoot),
	}); err != nil {
		t.Fatalf("public retry remained blocked: %v", err)
	}
}

// Bootstrap writes its candidate generation before it records any mutation
// evidence, so a power cut there leaves a partial candidate behind.
func TestPowerCutDuringBootstrapPreparationDiscardsCandidate(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
	record, err := server.Store.Create(operation.OperationRecord{
		OperationID: "interrupted-bootstrap", OperationKind: "bootstrap-init", Scope: operationScope("bootstrap-init"), RequestDigest: strings.Repeat("1", 64),
		Phase: "prepare-bootstrap-runtime", ResourceLocks: resourceLocks("bootstrap-init"), CandidateGenerationID: "bootstrap-1",
		ExecutorPlan: &operation.ExecutorPlan{Phase: "kubeadm-init", MarkerID: "kubeadm-init", Argv: []string{"/usr/bin/kubeadm", "init"}},
	}, "accepted", server.Now())
	if err != nil {
		t.Fatal(err)
	}
	candidateDir, err := generation.GenerationDir(server.Root, record.CandidateGenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(candidateDir, "confext"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(candidateDir); !os.IsNotExist(err) {
		t.Fatalf("partial candidate remains: %v", err)
	}
	if _, err := server.ListGenerations(context.Background(), &agentapi.ListGenerationsRequest{}); err != nil {
		t.Fatalf("list generations: %v", err)
	}
	if _, err := server.StageGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "after-recovery",
		Actor:                 "test",
		CandidateGenerationId: "config-after", ConfigYaml: configApplyYAML(generation.ApplyModeNextBoot),
	}); err != nil {
		t.Fatalf("next configuration apply refused: %v", err)
	}
}

// A power loss can interrupt an operation of any kind after it has started
// changing the node. None may stay active: that refuses every later change.
func TestInterruptedOperationOfEveryKindReleasesTheNode(t *testing.T) {
	digest := strings.Repeat("a", 64)
	bodies := map[string]func(*operation.OperationRecord){
		"bootstrap-init":               func(*operation.OperationRecord) {},
		"bootstrap-join-control-plane": func(*operation.OperationRecord) {},
		"bootstrap-join-worker":        func(*operation.OperationRecord) {},
		"generation-apply":             func(*operation.OperationRecord) {},
		"generation-stage":             func(*operation.OperationRecord) {},
		"kubeadm-upgrade-prepare":      func(*operation.OperationRecord) {},
		"kubeadm-upgrade": func(r *operation.OperationRecord) {
			r.KubernetesSysextUpdate = &operation.KubernetesSysextUpdate{TargetPayloadVersion: "v1.34.1", TargetSysextPath: "/var/lib/katl/sysext.raw", TargetSysextSHA256: digest}
		},
		OperationKindKubeadmControlPlaneConfig: func(r *operation.OperationRecord) {
			r.KubeadmControlPlaneConfig = &operation.KubeadmControlPlaneConfig{
				Component: "control-plane", RolloutID: "rollout", NodeName: "cp-1", CoordinatorNode: "cp-1", NodeCount: 1, NodePosition: 1,
				DesiredGenerationID: "config-1", ConfigName: "control-plane", ConfigPath: kubeadmconfig.ConfigPath("control-plane"),
				DesiredConfigSHA256: digest, KubernetesPayloadVersion: "v1.34.1", KubernetesPayloadSHA256: digest,
			}
		},
		OperationKindDestructiveReset: func(r *operation.OperationRecord) {
			r.DestructiveResetRequest = &operation.DestructiveReset{InventoryNodeName: "cp-1", ResetScope: "node", DiscardClusterIdentity: true}
		},
		OperationKindHostUpgrade: func(r *operation.OperationRecord) {
			r.HostUpgradeRequest = &operation.HostUpgrade{ImageLocalRef: "image.raw", CandidateGenerationID: "host-upgrade-1"}
		},
		operationKindHostUpgradeHandoff: func(r *operation.OperationRecord) {
			r.HostUpgradeRequest = &operation.HostUpgrade{ImageLocalRef: "image.raw", CandidateGenerationID: "host-upgrade-1"}
		},
		OperationKindEtcdMemberRemove: func(r *operation.OperationRecord) {
			r.EtcdMemberRemoveRequest = &operation.EtcdMemberRemove{TargetNodeName: "cp-2", TargetMemberID: "1", ExpectedClusterID: "2", TargetPeerURL: "https://10.0.0.2:2380", ExpectedMemberCount: 3}
		},
	}
	for _, kind := range newTestServer(t).SupportedOperationKinds {
		// Capability markers take no locks, and a v2 upgrade is recorded
		// under the other host-upgrade kinds.
		if resourceLocks(kind) == nil || kind == operationKindHostUpgradeV2 {
			continue
		}
		t.Run(kind, func(t *testing.T) {
			body, ok := bodies[kind]
			if !ok {
				t.Fatalf("no interrupted record for operation kind %s", kind)
			}
			server := newTestServer(t)
			writeConfigApplyBaseState(t, server.Root)
			record := operation.OperationRecord{
				OperationID: "interrupted", OperationKind: kind, Scope: operationScope(kind),
				RequestDigest: digest, Phase: "accepted", ResourceLocks: resourceLocks(kind),
				ExternalMutationStarted: true,
			}
			body(&record)
			if _, err := server.Store.Create(record, "accepted", server.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := AuditStartup(server.Store, server.Now()); err != nil {
				t.Fatal(err)
			}

			if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
				t.Fatal(err)
			}
			if active, err := server.activeOperationIDs(); err != nil || len(active) != 0 {
				t.Fatalf("active operations after recovery = %v, %v", active, err)
			}
			recovered, err := server.Store.Read(record.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			if recovered.Result == operation.ResultSucceeded || recovered.FailureReason == "" || recovered.NextAction == "" {
				t.Fatalf("recovered operation = %+v", recovered)
			}
		})
	}
}

// A live apply has changed volumes or services by the time it can be
// interrupted; the same apply must still be accepted afterwards.
func TestInterruptedLiveApplyAcceptsTheSameApplyAgain(t *testing.T) {
	server, id, candidateDir := interruptedConfigRenderFixture(t)
	if _, err := server.Store.Update(id, "live-apply-start", "render-generation", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.ExternalMutationStarted = true
		record.ActivationState = operation.ActivationStateActivating
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}

	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(candidateDir); !os.IsNotExist(err) {
		t.Fatalf("partial candidate remains: %v", err)
	}
	record, err := server.Store.Read(id)
	if err != nil || !record.Terminal || record.Result != operation.ResultFailedNeedsRepair || !strings.Contains(record.NextAction, "katlctl cluster apply") {
		t.Fatalf("recovered apply = %+v, %v", record, err)
	}
	if _, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "retry", Actor: "test",
		CandidateGenerationId: "config-retry", ConfigYaml: configApplyYAML(generation.ApplyModeLive),
	}); err != nil {
		t.Fatalf("public retry remained blocked: %v", err)
	}
}

// A live apply is interrupted after systemd may have mounted its candidate.
func TestInterruptedLiveApplyKeepsTheLinkedCandidate(t *testing.T) {
	t.Run("candidate", func(t *testing.T) { interruptedLinkedApply(t, false) })
	// A first recovery pass stopped before it released the operation.
	t.Run("already abandoned", func(t *testing.T) { interruptedLinkedApply(t, true) })
}

const retention = "    generationRetention:\n      keepLast: 7\n"

func interruptedLinkedApply(t *testing.T, abandoned bool) {
	t.Helper()
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	link := filepath.Join(server.Root, "run/confexts/katl-node")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = cutRunner{link: link, candidate: "generation-live"}
	server.Dispatcher = executor
	apply := &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "interrupted", Actor: "test",
		CandidateGenerationId: "generation-live", ConfigYaml: configApplyLiveYAML() + retention,
	}
	runUntilPowerCut(t, func() error {
		_, err := server.ApplyGeneration(context.Background(), apply)
		return err
	})
	// The cut may also fall after promotion wrote the loader entry.
	_, _, entry, err := executor.writeCandidateLoaderEntry(context.Background(), "generation-live")
	if err != nil {
		t.Fatal(err)
	}
	if abandoned {
		if err := abandonCandidateGeneration(server.Root, "generation-live", "generation-apply-01", "interrupted", server.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatal(err)
	}

	target, err := os.Readlink(link)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(server.Root, target)); err != nil {
		t.Fatalf("mounted confext lost its directory: %v", err)
	}
	ids, err := server.Store.OperationIDs()
	if err != nil || len(ids) != 1 {
		t.Fatalf("operations = %v, %v", ids, err)
	}
	record, err := server.Store.Read(ids[0])
	if err != nil || !record.Terminal || record.GenerationCommitState != operation.GenerationCommitAbandoned || !strings.Contains(record.NextAction, "katlctl node reboot") {
		t.Fatalf("recovered apply = %+v, %v", record, err)
	}
	if _, err := os.Stat(filepath.Join(server.Root, "efi", entry)); !os.IsNotExist(err) {
		t.Fatalf("the interrupted generation is still bootable: %v", err)
	}
	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	// The installed node forwards no packets; the interrupted apply turns it on.
	previous := strings.Replace(configApplyLiveYAML(), "ip_forward = 1", "ip_forward = 0", 1)
	previous = strings.Replace(previous, `desiredVersion: "3"`, `desiredVersion: "4"`, 1)
	for name, document := range map[string]string{
		"previous configuration":  previous,
		"different configuration": previous + retention,
		// Omitted sections are inherited, so this matches the interrupted
		// generation without being the same apply.
		"subset configuration": previous[:strings.Index(previous, "    hostConfiguration:")] + retention,
	} {
		requireRefusedUntilReboot(t, server, name, document)
	}
	apply.ClientRequestId, apply.CandidateGenerationId = "retry", "generation-retry"
	// katlctl gives every apply its own desired version.
	apply.ConfigYaml = strings.Replace(apply.ConfigYaml, `desiredVersion: "3"`, `desiredVersion: "5"`, 1)
	accepted, err := server.ApplyGeneration(context.Background(), apply)
	if err != nil {
		t.Fatalf("retry refused: %v", err)
	}
	retried, err := server.Store.Read(accepted.OperationId)
	if err != nil || retried.Result != operation.ResultSucceeded {
		t.Fatalf("retry = %+v, %v", retried, err)
	}
	if target, err := os.Readlink(link); err != nil || !strings.Contains(target, "/generation-retry/") {
		t.Fatalf("link after retry = %q, %v", target, err)
	}

	// A later boot selection need not relink, so links into a committed
	// generation that is not selected refuse nothing.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/var/lib/katl/generations/generation-0/confext", link); err != nil {
		t.Fatal(err)
	}
	apply.ClientRequestId, apply.CandidateGenerationId = "again", "generation-again"
	apply.ExpectedCurrentGenerationId = "generation-retry"
	apply.ConfigYaml = strings.Replace(apply.ConfigYaml, `desiredVersion: "5"`, `desiredVersion: "6"`, 1)
	if _, err := server.ApplyGeneration(context.Background(), apply); err != nil {
		t.Fatalf("apply with a committed generation linked: %v", err)
	}
}

func requireRefusedUntilReboot(t *testing.T, server *testServer, name, document string) {
	t.Helper()
	const guidance = "katlctl node reboot node-a"
	id := "refused-" + strings.Fields(name)[0]
	planned, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: id, Actor: "test",
		ExpectedMachineId: testMachineID, ApplyMode: generation.ApplyModeLive,
		CandidateGenerationId: id, NodeName: "node-a", ExpectedInventoryNodeName: "node-a",
		ConfigYaml: document,
	})
	if err != nil || planned.Accepted || !strings.Contains(planned.FailureReason, guidance) {
		t.Fatalf("%s: plan = %+v, %v", name, planned, err)
	}
	_, err = server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: id, Actor: "test",
		CandidateGenerationId: id, ConfigYaml: document,
	})
	if err == nil || !strings.Contains(err.Error(), guidance) {
		t.Fatalf("%s: apply error = %v", name, err)
	}
}

// The interrupted apply changed the inline kubeadm config as well as a sysctl.
func TestInterruptedLiveApplyAcceptsTheSameKubeadmChangeAgain(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	writeConfigApplyManifestWithKubeadmRef(t, server.Root, "control-plane")
	writeStoredKubeadmConfig(t, server.Root, "control-plane")
	link := filepath.Join(server.Root, "run/confexts/katl-node")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = cutRunner{link: link, candidate: "generation-live"}
	server.Dispatcher = executor
	// The inline config ends the document, as it does in katlctl's rendering.
	document := configApplyLiveYAML() + strings.Join([]string{
		"    kubernetes:",
		"      kubeadm:",
		"        configRef: control-plane",
		"  kubeadmConfigs:",
		"    control-plane:",
		"      config: |",
		"        apiVersion: kubeadm.k8s.io/v1beta4",
		"        kind: InitConfiguration",
		"        ---",
		"        apiVersion: kubeadm.k8s.io/v1beta4",
		"        kind: ClusterConfiguration",
		"        kubernetesVersion: v1.35.0",
		"",
	}, "\n")
	apply := &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "interrupted", Actor: "test",
		CandidateGenerationId: "generation-live", ConfigYaml: document,
	}
	runUntilPowerCut(t, func() error {
		_, err := server.ApplyGeneration(context.Background(), apply)
		return err
	})
	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatal(err)
	}

	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	requireRefusedUntilReboot(t, server, "different kubeadm config", strings.Replace(document, "v1.35.0", "v1.35.1", 1))
	planned, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: "plan-retry", Actor: "test",
		ExpectedMachineId: testMachineID, ApplyMode: generation.ApplyModeLive,
		CandidateGenerationId: "generation-retry", NodeName: "node-a", ExpectedInventoryNodeName: "node-a",
		ConfigYaml: document,
	})
	if err != nil || !planned.Accepted {
		t.Fatalf("plan of the same apply = %+v, %v", planned, err)
	}

	apply.ClientRequestId, apply.CandidateGenerationId = "retry", "generation-retry"
	// katlctl gives every apply its own desired version.
	apply.ConfigYaml = strings.Replace(document, `desiredVersion: "3"`, `desiredVersion: "5"`, 1)
	accepted, err := server.ApplyGeneration(context.Background(), apply)
	if err != nil {
		t.Fatalf("retry refused: %v", err)
	}
	retried, err := server.Store.Read(accepted.OperationId)
	if err != nil || retried.Result != operation.ResultSucceeded {
		t.Fatalf("retry = %+v, %v", retried, err)
	}
	if target, err := os.Readlink(link); err != nil || !strings.Contains(target, "/generation-retry/") {
		t.Fatalf("link after retry = %q, %v", target, err)
	}
}

// An unfinished operation owns its candidate, so a plan answers for the
// operation instead of advising removal of the candidate.
func TestPlanOverUnfinishedOperationNamesIt(t *testing.T) {
	for _, test := range []struct {
		name      string
		recovery  error
		wantParts []string
	}{
		{
			name:      "startup recovery failed",
			recovery:  errors.New("candidate directory is immutable"),
			wantParts: []string{"startup recovery failed: candidate directory is immutable", "Next: " + unrecoveredNextAction},
		},
		{name: "not yet recovered"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer(t)
			writeConfigApplyBaseState(t, server.Root)
			executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
			executor.Async = false
			executor.ConfigApplyRunner = cutRunner{link: filepath.Join(server.Root, "run/confexts/katl-node"), candidate: "generation-live"}
			server.Dispatcher = executor
			runUntilPowerCut(t, func() error {
				_, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
					ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "interrupted", Actor: "test",
					CandidateGenerationId: "generation-live", ConfigYaml: configApplyLiveYAML(),
				})
				return err
			})
			inventory, err := server.Store.Inventory()
			if err != nil || len(inventory.Records) != 1 {
				t.Fatalf("operations = %+v, %v", inventory.Records, err)
			}
			id := inventory.Records[0].OperationID
			if test.recovery != nil {
				server.noteUnrecovered(id, test.recovery)
			}

			planned, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
				ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: "again", Actor: "test",
				ExpectedMachineId: testMachineID, ApplyMode: generation.ApplyModeLive,
				CandidateGenerationId: "generation-again", NodeName: "node-a", ExpectedInventoryNodeName: "node-a",
				ConfigYaml: configApplyLiveYAML(),
			})

			if err != nil || planned.Accepted {
				t.Fatalf("plan = %+v, %v", planned, err)
			}
			for _, want := range append(test.wantParts, "katlctl operations status "+id+" --config cluster.yaml --node ") {
				if !strings.Contains(planned.FailureReason, want) {
					t.Errorf("failure = %q, want %q", planned.FailureReason, want)
				}
			}
			if strings.Contains(planned.FailureReason, "generations remove") {
				t.Errorf("failure = %q, must not advise removing the candidate", planned.FailureReason)
			}
		})
	}
}

// A reboot activates the selected generation, which ends the unfinished apply.
func TestInterruptedLiveApplyAcceptsAnotherConfigurationAfterReboot(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	link := filepath.Join(server.Root, "run/confexts/katl-node")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = cutRunner{link: link, candidate: "generation-live"}
	server.Dispatcher = executor
	apply := &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "interrupted", Actor: "test",
		CandidateGenerationId: "generation-live", ConfigYaml: configApplyLiveYAML(),
	}
	runUntilPowerCut(t, func() error {
		_, err := server.ApplyGeneration(context.Background(), apply)
		return err
	})
	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(server.Root, "run")); err != nil {
		t.Fatal(err)
	}

	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	apply.ClientRequestId, apply.CandidateGenerationId = "after-reboot", "generation-after-reboot"
	apply.ConfigYaml = strings.Replace(configApplyNoChangesYAML(), "mode: auto", "mode: live", 1)
	accepted, err := server.ApplyGeneration(context.Background(), apply)
	if err != nil {
		t.Fatalf("apply after reboot refused: %v", err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil || record.Result != operation.ResultSucceeded {
		t.Fatalf("apply after reboot = %+v, %v", record, err)
	}
}

// cutRunner cuts the power at the first command that runs with the candidate
// linked for activation.
type cutRunner struct{ link, candidate string }

func (r cutRunner) Run(ctx context.Context, command configapply.Command) (configapply.CommandResult, error) {
	if target, err := os.Readlink(r.link); err == nil && strings.Contains(target, "/"+r.candidate+"/") {
		panic(powerCut{})
	}
	return (&fakeConfigApplyRunner{}).Run(ctx, command)
}

func TestInterruptedConfigRenderKeepsSelectedOrUnreadableCandidate(t *testing.T) {
	for _, scenario := range []string{"selected", "unreadable published record"} {
		t.Run(scenario, func(t *testing.T) {
			server, id, candidateDir := interruptedConfigRenderFixture(t)
			if scenario == "selected" {
				selection, err := generation.ReadBootSelection(server.Root)
				if err != nil {
					t.Fatal(err)
				}
				selection.TargetBootGenerationID = "config-interrupted"
				selection.TargetBootEntry = "loader/entries/katl-config-interrupted.conf"
				if err := generation.WriteBootSelection(server.Root, selection); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(candidateDir, "status.json"), []byte("invalid"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := AuditStartup(server.Store, server.Now()); err != nil {
				t.Fatal(err)
			}
			if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(candidateDir); err != nil {
				t.Fatalf("unsafe candidate was removed: %v", err)
			}
			record, err := server.Store.Read(id)
			if err != nil {
				t.Fatal(err)
			}
			staged := record.Result == operation.ResultSucceeded
			if !record.Terminal || staged != (scenario == "selected") {
				t.Fatalf("recovered operation = %+v", record)
			}
		})
	}
}

func interruptedConfigRenderFixture(t *testing.T) (*testServer, string, string) {
	t.Helper()
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
	accepted, err := server.StageGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "interrupted",
		Actor:                 "test",
		CandidateGenerationId: "config-interrupted", ConfigYaml: configApplyYAML(generation.ApplyModeNextBoot),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Store.Update(accepted.OperationId, "render-generation-start", "render-generation", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Phase = "render-generation"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	dir, err := generation.GenerationDir(server.Root, "config-interrupted")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "confext"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "confext", "partial"), []byte("incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}
	return server, accepted.OperationId, dir
}

// An uploaded sysext is staged while the record is still in acceptance, so an
// interruption there can leave the kubelet gate loaded.
func TestKubeadmUpgradeInterruptedWhileStagingRequiresRepair(t *testing.T) {
	root, store, record, now := kubeadmUpgradeFixture(t, "apply")
	mover, _ := newBootMover(t, root, "boot-1", "gen0")
	if err := store.Begin(record.OperationID); err != nil {
		t.Fatal(err)
	}

	if _, err := AuditStartup(store, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(mover, store, now.Add(time.Minute), nil); err != nil {
		t.Fatal(err)
	}

	recovered, err := store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Result != operation.ResultFailedNeedsRepair || !recovered.RecoveryRequired {
		t.Fatalf("recovered upgrade = %+v, want it to require repair", recovered)
	}
}

// A bootstrap activates its candidate live before it runs kubeadm.
func TestInterruptedBootstrapKeepsTheLiveCandidate(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "interrupted runtime")
	server.Dispatcher = executor
	executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
	executor.RunTool = func(context.Context, []string, func(int)) ToolResult { panic(powerCut{}) }
	req := submitRequest("interrupted-bootstrap")
	setSubmitRequestBundle(req, source, ref)
	runUntilPowerCut(t, func() error {
		_, err := server.SubmitOperation(context.Background(), req)
		return err
	})
	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}
	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatal(err)
	}

	ids, err := server.Store.OperationIDs()
	if err != nil || len(ids) != 1 {
		t.Fatalf("operations = %v, %v", ids, err)
	}
	record, err := server.Store.Read(ids[0])
	if err != nil || !record.Terminal {
		t.Fatalf("recovered bootstrap = %+v, %v", record, err)
	}
	_, candidate, err := generation.ReadGeneration(server.Root, record.CandidateGenerationID)
	if err != nil || candidate.CommitState != generation.CommitStateAbandoned {
		t.Fatalf("live candidate = %+v, %v; want its records kept as abandoned", candidate, err)
	}
	if err := server.BootMover.ValidateMutationBase(""); err != nil {
		t.Fatalf("the next change is refused: %v", err)
	}
	// The candidate is still linked, but no configuration apply left it, so
	// config apply is not restricted.
	base, err := server.configApplyBase("node-a", "next")
	if err != nil || base.Unfinished != nil {
		t.Fatalf("config apply base = %+v, %v; want no unfinished apply", base.Unfinished, err)
	}
}
