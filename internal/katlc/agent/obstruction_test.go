package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/managementidentity"
	"github.com/katl-dev/katl/internal/nodeidentity"
)

const (
	obstructedOperationID = "kubeadm-control-plane-config-20260930T221748Z-e493620dfa73"
	obstructionFork       = "00000000000000000007.boot-reconcile-stale-ambiguous.json"
)

// installForkedJournal writes the sanitized shipped journal and the entry that
// a failed boot reconciliation left beside sequence 7. It returns the files as
// found, to prove nothing changes them.
func installForkedJournal(t *testing.T, store operation.Store) map[string]string {
	t.Helper()
	fixtures := filepath.Join("..", "..", "installer", "operation", "testdata")
	journal := filepath.Join(store.Root, obstructedOperationID, "journal")
	if err := os.MkdirAll(journal, 0o755); err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	entries, err := os.ReadDir(filepath.Join(fixtures, "september", "journal"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		sources[entry.Name()] = filepath.Join(fixtures, "september", "journal", entry.Name())
	}
	sources[obstructionFork] = filepath.Join(fixtures, "september-fork", obstructionFork)
	before := map[string]string{}
	for name, source := range sources {
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(journal, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		before[name] = string(data)
	}
	return before
}

func readForkedJournal(t *testing.T, store operation.Store) map[string]string {
	t.Helper()
	dir := filepath.Join(store.Root, obstructedOperationID)
	after := map[string]string{}
	entries, err := os.ReadDir(filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, "journal", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		after[entry.Name()] = string(data)
	}
	if _, err := os.Stat(filepath.Join(dir, "record.json")); err == nil {
		after["record.json"] = "present"
	}
	return after
}

func createFinishedOperation(t *testing.T, store operation.Store, id string) {
	t.Helper()
	now := time.Now().UTC()
	_, err := store.Create(operation.OperationRecord{
		OperationID: id, OperationKind: "bootstrap-join-worker", Scope: "node", RequestDigest: "digest",
		Terminal: true, Result: operation.ResultSucceeded, CompletedAt: &now,
	}, "created", now)
	if err != nil {
		t.Fatal(err)
	}
}

// A plausible wrong implementation fails startup, or repairs the journal by
// appending to it; both are visible here.
func TestAuditStartupSkipsObstructedOperationWithoutWriting(t *testing.T) {
	server := newTestServer(t)
	before := installForkedJournal(t, server.Store)
	createFinishedOperation(t, server.Store, "healthy-operation")

	report, err := AuditStartup(server.Store, server.Now())
	if err != nil {
		t.Fatalf("AuditStartup() = %v, want startup to continue", err)
	}
	if len(report.Obstructed) != 1 || report.Obstructed[0].OperationID != obstructedOperationID || report.Obstructed[0].VerifiedSeq != 6 {
		t.Fatalf("obstructed = %+v, want %s verified through 6", report.Obstructed, obstructedOperationID)
	}
	if len(report.Operations) != 1 || report.Operations[0].OperationID != "healthy-operation" {
		t.Fatalf("reconciled = %+v, want only the healthy operation", report.Operations)
	}
	if after := readForkedJournal(t, server.Store); !reflect.DeepEqual(before, after) {
		t.Fatalf("startup changed the obstructed journal: %v -> %v", before, after)
	}
}

func TestStartupRecoveryReadsPastObstructedOperation(t *testing.T) {
	server := newTestServer(t)
	installForkedJournal(t, server.Store)
	createFinishedOperation(t, server.Store, "healthy-operation")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-start")

	if _, err := executor.recoverLivePromotions(t.Context(), "boot-1"); err != nil {
		t.Fatalf("recoverLivePromotions() = %v", err)
	}
	if err := recoverInterruptedConfigApplies(server.BootMover, server.Root, server.Store, server.Now()); err != nil {
		t.Fatalf("recoverInterruptedConfigApplies() = %v", err)
	}
	if err := failAcceptedButNotStarted(server.Store, server.Now()); err != nil {
		t.Fatalf("failAcceptedButNotStarted() = %v", err)
	}
}

func TestObstructedOperationIsAPerOperationError(t *testing.T) {
	server := newTestServer(t)
	installForkedJournal(t, server.Store)
	createFinishedOperation(t, server.Store, "healthy-operation")

	_, err := server.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: obstructedOperationID})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("GetOperation(obstructed) code = %v (%v), want FailedPrecondition", status.Code(err), err)
	}
	for _, want := range []string{obstructedOperationID, "verified through sequence 6", obstructionFork, journalRepairNextStep} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("GetOperation(obstructed) = %v, want %q", err, want)
		}
	}
	_, err = server.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: "missing-operation"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("GetOperation(missing) code = %v, want NotFound", status.Code(err))
	}
	if healthy, err := server.GetOperation(t.Context(), &agentapi.GetOperationRequest{OperationId: "healthy-operation"}); err != nil || !healthy.Terminal {
		t.Fatalf("GetOperation(healthy) = %v, %v", healthy, err)
	}

	list, err := server.ListOperations(t.Context(), &agentapi.ListOperationsRequest{})
	if err != nil {
		t.Fatalf("ListOperations() = %v", err)
	}
	listed := map[string]*agentapi.OperationStatus{}
	for _, entry := range list.Operations {
		listed[entry.OperationId] = entry
	}
	marker := listed[obstructedOperationID]
	if marker == nil || marker.Result != resultJournalObstructed || !marker.RecoveryRequired || !strings.Contains(marker.FailureReason, obstructionFork) || marker.NextAction != journalRepairNextStep {
		t.Fatalf("obstructed entry = %+v, want a marker with the journal error and next step", marker)
	}
	// The kind comes from the first journal event, which is readable; without
	// one the entry says so instead of leaving the column empty.
	if marker.OperationKind != "kubeadm-control-plane-config" {
		t.Errorf("obstructed entry kind = %q, want the kind recorded by the first journal event", marker.OperationKind)
	}
	if listed["healthy-operation"] == nil {
		t.Fatalf("ListOperations() = %v, want the healthy operation too", list.Operations)
	}

	if _, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{}); err != nil {
		t.Fatalf("GetNodeStatus() = %v", err)
	}
}

// Rollback and reboot must stay possible: they must not wait for an operation
// that cannot be read.
func TestObstructedOperationDoesNotBlockRecoveryActions(t *testing.T) {
	server := newTestServer(t)
	installForkedJournal(t, server.Store)

	active, err := server.activeOperationIDs()
	if err != nil || len(active) != 0 {
		t.Fatalf("activeOperationIDs() = %v, %v, want none", active, err)
	}
	if err := server.validateEtcdGeneration("generation-0"); err != nil {
		t.Fatalf("validateEtcdGeneration() = %v", err)
	}
}

func TestUpgradeRefusesWhileAnOperationIsObstructed(t *testing.T) {
	server := newTestServer(t)
	installForkedJournal(t, server.Store)
	content := []byte("upgrade image")
	digest := sha256.Sum256(content)
	stream := newHostUpgradeArtifactServerStream(&agentapi.StageHostUpgradeArtifactRequest{
		ApiVersion: APIVersion, Kind: StageHostUpgradeArtifactRequestKind,
		Actor: "katlctl node upgrade", ExpectedMachineId: testMachineID,
		Sha256: hex.EncodeToString(digest[:]), SizeBytes: uint64(len(content)), Chunk: content,
	})

	err := server.StageHostUpgradeArtifact(stream)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("StageHostUpgradeArtifact() code = %v (%v), want FailedPrecondition", status.Code(err), err)
	}
	for _, want := range []string{obstructedOperationID, "unreadable", "katlc operations repair-journal --plan", "installer media of a fixed KatlOS release", "docs/operations/recover-operation-journal.md"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("StageHostUpgradeArtifact() = %v, want %q", err, want)
		}
	}
	directory := filepath.Join(server.Root, "var/lib/katl/artifacts", filepath.FromSlash(hostUpgradeUploadDirectory))
	if entries, readErr := os.ReadDir(directory); readErr == nil && len(entries) != 0 {
		t.Fatalf("refused upgrade wrote files: %v", entries)
	}
}

func TestSubmitRefusesWhileAnOperationIsObstructed(t *testing.T) {
	server := newTestServer(t)
	installForkedJournal(t, server.Store)
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })

	_, err := server.SubmitOperation(t.Context(), submitRequest("client-request"))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), obstructedOperationID) || !strings.Contains(err.Error(), journalRepairNextStep) {
		t.Fatalf("SubmitOperation() = %v, want a refusal naming the operation and the repair step", err)
	}
}

// The agent must listen with an obstructed journal on disk, which is what keeps
// katlctl able to reach the node.
func TestServeListensWithObstructedOperation(t *testing.T) {
	root := t.TempDir()
	identity, err := managementidentity.Generate(managementidentity.GenerateOptions{ClusterName: "test", Now: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := managementidentity.EnsureNode(&identity, "node-a", time.Now().UTC(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeidentity.WriteManagementIdentity(root, "node-a", managementidentity.NodeCredentials{
		CACertificate: node.CACertificate, ServerCertificate: node.ServerCertificate, ServerPrivateKey: node.ServerPrivateKey,
	}); err != nil {
		t.Fatal(err)
	}
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	before := installForkedJournal(t, store)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bound := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, ServeConfig{Root: root, Listen: "tcp://127.0.0.1:0", Dispatcher: &shutdownTestDispatcher{called: make(chan struct{})}}, func(address net.Addr) error {
			bound <- address.String()
			return nil
		})
	}()
	select {
	case address := <-bound:
		conn, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			t.Fatalf("agent refused connections: %v", err)
		}
		conn.Close()
	case err := <-done:
		t.Fatalf("serve() = %v, want it to listen", err)
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not start listening")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("serve() = %v, want context cancellation", err)
	}
	if after := readForkedJournal(t, store); !reflect.DeepEqual(before, after) {
		t.Fatalf("startup changed the obstructed journal: %v -> %v", before, after)
	}
}

func TestObstructedOperationWithoutReadableFirstEventListsUnknownKind(t *testing.T) {
	status := obstructedOperationStatus(&operation.JournalError{OperationID: "op-1", Cause: errors.New("unreadable")})
	if status.OperationKind != unknownOperationKind {
		t.Fatalf("kind = %q, want %q", status.OperationKind, unknownOperationKind)
	}
}

// A refusal here lets katlctl stop before it uploads an image; a preflight that
// passes while an operation is obstructed would upload first and refuse after.
func TestPreflightHostUpgradeRefusesWhileAnOperationIsObstructed(t *testing.T) {
	server := newTestServer(t)
	if _, err := server.PreflightHostUpgrade(t.Context(), &agentapi.PreflightHostUpgradeRequest{}); err != nil {
		t.Fatalf("PreflightHostUpgrade() = %v, want it to pass without an obstruction", err)
	}
	installForkedJournal(t, server.Store)

	_, err := server.PreflightHostUpgrade(t.Context(), &agentapi.PreflightHostUpgradeRequest{})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), obstructedOperationID) || !strings.Contains(err.Error(), journalRepairNextStep) {
		t.Fatalf("PreflightHostUpgrade() = %v, want a refusal naming the operation and the repair step", err)
	}
}

// selectableOldGeneration returns a node with a committed older generation
// and the request that selects it.
func selectableOldGeneration(t *testing.T) (*testServer, *agentapi.GenerationMutationRequest) {
	t.Helper()
	server, _ := knownGoodNode(t, healthSucceeded)
	spec, _, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.GenerationID = "old"
	spec.Confexts = nil
	spec.Boot.LoaderEntryPath = "loader/entries/katl-old.conf"
	state, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(server.Root, spec, state, nil); err != nil {
		t.Fatal(err)
	}
	writeTestBootArtifacts(t, server.Root, spec)
	return server, &agentapi.GenerationMutationRequest{
		GenerationId: "old", ExpectedEnrollmentId: testEnrollmentID, ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0",
	}
}

// Rollback and reboot keep working with an obstructed journal, so the warning
// is the operator's only notice of the risk.
func TestSelectGenerationWarnsOfObstructedOperation(t *testing.T) {
	server, request := selectableOldGeneration(t)

	clean, err := server.SelectGeneration(t.Context(), request)
	if err != nil || len(clean.Warnings) != 0 {
		t.Fatalf("SelectGeneration() = %v, %v, want no warning without an obstruction", clean, err)
	}
	installForkedJournal(t, server.Store)
	obstructed, err := server.SelectGeneration(t.Context(), request)
	if err != nil {
		t.Fatalf("SelectGeneration() with an obstructed operation = %v, want it to work", err)
	}
	assertObstructionWarning(t, obstructed.Warnings)
}

func TestRebootWarnsOfObstructedOperation(t *testing.T) {
	server := failedOneShotBoot(t)
	server.RunReboot = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
	installForkedJournal(t, server.Store)

	accepted, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
		ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test", TargetGenerationId: "generation-0",
	})
	if err != nil || !accepted.GetScheduled() {
		t.Fatalf("Reboot() = %v, %v, want it scheduled", accepted, err)
	}
	assertObstructionWarning(t, accepted.Warnings)
}

func assertObstructionWarning(t *testing.T, warnings []string) {
	t.Helper()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %q, want one for the obstructed operation", warnings)
	}
	for _, want := range []string{obstructedOperationID, "older KatlOS release's agent may not start", journalRepairNextStep} {
		if !strings.Contains(warnings[0], want) {
			t.Errorf("warning = %q, want %q", warnings[0], want)
		}
	}
}

func TestStartupLogsEachObstructedOperationOnce(t *testing.T) {
	server := newTestServer(t)
	installForkedJournal(t, server.Store)
	loggedObstructions.Clear()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := readableOperations(server.Store); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(output.String(), "skipping operation "+obstructedOperationID); got != 1 {
		t.Fatalf("logged %d times, want once per start:\n%s", got, &output)
	}
}

// Rollback to older Kubernetes tooling needs proof that no upgrade migrated
// etcd data. A wrong implementation that ignores obstructed entries treats an
// unreadable kubeadm-upgrade journal as no upgrade; one that refuses every
// obstruction breaks the rollback that the control-plane-config fork must keep.
func TestSelectGenerationRefusesObstructedKubeadmUpgrade(t *testing.T) {
	for _, tt := range []struct {
		name          string
		kind          string
		firstReadable bool
	}{
		{name: "kubeadm upgrade", kind: OperationKindKubeadmUpgrade, firstReadable: true},
		{name: "unknown kind", firstReadable: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, request := selectableOldGeneration(t)
			journal := filepath.Join(server.Store.Root, "obstructed-op", "journal")
			if err := os.MkdirAll(journal, 0o755); err != nil {
				t.Fatal(err)
			}
			if tt.firstReadable {
				now := time.Now().UTC()
				if _, err := server.Store.Create(operation.OperationRecord{OperationID: "obstructed-op", OperationKind: tt.kind, Scope: "kubeadm-state", RequestDigest: strings.Repeat("b", 64), Phase: "etcd-rejoin", Terminal: true, Result: operation.ResultFailedNeedsRepair, CompletedAt: &now, RecoveryRequired: true, ExternalMutationStarted: true,
					KubernetesSysextUpdate: &operation.KubernetesSysextUpdate{SourcePayloadVersion: "v1.36.1", TargetPayloadVersion: "v1.36.2", TargetSysextPath: "/var/lib/katl/artifacts/target.raw", TargetSysextSHA256: strings.Repeat("c", 64), CandidateGenerationID: "new-kubernetes", UpgradeRole: "apply"},
					KubeadmUpgradeEvidence: &operation.KubeadmUpgradeEvidence{TargetKubeadmAccessMode: kubeadmAccessOperationPrivate, KubeletActivationGate: kubeletGateOperationReleased, KubeletGateState: "locked", SourceKubeletPolicy: "keep-running"},
				}, "created", now); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(journal, "00000000000000000002.json"), []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}

			_, err := server.SelectGeneration(t.Context(), request)
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "obstructed-op") || !strings.Contains(err.Error(), journalRepairNextStep) {
				t.Fatalf("SelectGeneration() = %v, want a refusal naming the operation and the repair step", err)
			}
		})
	}
}

func TestWithRepairStepNamesTheStepOnlyForObstructions(t *testing.T) {
	obstruction := &operation.JournalError{OperationID: "op-1", Cause: errors.New("gap")}
	if err := WithRepairStep(obstruction); !strings.Contains(err.Error(), "op-1") || !strings.Contains(err.Error(), journalRepairNextStep) || !errors.Is(err, obstruction) {
		t.Fatalf("WithRepairStep(obstruction) = %v", err)
	}
	plain := errors.New("disk full")
	if err := WithRepairStep(plain); err != plain {
		t.Fatalf("WithRepairStep(plain) = %v, want it unchanged", err)
	}
}
