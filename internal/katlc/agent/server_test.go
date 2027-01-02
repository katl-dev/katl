package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer"
	"github.com/katl-dev/katl/internal/installer/apivip"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/kubernetesidentity"
	"github.com/katl-dev/katl/internal/targetfacts"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type dispatchFunc func(context.Context, operation.OperationRecord) error

func (f dispatchFunc) Dispatch(ctx context.Context, record operation.OperationRecord) error {
	return f(ctx, record)
}

func TestOperationStatusIncludesConfigApplyActions(t *testing.T) {
	server := newTestServer(t)
	status, err := generation.NewConfigApplyStatus(generation.ConfigApplyStatusRequest{
		GenerationID:       "generation-1",
		PreviousGeneration: "generation-0",
		RequestedApplyMode: generation.ApplyModeAuto,
		AcceptedApplyMode:  generation.ApplyModeNextBoot,
		ChangedDomains:     []string{configapply.DomainHostConfiguration},
		UpdatedAt:          time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	status.Phase = generation.ConfigApplyPhaseActive
	status.DomainActions = []generation.ConfigApplyDomainAction{{
		Domain: configapply.DomainHostConfiguration,
		Action: "apply",
		Status: generation.ConfigApplyActionPassed,
		Effects: []generation.ConfigApplyEffect{{
			Action: "reload",
			Target: "udev rules",
			Status: generation.ConfigApplyActionPassed,
		}},
	}}
	statusPath, err := generation.ConfigApplyStatusPath(server.Root, status.GenerationID)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteConfigApplyStatus(statusPath, status); err != nil {
		t.Fatal(err)
	}

	got := server.operationStatus(operation.OperationRecord{
		CandidateGenerationID: status.GenerationID,
		ConfigApplyPhase:      generation.ConfigApplyPhaseNextBoot,
		ActivationState:       operation.ActivationStatePending,
		BootHealthPending:     true,
		NextAction:            "reboot into committed config apply generation for boot health validation",
	}, false)
	if got.GetConfigApply().GetPhase() != generation.ConfigApplyPhaseActive ||
		len(got.GetConfigApply().GetDomainActions()) != 1 ||
		len(got.GetConfigApply().GetDomainActions()[0].GetEffects()) != 1 {
		t.Fatalf("operation status config apply = %+v", got.GetConfigApply())
	}
	if got.GetConfigApplyPhase() != generation.ConfigApplyPhaseActive ||
		got.GetActivationState() != operation.ActivationStateActiveLive ||
		got.GetBootHealthPending() ||
		!strings.Contains(got.GetNextAction(), "active generation") {
		t.Fatalf("operation status boot completion = %+v", got)
	}
}

func TestEveryMutatingRPCRejectsWrongEnrollmentBeforeAcceptance(t *testing.T) {
	server := newTestServer(t)
	wrong := "ffeeddccbbaa99887766554433221100"
	assertRejected := func(name string, err error) {
		t.Helper()
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "expectedEnrollmentID does not match") {
			t.Fatalf("%s error = %v, want enrollment FailedPrecondition", name, err)
		}
	}
	baseSubmit := func() *agentapi.SubmitOperationRequest {
		request := submitRequest("wrong-enrollment")
		request.ExpectedEnrollmentId = wrong
		request.ExpectedCurrentGenerationId = "generation-0"
		return request
	}
	_, err := server.Server.SubmitOperation(context.Background(), baseSubmit())
	assertRejected("SubmitOperation", err)
	_, err = server.Server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{ApiVersion: APIVersion, Kind: "ValidateConfigRequest", Actor: "test", ExpectedEnrollmentId: wrong, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0"})
	assertRejected("ValidateConfig", err)
	apply := &agentapi.GenerationApplyRequest{ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "wrong-enrollment", Actor: "test", ExpectedEnrollmentId: wrong, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0"}
	_, err = server.Server.ApplyGeneration(context.Background(), apply)
	assertRejected("ApplyGeneration", err)
	_, err = server.Server.StageGeneration(context.Background(), apply)
	assertRejected("StageGeneration", err)
	_, err = server.Server.Reboot(context.Background(), &agentapi.RebootRequest{ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test", ExpectedEnrollmentId: wrong, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0"})
	assertRejected("Reboot", err)
	_, err = server.Server.Shutdown(context.Background(), &agentapi.ShutdownRequest{ApiVersion: APIVersion, Kind: ShutdownRequestKind, Actor: "test", ExpectedEnrollmentId: wrong, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0"})
	assertRejected("Shutdown", err)
	_, err = server.Server.CreateWorkerJoinMaterial(context.Background(), &agentapi.CreateWorkerJoinMaterialRequest{ApiVersion: APIVersion, Kind: WorkerJoinMaterialRequestKind, Actor: "test", ExpectedEnrollmentId: wrong, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0"})
	assertRejected("CreateWorkerJoinMaterial", err)
	stream := newHostUpgradeArtifactServerStream(&agentapi.StageHostUpgradeArtifactRequest{ApiVersion: APIVersion, Kind: StageHostUpgradeArtifactRequestKind, Actor: "test", ExpectedEnrollmentId: wrong, ExpectedInventoryNodeName: testInventoryNodeName, ExpectedMachineId: testMachineID, ExpectedCurrentGenerationId: "generation-0"})
	assertRejected("StageHostUpgradeArtifact", server.Server.StageHostUpgradeArtifact(stream))
	if server.Dispatcher != nil {
		t.Fatal("wrong enrollment configured a dispatcher")
	}
}

func TestMutatingRequestRequiresCompleteTargetPreconditions(t *testing.T) {
	server := newTestServer(t)
	base := submitRequest("complete-target-preconditions")
	base.ExpectedEnrollmentId = testEnrollmentID
	base.ExpectedInventoryNodeName = testInventoryNodeName
	base.ExpectedMachineId = testMachineID
	base.ExpectedCurrentGenerationId = "generation-0"
	for _, test := range []struct {
		name  string
		field string
		clear func(*agentapi.SubmitOperationRequest)
	}{
		{name: "enrollment", field: "expectedEnrollmentID", clear: func(request *agentapi.SubmitOperationRequest) { request.ExpectedEnrollmentId = "" }},
		{name: "inventory node", field: "expectedInventoryNodeName", clear: func(request *agentapi.SubmitOperationRequest) { request.ExpectedInventoryNodeName = "" }},
		{name: "machine", field: "expectedMachineID", clear: func(request *agentapi.SubmitOperationRequest) { request.ExpectedMachineId = "" }},
		{name: "generation", field: "expectedCurrentGenerationID", clear: func(request *agentapi.SubmitOperationRequest) { request.ExpectedCurrentGenerationId = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := proto.Clone(base).(*agentapi.SubmitOperationRequest)
			test.clear(request)
			_, err := server.Server.SubmitOperation(context.Background(), request)
			if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), test.field+" is required") {
				t.Fatalf("SubmitOperation error = %v, want required %s", err, test.field)
			}
		})
	}
}

func TestAgentRejectsRequestedInventoryNodeDifferentFromEnrollment(t *testing.T) {
	server := newTestServer(t)
	writeBootSelection(t, server.Root, "generation-0")
	request := submitRequest("wrong-node-name")
	request.ExpectedInventoryNodeName = testInventoryNodeName
	request.ExpectedCurrentGenerationId = "generation-0"
	request.Bootstrap.InventoryNodeName = "node-b"
	_, err := server.Server.SubmitOperation(context.Background(), request)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `requested inventory node "node-b"`) {
		t.Fatalf("SubmitOperation error = %v, want enrolled node-name refusal", err)
	}
}

func TestStageHostUpgradeArtifactCommitsVerifiedContent(t *testing.T) {
	server := newTestServer(t)
	content := append(bytes.Repeat([]byte{'a'}, 1<<20), bytes.Repeat([]byte{'b'}, 31)...)
	digestBytes := sha256.Sum256(content)
	digest := hex.EncodeToString(digestBytes[:])
	stream := newHostUpgradeArtifactServerStream(
		&agentapi.StageHostUpgradeArtifactRequest{
			ApiVersion:        APIVersion,
			Kind:              StageHostUpgradeArtifactRequestKind,
			Actor:             "katlctl node upgrade",
			ExpectedMachineId: "0123456789abcdef0123456789abcdef",
			Sha256:            digest,
			SizeBytes:         uint64(len(content)),
			Chunk:             content[:1<<20],
		},
		&agentapi.StageHostUpgradeArtifactRequest{Chunk: content[1<<20:]},
	)
	if err := server.StageHostUpgradeArtifact(stream); err != nil {
		t.Fatal(err)
	}
	wantRef := hostUpgradeUploadDirectory + "/" + digest + ".squashfs"
	if stream.response.GetLocalRef() != wantRef || stream.response.GetSha256() != digest || stream.response.GetSizeBytes() != uint64(len(content)) {
		t.Fatalf("staged response = %#v", stream.response)
	}
	path := filepath.Join(server.Root, "var/lib/katl/artifacts", filepath.FromSlash(wantRef))
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, content) {
		t.Fatal("staged content differs")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("staged mode = %o, want 600", info.Mode().Perm())
	}
}

func TestStageHostUpgradeArtifactRejectsLowStorageBeforeWriting(t *testing.T) {
	server := newTestServer(t)
	content := []byte("upgrade image")
	digest := sha256.Sum256(content)
	server.AvailableStorage = func(string) (uint64, error) {
		return hostUpgradeStorageReserve + uint64(len(content)) - 1, nil
	}
	stream := newHostUpgradeArtifactServerStream(&agentapi.StageHostUpgradeArtifactRequest{
		ApiVersion: APIVersion, Kind: StageHostUpgradeArtifactRequestKind,
		Actor: "katlctl node upgrade", ExpectedMachineId: testMachineID,
		Sha256: hex.EncodeToString(digest[:]), SizeBytes: uint64(len(content)), Chunk: content,
	})

	err := server.StageHostUpgradeArtifact(stream)
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "reserved for the running node") {
		t.Fatalf("StageHostUpgradeArtifact() error = %v, want storage headroom refusal", err)
	}
	directory := filepath.Join(server.Root, "var/lib/katl/artifacts", filepath.FromSlash(hostUpgradeUploadDirectory))
	if entries, readErr := os.ReadDir(directory); readErr == nil && len(entries) != 0 {
		t.Fatalf("low-space refusal wrote files: %v", entries)
	} else if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
}

func TestStageHostUpgradeArtifactAcceptsKubernetesPayload(t *testing.T) {
	server := newTestServer(t)
	content := []byte("local Kubernetes sysext")
	digestBytes := sha256.Sum256(content)
	digest := hex.EncodeToString(digestBytes[:])
	stream := newHostUpgradeArtifactServerStream(&agentapi.StageHostUpgradeArtifactRequest{
		ApiVersion:        APIVersion,
		Kind:              StageKubernetesUpgradeArtifactRequestKind,
		Actor:             "katlctl kubernetes upgrade",
		ExpectedMachineId: "0123456789abcdef0123456789abcdef",
		Sha256:            digest,
		SizeBytes:         uint64(len(content)),
		Chunk:             content,
	})
	if err := server.StageHostUpgradeArtifact(stream); err != nil {
		t.Fatal(err)
	}
	wantRef := kubernetesUpgradeUploadDirectory + "/" + digest + ".raw"
	if stream.response.GetLocalRef() != wantRef || stream.response.GetSha256() != digest || stream.response.GetSizeBytes() != uint64(len(content)) {
		t.Fatalf("staged response = %#v", stream.response)
	}
	path := filepath.Join(server.Root, "var/lib/katl/artifacts", filepath.FromSlash(wantRef))
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, content) {
		t.Fatal("staged Kubernetes content differs")
	}
}

func TestStageHostUpgradeArtifactRejectsMismatchAndCleansPartialFile(t *testing.T) {
	server := newTestServer(t)
	content := []byte("not the declared artifact")
	stream := newHostUpgradeArtifactServerStream(&agentapi.StageHostUpgradeArtifactRequest{
		ApiVersion:        APIVersion,
		Kind:              StageHostUpgradeArtifactRequestKind,
		Actor:             "katlctl node upgrade",
		ExpectedMachineId: "0123456789abcdef0123456789abcdef",
		Sha256:            strings.Repeat("a", 64),
		SizeBytes:         uint64(len(content)),
		Chunk:             content,
	})
	err := server.StageHostUpgradeArtifact(stream)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "does not match declared identity") {
		t.Fatalf("StageHostUpgradeArtifact() error = %v", err)
	}
	directory := filepath.Join(server.Root, "var/lib/katl/artifacts", filepath.FromSlash(hostUpgradeUploadDirectory))
	entries, readErr := os.ReadDir(directory)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("staging directory contains partial files: %v", entries)
	}
}

func TestStageHostUpgradeArtifactRejectsMetadataAfterFirstChunk(t *testing.T) {
	server := newTestServer(t)
	content := []byte("artifact")
	digestBytes := sha256.Sum256(content)
	stream := newHostUpgradeArtifactServerStream(
		&agentapi.StageHostUpgradeArtifactRequest{
			ApiVersion:        APIVersion,
			Kind:              StageHostUpgradeArtifactRequestKind,
			Actor:             "katlctl node upgrade",
			ExpectedMachineId: "0123456789abcdef0123456789abcdef",
			Sha256:            hex.EncodeToString(digestBytes[:]),
			SizeBytes:         uint64(len(content)),
			Chunk:             content[:4],
		},
		&agentapi.StageHostUpgradeArtifactRequest{Actor: "repeated", Chunk: content[4:]},
	)
	err := server.StageHostUpgradeArtifact(stream)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "only allowed in the first chunk") {
		t.Fatalf("StageHostUpgradeArtifact() error = %v", err)
	}
}

func TestSubmitOperationCreatesRecord(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})

	accepted, err := server.SubmitOperation(context.Background(), submitRequest("req-create"))
	if err != nil {
		t.Fatal(err)
	}
	if accepted.OperationId == "" || accepted.RequestDigest == "" {
		t.Fatalf("accepted response missing identity: %+v", accepted)
	}
	if accepted.InitialStatus.Phase != "accepted" || accepted.InitialStatus.Terminal {
		t.Fatalf("initial status = %+v, want active accepted", accepted.InitialStatus)
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatcher calls = %d, want 1", dispatched.Load())
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.ClientRequestID != "req-create" || record.Actor != "test-actor" {
		t.Fatalf("record request metadata = %+v", record)
	}
	if record.BootstrapRequest == nil || record.BootstrapRequest.InventoryNodeName != "node-a" || record.BootstrapRequest.SystemRole != "control-plane" {
		t.Fatalf("bootstrap request = %+v", record.BootstrapRequest)
	}
	if record.CandidateGenerationID == "" || record.ActivationState != operation.ActivationStatePending || record.GenerationCommitState != operation.GenerationCommitCandidate || record.PostKubeadmHealthState != operation.PostKubeadmHealthNotRun || record.BootHealthPending {
		t.Fatalf("lifecycle status = candidate %q activation %q commit %q health %q pending %v", record.CandidateGenerationID, record.ActivationState, record.GenerationCommitState, record.PostKubeadmHealthState, record.BootHealthPending)
	}
	if len(record.ResourceLocks) != 2 {
		t.Fatalf("resource locks = %v, want bootstrap locks", record.ResourceLocks)
	}
}

func TestSubmitOperationStagesKubernetesIdentityOutsideRecord(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
	bundle, err := kubernetesidentity.Generate(kubernetesidentity.GenerateOptions{ClusterName: "homelab", Now: server.clock()})
	if err != nil {
		t.Fatal(err)
	}
	data, err := kubernetesidentity.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	info, err := kubernetesidentity.Validate(bundle, server.clock())
	if err != nil {
		t.Fatal(err)
	}
	request := submitRequest("req-identity")
	request.Bootstrap.KubernetesIdentity = data
	request.Bootstrap.KubernetesIdentityFingerprint = info.Fingerprint
	accepted, err := server.SubmitOperation(context.Background(), request)
	if err != nil {
		t.Fatalf("SubmitOperation() error = %v", err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.BootstrapRequest.KubernetesIdentityCluster != "homelab" || record.BootstrapRequest.KubernetesIdentityFingerprint != info.Fingerprint || record.BootstrapRequest.KubernetesIdentityDigest != kubernetesidentity.Digest(data) {
		t.Fatalf("identity metadata = %#v", record.BootstrapRequest)
	}
	staged, err := os.ReadFile(kubernetesIdentityStagingPath(server.Store.Root, accepted.OperationId))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(staged, data) {
		t.Fatal("staged identity differs from submitted identity")
	}
	recordData, err := os.ReadFile(filepath.Join(server.Store.Root, accepted.OperationId, "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(recordData, []byte("PRIVATE KEY")) || bytes.Contains(recordData, data) {
		t.Fatal("operation record contains Kubernetes private identity material")
	}
}

func TestSubmitOperationRejectsKubernetesIdentityFingerprintMismatch(t *testing.T) {
	server := newTestServer(t)
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
	bundle, err := kubernetesidentity.Generate(kubernetesidentity.GenerateOptions{ClusterName: "homelab", Now: server.clock()})
	if err != nil {
		t.Fatal(err)
	}
	data, err := kubernetesidentity.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	request := submitRequest("req-bad-identity")
	request.Bootstrap.KubernetesIdentity = data
	request.Bootstrap.KubernetesIdentityFingerprint = "sha256:" + strings.Repeat("0", 64)
	_, err = server.SubmitOperation(context.Background(), request)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "must match") {
		t.Fatalf("SubmitOperation() error = %v", err)
	}
}

func TestListOperationsFiltersActiveRecords(t *testing.T) {
	server := newTestServer(t)
	active := createAgentOperation(t, server.Store, "op-active")
	terminal := createAgentOperation(t, server.Store, "op-terminal")
	if _, err := server.Store.Update(terminal.OperationID, "complete", "complete", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		completedAt := time.Now().UTC()
		record.Terminal = true
		record.Result = operation.ResultSucceeded
		record.CompletedAt = &completedAt
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}

	response, err := server.ListOperations(context.Background(), &agentapi.ListOperationsRequest{ActiveOnly: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Operations) != 1 || response.Operations[0].OperationId != active.OperationID || response.Operations[0].ClientRequestId != active.ClientRequestID {
		t.Fatalf("operations = %#v", response.Operations)
	}
}

func TestRebootSchedulesCommittedSelectedGeneration(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	dir := rootedPath(server.Root, efiVarsPath)
	server.efiStatfs = testEFIVarFS
	writeTestEFIVariable(t, dir, "LoaderEntryDefault", "katl-previous.conf")
	writeTestEFIVariable(t, dir, "LoaderEntryOneShot", "katl-generation-0.conf")
	var argv []string
	server.RunReboot = func(_ context.Context, got []string, _ func(int)) ToolResult {
		argv = append([]string(nil), got...)
		return ToolResult{ExitStatus: 0}
	}
	machineID, err := server.machineID()
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := server.Reboot(context.Background(), &agentapi.RebootRequest{
		ApiVersion: generation.APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: machineID, TargetGenerationId: "generation-0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !accepted.Scheduled || accepted.TargetGenerationId != "generation-0" {
		t.Fatalf("accepted = %#v", accepted)
	}
	want := []string{"systemd-run", "--unit=katl-reboot", "--collect", "--on-active=2s", "systemctl", "reboot"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("reboot argv = %#v, want %#v", argv, want)
	}
}

func TestRebootAdmitsLoaderConfigDefault(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	if err := os.MkdirAll(rootedPath(server.Root, efiVarsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// The fixture has a mounted efivarfs with both loader variables absent.
	// The bootctl fixture reports the target as the loader.conf default.
	server.efiStatfs = testEFIVarFS
	var scheduled bool
	server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
		scheduled = true
		return ToolResult{}
	}

	accepted, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
		ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: testMachineID, TargetGenerationId: "generation-0",
	})
	if err != nil || !scheduled || !accepted.GetScheduled() || accepted.GetTargetGenerationId() != "generation-0" {
		t.Fatalf("reboot = %v, %v, scheduled = %t, want generation-0 scheduled", accepted, err, scheduled)
	}
}

func TestRebootRefusesPreferredLoaderEntry(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	writeRebootEFIDefault(t, server.Server)
	// bootctl reports the EFI default, which firmware can override with preferred.
	loaderConf := filepath.Join(server.Root, "efi", "loader", "loader.conf")
	if err := os.WriteFile(loaderConf, []byte("# Boot selection\r\n \tpreferred\tkatl-other.conf\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
		t.Fatal("scheduled reboot despite a preferred loader entry")
		return ToolResult{}
	}

	_, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
		ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: testMachineID, TargetGenerationId: "generation-0",
	})
	if status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "entry is indeterminate") ||
		!strings.Contains(err.Error(), "loader.conf:2 sets preferred") ||
		!strings.Contains(err.Error(), "Remove that line") {
		t.Fatalf("reboot = %v, want refusal identifying the directive and how to recover", err)
	}
}

func TestRebootRefusesDifferentFirmwareTarget(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	writeRebootEFIDefault(t, server.Server)
	writeTestEFIVariable(t, rootedPath(server.Root, efiVarsPath), "LoaderEntryOneShot", "katl-one-shot.conf")
	server.runBootctl = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		if !slices.Contains(argv, "list") {
			t.Fatalf("boot inspection = %v", argv)
		}
		return ToolResult{Stdout: []byte(`[
			{"id":"katl-generation-0.conf","isSelected":true,"isDefault":false},
			{"id":"katl-one-shot.conf","isSelected":false,"isDefault":true}
		]`)}
	}
	server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
		t.Fatal("scheduled reboot despite a different firmware target")
		return ToolResult{}
	}
	_, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
		ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: testMachineID, TargetGenerationId: "generation-0",
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "katl-one-shot.conf") {
		t.Fatalf("reboot = %v, want refusal naming the actual boot entry", err)
	}
}

func TestRebootRefusesConflictingEFISelection(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	writeRebootEFIDefault(t, server.Server)
	// bootctl reports the requested entry as the default despite the one-shot.
	writeTestEFIVariable(t, rootedPath(server.Root, efiVarsPath), "LoaderEntryOneShot", "katl-one-shot.conf")
	server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
		t.Fatal("scheduled reboot despite a conflicting one-shot")
		return ToolResult{}
	}

	_, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
		ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: testMachineID, TargetGenerationId: "generation-0",
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "katl-one-shot.conf") {
		t.Fatalf("reboot = %v, want refusal naming the conflicting EFI entry", err)
	}
}

func TestRebootRefusesHiddenEFISelection(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)

	// The firmware retains B, but the agent sees an empty mountpoint.
	const oneShot = "LoaderEntryOneShot"
	writeTestEFIVariable(t, t.TempDir(), oneShot, "katl-one-shot.conf")
	efivars := filepath.Join(server.Root, "sys/firmware/efi/efivars")
	if err := os.MkdirAll(efivars, 0o755); err != nil {
		t.Fatal(err)
	}
	server.runBootctl = func(context.Context, []string, func(int)) ToolResult {
		// With no visible one-shot, bootctl silently reports the loader.conf default.
		if _, err := os.ReadFile(filepath.Join(efivars, oneShot+loaderVarGUID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read visible one-shot: %v, want ENOENT", err)
		}
		return ToolResult{Stdout: []byte(`[{"id":"katl-generation-0.conf","isDefault":true},{"id":"katl-one-shot.conf","isDefault":false}]`)}
	}
	server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
		t.Fatal("scheduled reboot while the retained EFI one-shot was hidden")
		return ToolResult{}
	}

	_, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
		ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: testMachineID, TargetGenerationId: "generation-0",
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "indeterminate") || !strings.Contains(err.Error(), "mount efivarfs") {
		t.Fatalf("reboot = %v, want indeterminate refusal with efivarfs recovery guidance", err)
	}
}

func TestRebootRefusesUnreadableEFIVariable(t *testing.T) {
	for _, tc := range []struct {
		name, unreadable, want string
	}{
		{name: "one-shot unreadable", unreadable: "LoaderEntryOneShot", want: "read EFI variable LoaderEntryOneShot"},
		{name: "default unreadable", unreadable: "LoaderEntryDefault", want: "read EFI variable LoaderEntryDefault"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t)
			writeCleanGenerationZeroState(t, server.Root)
			dir := rootedPath(server.Root, efiVarsPath)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			server.efiStatfs = testEFIVarFS
			// The other variable independently names the requested entry.
			other := "LoaderEntryDefault"
			if tc.unreadable == other {
				other = "LoaderEntryOneShot"
			}
			writeTestEFIVariable(t, dir, other, "katl-generation-0.conf")
			path := filepath.Join(dir, tc.unreadable+loaderVarGUID)
			if tc.unreadable == "LoaderEntryOneShot" {
				if err := os.Symlink("unavailable", path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTestFile(t, path, "bad")
			}
			server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
				t.Fatal("scheduled reboot without verified EFI evidence")
				return ToolResult{}
			}

			_, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
				ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test",
				ExpectedMachineId: testMachineID, TargetGenerationId: "generation-0",
			})
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "indeterminate") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("reboot = %v, want indeterminate refusal containing %q", err, tc.want)
			}
		})
	}
}

func writeRebootEFIDefault(t *testing.T, server *Server) {
	t.Helper()
	server.efiStatfs = testEFIVarFS
	writeTestEFIVariable(t, rootedPath(server.Root, efiVarsPath), "LoaderEntryDefault", "katl-generation-0.conf")
}

func testEFIVarFS(_ int, fs *unix.Statfs_t) error {
	fs.Type = unix.EFIVARFS_MAGIC
	return nil
}

const (
	efiVarsPath   = "/sys/firmware/efi/efivars"
	loaderVarGUID = "-4a67b082-0a4c-41cf-b6c7-440b29bb8c4f"
)

func writeTestEFIVariable(t *testing.T, dir, name, value string) {
	t.Helper()
	data := []byte{7, 0, 0, 0}
	for _, unit := range utf16.Encode([]rune(value + "\x00")) {
		data = binary.LittleEndian.AppendUint16(data, unit)
	}
	writeTestFile(t, filepath.Join(dir, name+loaderVarGUID), string(data))
}

func TestRebootLeavesManagedRouteWithdrawalToSystemdShutdown(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	writeRebootEFIDefault(t, server.Server)
	writeTestFile(t, filepath.Join(server.Root, apivip.OwnershipEnabledPath), "enabled\n")
	server.RunEndpointLifecycle = func(_ context.Context, _ []string, _ func(int)) ToolResult {
		t.Fatal("reboot must leave service teardown to systemd")
		return ToolResult{Err: errors.New("unexpected endpoint lifecycle call")}
	}
	var argv []string
	server.RunReboot = func(_ context.Context, got []string, _ func(int)) ToolResult {
		argv = append([]string(nil), got...)
		return ToolResult{}
	}
	machineID, err := server.machineID()
	if err != nil {
		t.Fatal(err)
	}
	_, err = server.Reboot(context.Background(), &agentapi.RebootRequest{
		ApiVersion: generation.APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: machineID, TargetGenerationId: "generation-0",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"systemd-run", "--unit=katl-reboot", "--collect", "--on-active=2s", "systemctl", "reboot"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("reboot argv = %#v, want %#v", argv, want)
	}
}

func TestRebootSchedulingFailureDoesNotDisruptManagedRouting(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	writeRebootEFIDefault(t, server.Server)
	writeTestFile(t, filepath.Join(server.Root, apivip.OwnershipEnabledPath), "enabled\n")
	server.RunEndpointLifecycle = func(_ context.Context, _ []string, _ func(int)) ToolResult {
		t.Fatal("a failed reboot schedule must not disrupt endpoint services")
		return ToolResult{Err: errors.New("unexpected endpoint lifecycle call")}
	}
	var argv []string
	server.RunReboot = func(_ context.Context, got []string, _ func(int)) ToolResult {
		argv = append([]string(nil), got...)
		return ToolResult{Err: errors.New("systemd-run failed"), ExitStatus: 1}
	}
	machineID, err := server.machineID()
	if err != nil {
		t.Fatal(err)
	}
	_, err = server.Reboot(context.Background(), &agentapi.RebootRequest{
		ApiVersion: generation.APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: machineID, TargetGenerationId: "generation-0",
	})
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "schedule reboot") {
		t.Fatalf("Reboot() error = %v", err)
	}
	want := []string{"systemd-run", "--unit=katl-reboot", "--collect", "--on-active=2s", "systemctl", "reboot"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("reboot argv = %#v, want %#v", argv, want)
	}
}

func TestShutdownSchedulesPoweroff(t *testing.T) {
	server := newTestServer(t)
	var argv []string
	server.RunShutdown = func(_ context.Context, got []string, _ func(int)) ToolResult {
		argv = append([]string(nil), got...)
		return ToolResult{ExitStatus: 0}
	}
	machineID, err := server.machineID()
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := server.Shutdown(context.Background(), &agentapi.ShutdownRequest{
		ApiVersion: generation.APIVersion, Kind: ShutdownRequestKind, Actor: "test",
		ExpectedMachineId: machineID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !accepted.Scheduled {
		t.Fatalf("accepted = %#v", accepted)
	}
	want := []string{"systemd-run", "--unit=katl-shutdown", "--collect", "--on-active=2s", "systemctl", "poweroff"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("shutdown argv = %#v, want %#v", argv, want)
	}
}

func TestShutdownLeavesManagedRouteWithdrawalToSystemd(t *testing.T) {
	server := newTestServer(t)
	writeTestFile(t, filepath.Join(server.Root, apivip.OwnershipEnabledPath), "enabled\n")
	server.RunEndpointLifecycle = func(_ context.Context, _ []string, _ func(int)) ToolResult {
		t.Fatal("shutdown must leave service teardown to systemd")
		return ToolResult{Err: errors.New("unexpected endpoint lifecycle call")}
	}
	var argv []string
	server.RunShutdown = func(_ context.Context, got []string, _ func(int)) ToolResult {
		argv = append([]string(nil), got...)
		return ToolResult{}
	}
	machineID, err := server.machineID()
	if err != nil {
		t.Fatal(err)
	}
	_, err = server.Shutdown(context.Background(), &agentapi.ShutdownRequest{
		ApiVersion: generation.APIVersion, Kind: ShutdownRequestKind, Actor: "test",
		ExpectedMachineId: machineID,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"systemd-run", "--unit=katl-shutdown", "--collect", "--on-active=2s", "systemctl", "poweroff"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("shutdown argv = %#v, want %#v", argv, want)
	}
}

func TestNodeStatusReadsRunningExtensionRule(t *testing.T) {
	server := newTestServer(t)
	path := filepath.Join(server.Root, targetfacts.RecordPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// A different release's rule distinguishes the shipped value from a compiled default.
	if err := os.WriteFile(path, []byte(`{
		"schemaVersion": 1,
		"architecture": "x86_64",
		"kernel": {"flavour": "standard", "release": "6.12.0"},
		"policy": {"legacyAcceptanceRule": "refuse"}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	nodeStatus, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := nodeStatus.GetLegacyExtensionAcceptanceRule(); got != "refuse" {
		t.Fatalf("legacy acceptance rule = %q, want refuse", got)
	}
}

// The kept generation predates extension records, as the one an upgrade from a
// legacy-only release leaves behind.
func TestNodeStatusWarnsAboutLegacyBundle(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	directory, err := generation.GenerationDir(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		filepath.Join(server.Root, targetfacts.RecordPath): `{
			"schemaVersion": 3,
			"architecture": "x86_64",
			"kernel": {"flavour": "standard", "release": "6.12.0"},
			"policy": {"legacyAcceptanceRule": "accept-and-warn", "legacyRefusalSeries": "2030.2"}
		}`,
		filepath.Join(directory, "manifest.json"): `{
			"apiVersion": "install.katl.dev/v1alpha1",
			"kind": "InstallManifest",
			"node": {
				"identity": {"hostname": "node-1", "ssh": {"authorizedKeys": ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test"]}},
				"systemRole": "control-plane",
				"systemExtensions": [{"bundle": "registry.example/extensions/bird:v1", "ociManifestDigest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bundleManifestDigest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "artifactVersion": "1.0.0-katl.1", "payloadVersion": "1.0.0", "architecture": "x86_64", "supportedRuntimeInterfaces": ["katl-runtime-1"], "payloads": [{"name": "katl-bird.raw", "role": "systemd-sysext", "mediaType": "application/vnd.katl.sysext.raw.v1", "digest": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sizeBytes": 4096}]}]
			},
			"install": {"wipeTarget": true, "targetDisk": {"byID": "/dev/disk/by-id/test"}}
		}`,
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	nodeStatus, err := server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	extensions := nodeStatus.GetSystemExtensions()
	if len(extensions) != 1 || !strings.Contains(extensions[0].GetLegacyRefusalWarning(), "2030.2") {
		t.Fatalf("system extensions = %v, want the legacy bundle warned about", extensions)
	}
}

func TestNodeStatusReportsSelectedBootTarget(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	selection.TargetBootGenerationID = "generation-staged"
	selection.TargetBootEntry = "loader/entries/katl-generation-staged.conf"
	if err := generation.WriteBootSelection(server.Root, selection); err != nil {
		t.Fatal(err)
	}

	nodeStatus, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if nodeStatus.GetCurrentGenerationId() != "generation-0" || nodeStatus.GetBootTargetGenerationId() != "generation-staged" {
		t.Fatalf("node status generations = current %q target %q", nodeStatus.GetCurrentGenerationId(), nodeStatus.GetBootTargetGenerationId())
	}
}

func TestMutationPreconditionAcceptsCurrentLiveGenerationReportedByStatus(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	const (
		operationID  = "live-activation"
		generationID = "generation-live"
	)
	spec, _, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.GenerationID = generationID
	spec.Confexts[0].Path = generation.GenerationRecordsDir + "/" + generationID + "/confext"
	spec.PreviousGenerationID = "generation-0"
	spec.Boot.LoaderEntryPath = "loader/entries/katl-generation-live.conf"
	generationStatus, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateTrying, generation.HealthStateUnknown, server.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(server.Root, spec, generationStatus, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	completedAt := server.Now()
	if _, err := server.Store.Create(operation.OperationRecord{
		OperationID:           operationID,
		OperationKind:         "config-apply",
		Scope:                 "configuration",
		RequestDigest:         strings.Repeat("1", 64),
		Phase:                 "complete",
		PhasePlan:             []string{"accepted", "complete"},
		CompletedPhases:       []string{"accepted", "complete"},
		PhaseIndex:            2,
		PreviousGenerationID:  "generation-0",
		CandidateGenerationID: generationID,
		ActivationMode:        operation.ActivationModeLive,
		ActivationState:       operation.ActivationStateActiveLive,
		GenerationCommitState: operation.GenerationCommitCommitted,
		ResourceLocks:         []string{"generation-state.lock"},
		Terminal:              true,
		Result:                operation.ResultSucceeded,
		CompletedAt:           &completedAt,
		CreatedAt:             server.Now(),
		UpdatedAt:             server.Now(),
	}, "accepted", server.Now()); err != nil {
		t.Fatal(err)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	selection.TargetBootGenerationID = generationID
	selection.TargetBootEntry = spec.Boot.LoaderEntryPath
	selection.PendingHealthValidation = true
	selection.PendingTransactionID = operationID
	selection.PersistentDefaultPromotion = generation.DefaultPromotionPending
	if err := generation.WriteBootSelection(server.Root, selection); err != nil {
		t.Fatal(err)
	}

	nodeStatus, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if nodeStatus.GetCurrentGenerationId() != generationID {
		t.Fatalf("current generation = %q, want %q", nodeStatus.GetCurrentGenerationId(), generationID)
	}
	if err := server.validateMutationTarget(nodeStatus.GetEnrollmentId(), nodeStatus.GetInventoryNodeName(), nodeStatus.GetMachineId(), nodeStatus.GetCurrentGenerationId()); err != nil {
		t.Fatalf("validate mutation against reported current generation: %v", err)
	}
	if err := server.validateExpectedCurrentGeneration("generation-0"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("validate stale booted generation error = %v, want FailedPrecondition", err)
	}
}

func TestNodeStatusReportsManualFallbackMismatch(t *testing.T) {
	server := newTestServer(t)
	server.RunBootHealthStatus = func(context.Context, []string, func(int)) ToolResult {
		return ToolResult{Stdout: []byte(healthSucceeded)}
	}
	writeCleanGenerationZeroState(t, server.Root)
	spec, _, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	spec.GenerationID = "generation-1"
	spec.Confexts[0].Path = "/var/lib/katl/generations/generation-1/confext"
	spec.PreviousGenerationID = "generation-0"
	spec.Boot.LoaderEntryPath = "loader/entries/katl-generation-1.conf"
	statusRecord, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, time.Date(2026, 8, 8, 16, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(server.Root, spec, statusRecord, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	selection.DefaultGenerationID = "generation-1"
	selection.PreviousKnownGoodGenerationID = "generation-0"
	selection.BootedGenerationID = "generation-1"
	selection.DefaultBootEntry = "loader/entries/katl-generation-1.conf"
	selection.PreviousKnownGoodBootEntry = "loader/entries/katl-generation-0.conf"
	selection.BootedBootEntry = "loader/entries/katl-generation-1.conf"
	if err := generation.WriteBootSelection(server.Root, selection); err != nil {
		t.Fatal(err)
	}
	writeProcCmdline(t, server.Root, "root=PARTUUID=11111111-1111-1111-1111-111111111111 katl.generation=generation-0")

	nodeStatus, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if nodeStatus.GetCurrentGenerationId() != "generation-1" || nodeStatus.GetSelectedGenerationId() != "generation-0" || nodeStatus.GetBootHealthState() != boothealth.Failed {
		t.Fatalf("node status = %#v, want active generation-1, selected generation-0, failed boot health", nodeStatus)
	}
	if !strings.Contains(nodeStatus.GetBootHealthDiagnostic(), "does not match durable boot evidence") {
		t.Fatalf("boot health diagnostic = %q", nodeStatus.GetBootHealthDiagnostic())
	}

	server.RunBootHealthStatus = func(context.Context, []string, func(int)) ToolResult {
		return ToolResult{ExitStatus: 1}
	}
	nodeStatus, err = server.GetNodeStatus(t.Context(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if nodeStatus.GetBootHealthState() != boothealth.Unknown ||
		!strings.Contains(nodeStatus.GetBootHealthDiagnostic(), "running generation generation-0 does not match durable boot evidence generation-1") ||
		!strings.Contains(nodeStatus.GetBootHealthDiagnostic(), "cannot read boot health for this boot from systemd") {
		t.Fatalf("boot health with unreadable systemd state = %s (%s)", nodeStatus.GetBootHealthState(), nodeStatus.GetBootHealthDiagnostic())
	}
}

func TestNodeStatusReportsLivePromotedGenerationHealthy(t *testing.T) {
	server := newTestServer(t)
	server.RunBootHealthStatus = func(context.Context, []string, func(int)) ToolResult {
		return ToolResult{Stdout: []byte(healthSucceeded)}
	}
	writeCleanGenerationZeroState(t, server.Root)
	previousSpec, previousStatus, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	activeSpec := previousSpec
	activeSpec.GenerationID = "generation-1"
	activeSpec.Confexts = append([]generation.GeneratedConfext(nil), previousSpec.Confexts...)
	activeSpec.Confexts[0].Path = "/var/lib/katl/generations/generation-1/confext"
	activeSpec.PreviousGenerationID = "generation-0"
	activeSpec.Boot.LoaderEntryPath = "loader/entries/katl-generation-1.conf"
	activeStatus, err := generation.NewGenerationStatus(activeSpec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, time.Date(2026, 8, 9, 16, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(server.Root, activeSpec, activeStatus, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	previousStatus.CommitState = generation.CommitStateSuperseded
	previousStatus.BootState = generation.BootStateGood
	previousStatus.HealthState = generation.HealthStateHealthy
	if err := generation.WriteGenerationStatus(server.Root, previousSpec, previousStatus); err != nil {
		t.Fatal(err)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	selection.DefaultGenerationID = "generation-1"
	selection.ActiveGenerationID = "generation-1"
	selection.BootedGenerationID = "generation-0"
	selection.PreviousKnownGoodGenerationID = "generation-0"
	selection.DefaultBootEntry = "loader/entries/katl-generation-1.conf"
	selection.BootedBootEntry = "loader/entries/katl-generation-0.conf"
	selection.PreviousKnownGoodBootEntry = "loader/entries/katl-generation-0.conf"
	selection.PersistentDefaultPromotion = generation.DefaultPromotionDone
	if err := generation.WriteBootSelection(server.Root, selection); err != nil {
		t.Fatal(err)
	}
	writeProcCmdline(t, server.Root, "root=PARTUUID=11111111-1111-1111-1111-111111111111 katl.generation=generation-0")

	nodeStatus, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if nodeStatus.GetCurrentGenerationId() != "generation-1" || nodeStatus.GetBootTargetGenerationId() != "generation-1" || nodeStatus.GetSelectedGenerationId() != "generation-0" || nodeStatus.GetBootHealthState() != boothealth.Healthy || nodeStatus.GetBootHealthDiagnostic() != "" {
		t.Fatalf("live-promoted node status = %#v", nodeStatus)
	}
}

func TestRebootRefusesActiveOperationWithoutExposingID(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	createAgentOperation(t, server.Store, "operation-secret")
	machineID, err := server.machineID()
	if err != nil {
		t.Fatal(err)
	}

	_, err = server.Reboot(context.Background(), &agentapi.RebootRequest{
		ApiVersion: generation.APIVersion, Kind: RebootRequestKind, Actor: "test",
		ExpectedMachineId: machineID, TargetGenerationId: "generation-0",
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "another operation is active") || strings.Contains(err.Error(), "operation-secret") {
		t.Fatalf("Reboot() error = %v", err)
	}
}

func TestShutdownRefusesActiveOperationWithoutExposingID(t *testing.T) {
	server := newTestServer(t)
	createAgentOperation(t, server.Store, "operation-secret")
	machineID, err := server.machineID()
	if err != nil {
		t.Fatal(err)
	}

	_, err = server.Shutdown(context.Background(), &agentapi.ShutdownRequest{
		ApiVersion: generation.APIVersion, Kind: ShutdownRequestKind, Actor: "test",
		ExpectedMachineId: machineID,
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "another operation is active") || strings.Contains(err.Error(), "operation-secret") {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func TestSubmitOperationRecordsDestructiveReset(t *testing.T) {
	server := newTestServer(t)
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})

	accepted, err := server.SubmitOperation(context.Background(), destructiveResetRequest("req-wipe-cluster"))
	if err != nil {
		t.Fatal(err)
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatcher calls = %d, want 1", dispatched.Load())
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.OperationKind != OperationKindDestructiveReset || record.Scope != "destructive-reset" {
		t.Fatalf("record identity = %+v", record)
	}
	if record.DestructiveResetRequest == nil {
		t.Fatalf("destructive reset request = nil")
	}
	if record.DestructiveResetRequest.InventoryNodeName != "node-a" || record.DestructiveResetRequest.ResetScope != "cluster" || record.DestructiveResetRequest.TargetGenerationID != "" || !record.DestructiveResetRequest.DiscardClusterIdentity {
		t.Fatalf("destructive reset request = %+v", record.DestructiveResetRequest)
	}
	if !reflect.DeepEqual(record.ResourceLocks, []string{"generation-state.lock", "kubeadm-state.lock", "destructive-reset.lock"}) {
		t.Fatalf("resource locks = %#v", record.ResourceLocks)
	}
	if !reflect.DeepEqual(record.PhasePlan, []string{"accepted", "preflight-destructive-reset", "destructive-reset", "schedule-poweroff", operation.HostBookkeepingCompletionPhase}) {
		t.Fatalf("phase plan = %#v", record.PhasePlan)
	}
}

func TestSubmitOperationRecordsHostUpgrade(t *testing.T) {
	server := newTestServer(t)
	writeKnownGoodHostUpgradeSource(t, server)
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})
	req := &agentapi.SubmitOperationRequest{
		ApiVersion:      APIVersion,
		Kind:            RequestKind,
		ClientRequestId: "req-host-upgrade",
		OperationKind:   OperationKindHostUpgrade,
		Actor:           "test-actor",
		HostUpgrade: &agentapi.HostUpgradeOperationRequest{
			ImageUrl:              "https://updates.example.test/katlos-upgrade.squashfs",
			CandidateGenerationId: "gen-upgrade-1",
		},
	}
	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatcher calls = %d, want 1", dispatched.Load())
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.HostUpgradeRequest == nil || record.HostUpgradeRequest.ImageURL != req.HostUpgrade.ImageUrl || record.HostUpgradeRequest.ImageSHA256 != "" {
		t.Fatalf("host upgrade request = %+v", record.HostUpgradeRequest)
	}
	if record.ActivationMode != operation.ActivationModeNextBoot || !record.BootHealthPending || record.CandidateGenerationID != "gen-upgrade-1" {
		t.Fatalf("host upgrade lifecycle = %+v", record)
	}
	if !reflect.DeepEqual(record.ResourceLocks, []string{"generation-state.lock", "sysupdate.lock"}) {
		t.Fatalf("host upgrade locks = %#v", record.ResourceLocks)
	}
}

func TestNodeStatusAdvertisesExtensionAdmission(t *testing.T) {
	server := newTestServer(t)
	nodeStatus, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !contains(nodeStatus.GetSupportedOperationKinds(), "extension-admission/v1") {
		t.Fatalf("supported operation kinds = %v, want extension-admission/v1", nodeStatus.GetSupportedOperationKinds())
	}
}

func TestHostUpgradeOperationKindOwnsNewFields(t *testing.T) {
	server := newTestServer(t)
	writeKnownGoodHostUpgradeSource(t, server)
	nodeStatus, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !contains(nodeStatus.GetSupportedOperationKinds(), OperationKindHostUpgrade) || !contains(nodeStatus.GetSupportedOperationKinds(), operationKindHostUpgradeV2) {
		t.Fatalf("supported operation kinds = %v, want both host upgrade contracts", nodeStatus.GetSupportedOperationKinds())
	}
	req := hostUpgradeSubmitRequest("req-versioned-host-upgrade")
	req.DryRun = true
	req.HostUpgrade.ConfigYaml = "apiVersion: katl.dev/v1alpha1\n"

	_, err = server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "requires HostUpgradeRequestV2") {
		t.Fatalf("SubmitOperation error = %v, want versioned RPC guidance", err)
	}
	req.OperationKind = operationKindHostUpgradeV2
	req.RequestDigest = ""
	_, err = server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "host upgrade planner is not available") {
		t.Fatalf("host-upgrade-v2 error = %v, want planner preflight", err)
	}

	req.OperationKind = OperationKindHostUpgrade
	req.Kind = hostUpgradeRequestKind
	req.RequestDigest = ""
	_, err = server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "host upgrade planner is not available") {
		t.Fatalf("SubmitOperation with beta kind error = %v, want retained beta preflight", err)
	}
	req.OperationKind = operationKindHostUpgradeV2
	_, err = server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "kind must be") {
		t.Fatalf("host-upgrade-v2 with beta request kind error = %v, want original request kind", err)
	}
}

func TestHostUpgradeHandoffAcceptsOpaqueConfiguration(t *testing.T) {
	server := newTestServer(t)
	writeKnownGoodHostUpgradeSource(t, server)
	req := hostUpgradeSubmitRequest("req-target-prepared-configuration")
	req.OperationKind = operationKindHostUpgradeHandoff
	req.ExpectedCurrentGenerationId = "generation-0"
	req.HostUpgrade.ConfigYaml = "apiVersion: katl.dev/v1alpha1\nfutureTargetField: true\n"

	if err := server.validateSubmit(req); err != nil {
		t.Fatalf("validateSubmit() error = %v", err)
	}
}

func TestHostUpgradeDryRunRejectsUnknownSourceWithoutRecord(t *testing.T) {
	server := newTestServer(t)
	writeKnownGoodHostUpgradeSource(t, server)
	spec, generationStatus, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	generationStatus.HealthState = generation.HealthStateUnhealthy
	if err := generation.WriteGenerationStatus(server.Root, spec, generationStatus); err != nil {
		t.Fatal(err)
	}
	req := hostUpgradeSubmitRequest("req-host-upgrade-dry-run")
	req.DryRun = true

	_, err = server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "not known-good") ||
		!strings.Contains(err.Error(), "wipe and reinstall") {
		t.Fatalf("SubmitOperation() error = %v, want actionable source-generation refusal", err)
	}
	ids, err := server.Store.OperationIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("operation ids = %v, want no record for dry-run refusal", ids)
	}
}

func TestHostUpgradeAcceptanceRejectsBootstrappedSourceWithoutKubernetesSysext(t *testing.T) {
	server := newTestServer(t)
	writeKnownGoodHostUpgradeSource(t, server)
	adminConfig := filepath.Join(server.Root, "etc/kubernetes/admin.conf")
	if err := os.MkdirAll(filepath.Dir(adminConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adminConfig, []byte("bootstrapped\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})

	_, err := server.SubmitOperation(context.Background(), hostUpgradeSubmitRequest("req-host-upgrade-missing-sysext"))
	if status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "no Kubernetes sysext") ||
		!strings.Contains(err.Error(), "wipe and reinstall") {
		t.Fatalf("SubmitOperation() error = %v, want actionable payload refusal", err)
	}
	if dispatched.Load() != 0 {
		t.Fatalf("dispatcher calls = %d, want no operation dispatch", dispatched.Load())
	}
	ids, err := server.Store.OperationIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("operation ids = %v, want no record for acceptance refusal", ids)
	}
}

func TestHostUpgradeDryRunAllowsHealthySourceBeforeBootstrap(t *testing.T) {
	server := newTestServer(t)
	writeKnownGoodHostUpgradeSource(t, server)
	req := hostUpgradeSubmitRequest("req-host-upgrade-pre-bootstrap")
	req.DryRun = true

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if accepted.GetOperationId() != "" || accepted.GetInitialStatus().GetPhase() != "dry-run" {
		t.Fatalf("accepted = %+v, want non-persistent dry-run", accepted)
	}
	ids, err := server.Store.OperationIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("operation ids = %v, want none", ids)
	}
}

func TestHostUpgradeRequiresConfirmedBootHealth(t *testing.T) {
	for _, tc := range []struct{ state, properties, reason, network string }{
		{state: "failed", properties: healthDependencyFailed, reason: "sshd.service"},
		{state: "pending", properties: healthStalled, reason: "has not finished for this boot"},
		{state: "unknown", reason: "cannot read boot health for this boot from systemd"},
		{state: "unhealthy", properties: healthSucceeded, reason: "required link management0 lacks its required address", network: addresslessManagementNetwork},
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dry-run=%t", tc.state, dryRun), func(t *testing.T) {
				server := newTestServer(t)
				writeKnownGoodHostUpgradeSource(t, server)
				unit := &healthUnit{}
				unit.set(tc.properties)
				server.RunBootHealthStatus = unit.runWithFailedSSH
				if tc.network != "" {
					server.readManagementNetwork = func(context.Context) ([]byte, error) {
						return []byte(tc.network), nil
					}
				}
				server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
				req := hostUpgradeSubmitRequest("req-host-upgrade-failed-boot")
				req.DryRun = dryRun

				_, err := server.SubmitOperation(t.Context(), req)
				if status.Code(err) != codes.FailedPrecondition ||
					!strings.Contains(err.Error(), tc.state) ||
					!strings.Contains(err.Error(), tc.reason) ||
					!strings.Contains(err.Error(), "katlctl node status <node>") ||
					strings.Contains(err.Error(), "katlctl node reboot <node>") != (tc.state != "unhealthy") {
					t.Fatalf("upgrade error = %v, want %s health with %q and repair guidance", err, tc.state, tc.reason)
				}
				ids, err := server.Store.OperationIDs()
				if err != nil || len(ids) != 0 {
					t.Fatalf("operation IDs = %v, %v, want no accepted upgrade", ids, err)
				}
			})
		}
	}
}

func TestHostUpgradeRejectsDurableRollbackBeforeReboot(t *testing.T) {
	server := newTestServer(t)
	writeKnownGoodHostUpgradeSource(t, server)
	writeProcCmdline(t, server.Root, "root=PARTUUID=22222222-2222-2222-2222-222222222222 rootfstype=squashfs ro katl.generation=failed-trial katl.root-slot=root-b")
	req := hostUpgradeSubmitRequest("req-host-upgrade-before-rollback-reboot")
	req.DryRun = true

	_, err := server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(err.Error(), "running generation failed-trial does not match durable boot evidence generation-0") ||
		!strings.Contains(err.Error(), "katlctl node reboot <node>") {
		t.Fatalf("SubmitOperation() error = %v, want actionable boot-evidence refusal", err)
	}
	ids, listErr := server.Store.OperationIDs()
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(ids) != 0 {
		t.Fatalf("operation ids = %v, want no record for unsafe retry", ids)
	}
}

func TestSubmitOperationRejectsUnsafeHostUpgradeReference(t *testing.T) {
	server := newTestServer(t)
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error { return nil })
	req := &agentapi.SubmitOperationRequest{
		ApiVersion:      APIVersion,
		Kind:            RequestKind,
		ClientRequestId: "req-host-upgrade-unsafe",
		OperationKind:   OperationKindHostUpgrade,
		Actor:           "test-actor",
		HostUpgrade: &agentapi.HostUpgradeOperationRequest{
			ImageUrl:              "https://token@example.test/katlos.squashfs?secret=yes",
			ImageSha256:           strings.Repeat("a", 64),
			CandidateGenerationId: "gen-upgrade-1",
		},
	}
	_, err := server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "without credentials, query, or fragment") {
		t.Fatalf("SubmitOperation() error = %v, want unsafe URL rejection", err)
	}
}

// A boot default whose record cannot be read is why the upgrade is refused, so
// admission says that before it looks at the image.
func TestSubmitOperationRefusesHostUpgradeOverUnreadableBootDefault(t *testing.T) {
	server := newTestServer(t)
	writeKnownGoodHostUpgradeSource(t, server)
	for _, record := range []string{"spec.json", "status.json"} {
		writeTestFile(t, filepath.Join(server.Root, "var/lib/katl/generations/damaged", record), "{")
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	selection.DefaultGenerationID = "damaged"
	selection.DefaultBootEntry = "loader/entries/katl-damaged.conf"
	if err := generation.WriteBootSelection(server.Root, selection); err != nil {
		t.Fatal(err)
	}

	request := hostUpgradeSubmitRequest("req-unreadable-default")
	request.DryRun = true
	_, err = server.SubmitOperation(context.Background(), request)
	if err == nil || !strings.Contains(err.Error(), "generation damaged is the boot default and its record cannot be read") {
		t.Fatalf("SubmitOperation() error = %v", err)
	}
}

func hostUpgradeSubmitRequest(clientRequestID string) *agentapi.SubmitOperationRequest {
	return &agentapi.SubmitOperationRequest{
		ApiVersion:                APIVersion,
		Kind:                      RequestKind,
		ClientRequestId:           clientRequestID,
		OperationKind:             OperationKindHostUpgrade,
		Actor:                     "test-actor",
		ExpectedEnrollmentId:      testEnrollmentID,
		ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId:         testMachineID,
		HostUpgrade: &agentapi.HostUpgradeOperationRequest{
			ImageUrl:              "https://updates.example.test/katlos-upgrade.squashfs",
			CandidateGenerationId: "gen-upgrade-1",
		},
	}
}

func writeKnownGoodHostUpgradeSource(t *testing.T, server *testServer) {
	t.Helper()
	root := server.Root
	writeCleanGenerationZeroState(t, root)
	writeProcCmdline(t, root, "root=PARTUUID=11111111-1111-1111-1111-111111111111 rootfstype=squashfs ro katl.generation=generation-0 katl.root-slot=root-a")
	spec, _, err := generation.ReadGeneration(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	generationStatus, err := generation.NewGenerationStatus(
		spec,
		generation.CommitStateCommitted,
		generation.BootStateGood,
		generation.HealthStateHealthy,
		time.Date(2026, 6, 15, 11, 5, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGenerationStatus(root, spec, generationStatus); err != nil {
		t.Fatal(err)
	}
	unit := &healthUnit{}
	unit.set(healthSucceeded)
	server.RunBootHealthStatus = unit.run
}

func TestSubmitOperationRecordsKubernetesBundleRequest(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})
	req := submitRequest("req-bundle")
	req.Bootstrap.KubernetesBundleSource = "https://artifacts.example.test/kubernetes"
	req.Bootstrap.KubernetesBundleRef = req.Bootstrap.KubernetesPayloadVersion + "@sha256:" + strings.Repeat("a", 64)

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.BootstrapRequest == nil || record.BootstrapRequest.KubernetesBundleSource != req.Bootstrap.KubernetesBundleSource || record.BootstrapRequest.KubernetesBundleRef != req.Bootstrap.KubernetesBundleRef {
		t.Fatalf("bootstrap request = %+v", record.BootstrapRequest)
	}
}

func TestKubernetesSysextUpdateRefusesBootstrappedNode(t *testing.T) {
	tests := []struct {
		name          string
		operationKind string
		wantEvidence  string
	}{
		{
			name:          "control plane",
			operationKind: "bootstrap-init",
			wantEvidence:  "etc-kubernetes",
		},
		{
			name:          "worker",
			operationKind: "bootstrap-join-worker",
			wantEvidence:  "kubelet-state",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newTestServer(t)
			writeConfigApplyBaseState(t, server.Root)
			writeKubeadmMutationEvidence(t, server.Server, "bootstrap-evidence", tt.operationKind, tt.wantEvidence)
			var dispatched atomic.Int32
			server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
				dispatched.Add(1)
				return nil
			})

			accepted, err := server.SubmitOperation(context.Background(), kubernetesSysextUpdateRequest("req-kube-upgrade-"+tt.name, "v1.36.0", strings.Repeat("e", 64)))
			if err != nil {
				t.Fatal(err)
			}
			status := accepted.InitialStatus
			if status.Phase != kubeadmUpgradeRefusedPhase || !status.Terminal || status.Result != kubeadmUpgradeRefusedPhase {
				t.Fatalf("initial status = %+v, want terminal refused plan-only operation", status)
			}
			if status.CandidateGenerationId != "" || status.ExternalMutationStarted || status.RecoveryRequired {
				t.Fatalf("status mutated or selected candidate: %+v", status)
			}
			if !strings.Contains(status.FailureReason, "target kubeadm access mode") || !strings.Contains(status.FailureReason, "kubelet activation gate") {
				t.Fatalf("failure reason = %q, want missing upgrade gates", status.FailureReason)
			}
			if !strings.Contains(status.NextAction, "target kubeadm access mode") || !strings.Contains(status.NextAction, "kubelet activation gate") {
				t.Fatalf("next action = %q, want missing upgrade gates", status.NextAction)
			}
			if dispatched.Load() != 0 {
				t.Fatalf("dispatcher calls = %d, want none for refused Kubernetes sysext update", dispatched.Load())
			}
			record, err := server.Store.Read(accepted.OperationId)
			if err != nil {
				t.Fatal(err)
			}
			if record.KubernetesSysextUpdate == nil || record.KubernetesSysextUpdate.TargetPayloadVersion != "v1.36.0" {
				t.Fatalf("record Kubernetes sysext update = %+v", record.KubernetesSysextUpdate)
			}
			if record.CandidateGenerationID != "" || record.ExternalMutationStarted || record.MutatingToolRan || len(record.MutationScopes) != 0 {
				t.Fatalf("record mutated or selected candidate: %+v", record)
			}
		})
	}
}

func TestKubernetesSysextUpdateNoopsForCurrentSysext(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	current := currentKubernetesExtensionRef(t, server.Root)
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})

	accepted, err := server.SubmitOperation(context.Background(), kubernetesSysextUpdateRequest("req-kube-current", current.PayloadVersion, current.SHA256))
	if err != nil {
		t.Fatal(err)
	}
	status := accepted.InitialStatus
	if status.Phase != kubeadmUpgradeNoopPhase || !status.Terminal || status.Result != operation.ResultSucceeded {
		t.Fatalf("initial status = %+v, want terminal no-op success", status)
	}
	if status.CandidateGenerationId != "" || status.ExternalMutationStarted {
		t.Fatalf("status selected candidate or mutation: %+v", status)
	}
	if dispatched.Load() != 0 {
		t.Fatalf("dispatcher calls = %d, want none for current Kubernetes sysext", dispatched.Load())
	}
}

func TestKubernetesSysextUpdateRejectsRawActivationPath(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		t.Fatalf("dispatcher called for invalid raw activation path")
		return nil
	})
	req := kubernetesSysextUpdateRequest("req-kube-raw", "v1.36.0", strings.Repeat("e", 64))
	req.KubernetesSysextUpdate.TargetActivationPath = "/run/extensions/kubernetes.raw"

	_, err := server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "kubelet activation gate") {
		t.Fatalf("SubmitOperation() error = %v, want raw activation InvalidArgument", err)
	}
	ids, err := server.Store.OperationIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("operation ids = %v, want no record for invalid raw activation path", ids)
	}
}

func TestKubernetesSysextUpdateDryRunUsesRefusalPlan(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	writeKubeadmMutationEvidence(t, server.Server, "bootstrap-evidence", "bootstrap-init", "etc-kubernetes")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		t.Fatalf("dispatcher called for dry-run Kubernetes sysext update")
		return nil
	})
	req := kubernetesSysextUpdateRequest("req-kube-dry-run", "v1.36.0", strings.Repeat("e", 64))
	req.DryRun = true

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	status := accepted.InitialStatus
	if status.Phase != kubeadmUpgradeRefusedPhase || !status.Terminal || status.Result != kubeadmUpgradeRefusedPhase {
		t.Fatalf("dry-run status = %+v, want terminal refusal plan", status)
	}
	if status.CandidateGenerationId != "" || status.ExternalMutationStarted || status.RecoveryRequired {
		t.Fatalf("dry-run status selected candidate or mutation: %+v", status)
	}
	if !strings.Contains(status.FailureReason, "target kubeadm access mode") || !strings.Contains(status.FailureReason, "kubelet activation gate") {
		t.Fatalf("failure reason = %q, want missing upgrade gates", status.FailureReason)
	}
	ids, err := server.Store.OperationIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "bootstrap-evidence" {
		t.Fatalf("operation ids = %v, want only existing evidence record", ids)
	}
}

func TestKubernetesSysextUpdateRejectsInvalidDigest(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		t.Fatalf("dispatcher called for invalid Kubernetes sysext digest")
		return nil
	})
	req := kubernetesSysextUpdateRequest("req-kube-bad-digest", "v1.36.0", "BAD")

	_, err := server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "targetSysextSHA256") {
		t.Fatalf("SubmitOperation() error = %v, want digest InvalidArgument", err)
	}
}

func TestKubernetesSysextUpdateCleanGenerationZeroUsesBootstrapPath(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	writeCleanGenerationZeroState(t, server.Root)
	configuration, err := configapply.ReadGenerationConfiguration(server.Root, "0")
	if err != nil {
		t.Fatal(err)
	}
	if err := configapply.WriteGenerationConfiguration(server.Root, "generation-0", configuration); err != nil {
		t.Fatal(err)
	}
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})

	_, err = server.SubmitOperation(context.Background(), kubernetesSysextUpdateRequest("req-kube-clean-gen0", "v1.35.0", strings.Repeat("e", 64)))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "bootstrap operation path") {
		t.Fatalf("SubmitOperation() error = %v, want bootstrap-path FailedPrecondition", err)
	}
	accepted, err := server.SubmitOperation(context.Background(), submitRequest("req-bootstrap-clean-gen0"))
	if err != nil {
		t.Fatalf("bootstrap SubmitOperation() error = %v", err)
	}
	if accepted.InitialStatus.Phase != "accepted" || accepted.InitialStatus.Terminal {
		t.Fatalf("bootstrap status = %+v, want accepted active operation", accepted.InitialStatus)
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatcher calls = %d, want one bootstrap dispatch", dispatched.Load())
	}
}

func TestKubernetesSysextUpdateBootstrappedGenerationZeroUsesClusterIntent(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	writeInstalledClusterIntent(t, server.Root, "v1.35.0", "/var/lib/katl/artifacts/katlos-image/katl-kubernetes.raw")
	writeKubeadmMutationEvidence(t, server.Server, "bootstrap-evidence", "bootstrap-init", "etc-kubernetes")
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})

	accepted, err := server.SubmitOperation(context.Background(), kubernetesSysextUpdateRequest("req-kube-gen0-intent", "v1.36.0", strings.Repeat("e", 64)))
	if err != nil {
		t.Fatal(err)
	}
	status := accepted.InitialStatus
	if status.Phase != kubeadmUpgradeRefusedPhase || !status.Terminal || status.Result != kubeadmUpgradeRefusedPhase {
		t.Fatalf("initial status = %+v, want terminal refused operation", status)
	}
	if !strings.Contains(status.FailureReason, "v1.35.0") || !strings.Contains(status.FailureReason, "target kubeadm access mode") {
		t.Fatalf("failure reason = %q, want installed intent current version and missing gates", status.FailureReason)
	}
	if dispatched.Load() != 0 {
		t.Fatalf("dispatcher calls = %d, want none for refused Kubernetes sysext update", dispatched.Load())
	}
}

func TestKubernetesSysextUpdateGenerationZeroIntentMatchStillRefuses(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	writeInstalledClusterIntent(t, server.Root, "v1.35.0", "/var/lib/katl/artifacts/katlos-image/katl-kubernetes.raw")
	writeKubeadmMutationEvidence(t, server.Server, "bootstrap-evidence", "bootstrap-init", "etc-kubernetes")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		t.Fatalf("dispatcher called for refused Kubernetes sysext update")
		return nil
	})

	accepted, err := server.SubmitOperation(context.Background(), kubernetesSysextUpdateRequest("req-kube-gen0-intent-match", "v1.35.0", strings.Repeat("d", 64)))
	if err != nil {
		t.Fatal(err)
	}
	status := accepted.InitialStatus
	if status.Phase != kubeadmUpgradeRefusedPhase || status.Result != kubeadmUpgradeRefusedPhase {
		t.Fatalf("initial status = %+v, want refused instead of no-op", status)
	}
	if !strings.Contains(status.FailureReason, "target kubeadm access mode") {
		t.Fatalf("failure reason = %q, want missing upgrade gate", status.FailureReason)
	}
}

func TestStageGenerationCreatesOperationAndGenerationReadModel(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	writeProcCmdline(t, server.Root, "root=PARTUUID=11111111-1111-1111-1111-111111111111 rootfstype=squashfs ro systemd.machine_id=0123456789abcdef0123456789abcdef katl.generation=generation-0 katl.root-slot=root-a console=ttyS0,115200n8 systemd.log_target=console loglevel=6 katl.vmtest_agent=1 katl.vmtest_debug_shell=1")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	server.Dispatcher = executor

	accepted, err := server.StageGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion:            APIVersion,
		Kind:                  "GenerationApplyRequest",
		ClientRequestId:       "req-stage-generation",
		Actor:                 "test-actor",
		ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
		CandidateGenerationId: "generation-1",
		ConfigYaml:            configApplyYAML("next-boot"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted.OperationKind != OperationKindGenerationStage || accepted.OperationId == "" {
		t.Fatalf("accepted = %+v", accepted)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.ConfigApplyPhase != generation.ConfigApplyPhaseNextBoot {
		t.Fatalf("record = %+v, want successful staged config apply", record)
	}
	if record.GenerationCommitState != operation.GenerationCommitCommitted || !record.BootHealthPending || record.ActivationState != operation.ActivationStatePending {
		t.Fatalf("record lifecycle = commit %q bootPending %v activation %q, want committed pending boot", record.GenerationCommitState, record.BootHealthPending, record.ActivationState)
	}
	if record.ConfigApplyRequest == nil || record.ConfigApplyRequest.ApplyMode != generation.ApplyModeNextBoot {
		t.Fatalf("config apply request = %+v", record.ConfigApplyRequest)
	}
	gen, err := server.GetGeneration(context.Background(), &agentapi.GetGenerationRequest{
		GenerationId:       "generation-1",
		IncludeConfigApply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gen.GenerationId != "generation-1" || gen.PreviousGenerationId != "generation-0" || gen.RuntimeArchitecture != "x86_64" || gen.CommitState != generation.CommitStateCommitted || gen.ConfigApply == nil || gen.ConfigApply.Phase != generation.ConfigApplyPhaseNextBoot {
		t.Fatalf("generation read model = %+v", gen)
	}
	assertConfigApplyGenerationCommitted(t, server.Root, "generation-1", accepted.OperationId)
	assertConfigApplyGenerationKernelOptions(
		t, server.Root, "generation-1",
		"console=ttyS0,115200n8",
		"systemd.log_target=console",
		"loglevel=6",
		"katl.vmtest_agent=1",
		"katl.vmtest_debug_shell=1",
	)
	list, err := server.ListGenerations(context.Background(), &agentapi.ListGenerationsRequest{IncludeConfigApply: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Generations) != 2 || !slices.ContainsFunc(list.Generations, func(item *agentapi.Generation) bool { return item.GenerationId == "generation-1" }) {
		t.Fatalf("generation list = %+v", list.Generations)
	}
}

func TestMergeKernelCommandLinePreservesOnlyUncontrolledCurrentOptions(t *testing.T) {
	base := []string{
		"root=PARTUUID=22222222-2222-2222-2222-222222222222",
		"katl.generation=generation-1",
		"console=ttyS0,115200n8",
	}
	current := []string{
		"root=PARTUUID=11111111-1111-1111-1111-111111111111",
		"rootfstype=squashfs",
		"ro",
		"rw",
		"systemd.machine_id=0123456789abcdef0123456789abcdef",
		"katl.generation=generation-0",
		"katl.root-slot=root-a",
		"console=ttyS0,115200n8",
		"systemd.log_target=console",
		"loglevel=6",
		"katl.vmtest_agent=1",
		"katl.vmtest_agent=1",
		"katl.vmtest_debug_shell=1",
	}
	want := []string{
		"root=PARTUUID=22222222-2222-2222-2222-222222222222",
		"katl.generation=generation-1",
		"console=ttyS0,115200n8",
		"systemd.log_target=console",
		"loglevel=6",
		"katl.vmtest_agent=1",
		"katl.vmtest_debug_shell=1",
	}
	if got := mergeKernelCommandLine(base, current); !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeKernelCommandLine() = %#v, want %#v", got, want)
	}
}

func TestValidateConfigRejectsInvalidDocumentWithoutRecord(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)

	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-invalid-config",
		Actor:                 "test-actor",
		ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
		ApplyMode:             generation.ApplyModeNextBoot,
		CandidateGenerationId: "generation-1",
		ConfigYaml:            "apiVersion: katl.dev/v1alpha1\nkind: Wrong\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted || !strings.Contains(result.FailureReason, "kind: must be NodeConfigurationChange") || !contains(result.Diagnostics, "invalid-envelope: kind: must be NodeConfigurationChange") {
		t.Fatalf("validation result = %+v, want rejected wrong kind", result)
	}
	if entries, err := os.ReadDir(server.Store.Root); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("operation store entries = %d, want no record for validation", len(entries))
	}
}

func TestValidateConfigReturnsDeterministicPlanDiagnostics(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	req := &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-plan-diagnostics",
		Actor:                 "test-actor",
		ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
		ApplyMode:             generation.ApplyModeLive,
		CandidateGenerationId: "generation-live-plan",
		ConfigYaml: strings.Join([]string{
			"apiVersion: katl.dev/v1alpha1",
			"kind: NodeConfigurationChange",
			"metadata:",
			"  sourceID: operator",
			"  desiredVersion: \"4\"",
			"apply:",
			"  mode: live",
			"spec:",
			"  clusterDefaults:",
			"    identity:",
			"      hostname: cp-2",
			"    hostConfiguration:",
			"      sets:",
			"        forwarding:",
			"          files:",
			"            - path: /etc/sysctl.d/80-forwarding.conf",
			"              content: |",
			"                net.ipv4.ip_forward = 0",
			"        network:",
			"          files:",
			"            - path: /etc/modprobe.d/80-storage.conf",
			"              content: |",
			"                options loop max_loop=64",
			"",
		}, "\n"),
	}

	first, err := server.ValidateConfig(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := server.ValidateConfig(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Accepted || second.Accepted {
		t.Fatalf("accepted = %v/%v, want rejected", first.Accepted, second.Accepted)
	}
	if first.RequestDigest == "" || first.RequestDigest != second.RequestDigest {
		t.Fatalf("request digests = %q/%q, want stable non-empty", first.RequestDigest, second.RequestDigest)
	}
	diagnostics := strings.Join(first.Diagnostics, "\n")
	if !reflect.DeepEqual(first.Diagnostics, second.Diagnostics) ||
		!strings.Contains(diagnostics, "node-identity: staged-required") ||
		!strings.Contains(diagnostics, "host-configuration: staged-required: kernel module configuration is next-boot-only") {
		t.Fatalf("diagnostics = %#v/%#v, want stable identity and module diagnostics", first.Diagnostics, second.Diagnostics)
	}
	if first.FailureReason != second.FailureReason || !strings.Contains(first.FailureReason, "config apply live request rejected for 2 domain(s)") {
		t.Fatalf("failure reasons = %q/%q, want stable plan rejection", first.FailureReason, second.FailureReason)
	}
	if entries, err := os.ReadDir(server.Store.Root); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("operation store entries = %d, want no record for validation", len(entries))
	}
}

func TestValidateConfigHonorsWipe(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	server.RunVolumeDiscovery = volumeAuthorityRunner("gpt", nil)
	server.volumeDevices = hermeticVolumeDevices(t)
	request := &agentapi.ValidateConfigRequest{
		ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: "req-storage-authority",
		Actor: "test-actor", ApplyMode: generation.ApplyModeAuto, CandidateGenerationId: "generation-storage-authority", NodeName: "node-a",
		ConfigYaml: strings.Join([]string{
			"apiVersion: katl.dev/v1alpha1",
			"kind: NodeConfigurationChange",
			"metadata:",
			"  sourceID: operator",
			"  desiredVersion: \"4\"",
			"apply:",
			"  mode: auto",
			"spec:",
			"  clusterDefaults:",
			"    volumes:",
			"      - name: data",
			"        selector:",
			"          disk:",
			"            serial: data",
			"        filesystem: xfs",
			"        wipe: true",
			"",
		}, "\n"),
	}

	result, err := server.ValidateConfig(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}

	if !result.Accepted || len(result.RequiredDestructiveStorageAcknowledgements) != 0 || result.AcceptedApplyMode != generation.ApplyModeLive {
		t.Fatalf("wipe validation result = %+v", result)
	}
}

func TestValidateConfigAcceptsDesiredStateThatAlreadyMatches(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-no-change",
		Actor:                 "test-actor",
		ApplyMode:             generation.ApplyModeAuto,
		CandidateGenerationId: "generation-no-change",
		ConfigYaml: strings.Join([]string{
			"apiVersion: katl.dev/v1alpha1",
			"kind: NodeConfigurationChange",
			"metadata:",
			"  sourceID: operator",
			"  desiredVersion: \"4\"",
			"apply:",
			"  mode: auto",
			"spec:",
			"  clusterDefaults:",
			"    identity:",
			"      hostname: node-a",
			"      authorizedKeys:",
			"        - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl",
			"    systemRole: control-plane",
			"",
		}, "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.GetAccepted() || !result.GetNoChanges() || len(result.GetChangedDomains()) != 0 {
		t.Fatalf("validation result = %+v, want accepted no-op", result)
	}
	if entries, err := os.ReadDir(server.Store.Root); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("operation store entries = %d, want no record", len(entries))
	}
}

func TestSubmittedConfigApplyCompletesAsNoopWhenDesiredStateAlreadyMatches(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	server.Dispatcher = executor

	accepted, err := server.SubmitOperation(context.Background(), &agentapi.SubmitOperationRequest{
		ApiVersion:      APIVersion,
		Kind:            RequestKind,
		ClientRequestId: "req-no-change-submit",
		OperationKind:   OperationKindGenerationApply,
		Actor:           "test-actor",
		ConfigApply: &agentapi.ConfigApplyOperationRequest{
			CandidateGenerationId: "generation-no-change-submit",
			ApplyMode:             generation.ApplyModeAuto,
			ConfigYaml:            configApplyNoChangesYAML(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.Phase != configApplyNoopPhase || record.RecoveryRequired {
		t.Fatalf("record = %+v, want terminal successful no-op", record)
	}
	if record.CandidateGenerationID != "" || record.GenerationCommitState != operation.GenerationCommitAbandoned || record.ExternalMutationStarted {
		t.Fatalf("record lifecycle = %+v, want abandoned candidate without mutation", record)
	}
	if record.FailureReason != "" || !strings.Contains(record.NextAction, "already matches") {
		t.Fatalf("record guidance = failure %q next %q", record.FailureReason, record.NextAction)
	}
	if _, err := os.Stat(filepath.Join(server.Root, "var/lib/katl/generations/generation-no-change-submit")); !os.IsNotExist(err) {
		t.Fatalf("no-op candidate generation exists: %v", err)
	}
}

func TestValidateConfigRejectsMissingKubeadmConfigRefWithoutRecord(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)

	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-missing-kubeadm-ref",
		Actor:                 "test-actor",
		ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
		ApplyMode:             generation.ApplyModeNextBoot,
		CandidateGenerationId: "generation-kubeadm-ref",
		ConfigYaml: strings.Join([]string{
			"apiVersion: katl.dev/v1alpha1",
			"kind: NodeConfigurationChange",
			"metadata:",
			"  sourceID: operator",
			"  desiredVersion: \"5\"",
			"apply:",
			"  mode: next-boot",
			"spec:",
			"  clusterDefaults:",
			"    kubernetes:",
			"      kubeadm:",
			"        configRef: missing",
			"",
		}, "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `invalid-kubeadm-ref: spec.clusterDefaults.kubernetes.kubeadm.configRef: KubeadmConfig "missing" was not resolved`
	if result.Accepted || !contains(result.Diagnostics, want) || !strings.Contains(result.FailureReason, want) {
		t.Fatalf("validation result = %+v, want missing kubeadm ref diagnostic", result)
	}
	if entries, err := os.ReadDir(server.Store.Root); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("operation store entries = %d, want no record for validation", len(entries))
	}
}

func TestStageGenerationRejectsInvalidConfigBeforeRecord(t *testing.T) {
	tests := []struct {
		name       string
		configYAML string
		want       string
	}{
		{
			name: "invalid ssh key",
			configYAML: strings.Join([]string{
				"apiVersion: katl.dev/v1alpha1",
				"kind: NodeConfigurationChange",
				"metadata:",
				"  sourceID: operator",
				"  desiredVersion: \"6\"",
				"apply:",
				"  mode: next-boot",
				"spec:",
				"  clusterDefaults:",
				"    identity:",
				"      authorizedKeys:",
				"        - ssh-ed25519 not-a-real-public-key",
				"",
			}, "\n"),
			want: "invalid-ssh-key",
		},
		{
			name: "unknown apply child field",
			configYAML: strings.Join([]string{
				"apiVersion: katl.dev/v1alpha1",
				"kind: NodeConfigurationChange",
				"metadata:",
				"  sourceID: operator",
				"  desiredVersion: \"7\"",
				"apply:",
				"  mode: next-boot",
				"  unexpected: true",
				"spec:",
				"  clusterDefaults:",
				"    hostConfiguration:",
				"      sets:",
				"        network:",
				"          files:",
				"            - path: /etc/systemd/network/20-uplink.network",
				"              content: ok",
				"",
			}, "\n"),
			want: "field unexpected not found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newTestServer(t)
			writeConfigApplyBaseState(t, server.Root)
			var dispatched atomic.Int32
			server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error {
				dispatched.Add(1)
				return nil
			})

			_, err := server.StageGeneration(context.Background(), &agentapi.GenerationApplyRequest{
				ApiVersion:            APIVersion,
				Kind:                  "GenerationApplyRequest",
				ClientRequestId:       "req-invalid-config-apply-" + strings.ReplaceAll(tt.name, " ", "-"),
				Actor:                 "test-actor",
				ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
				CandidateGenerationId: "generation-invalid-config-" + strings.ReplaceAll(tt.name, " ", "-"),
				ConfigYaml:            tt.configYAML,
			})
			if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("StageGeneration error = %v, want InvalidArgument containing %q", err, tt.want)
			}
			if dispatched.Load() != 0 {
				t.Fatalf("dispatcher calls = %d, want none", dispatched.Load())
			}
			if entries, err := os.ReadDir(server.Store.Root); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			} else if len(entries) != 0 {
				t.Fatalf("operation store entries = %d, want no record for invalid config", len(entries))
			}
		})
	}
}

func TestValidateConfigPlansAndDigestStagesGeneration(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	server.Dispatcher = executor

	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-plan-stage",
		Actor:                 "test-actor",
		ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
		ApplyMode:             generation.ApplyModeNextBoot,
		CandidateGenerationId: "generation-2",
		ConfigYaml:            configApplyYAML(generation.ApplyModeNextBoot),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Accepted || result.RequestDigest == "" || result.AcceptedApplyMode != generation.ApplyModeNextBoot || !contains(result.ChangedDomains, configapply.DomainHostConfiguration) {
		t.Fatalf("validation result = %+v, want accepted staged plan with host configuration domain", result)
	}

	accepted, err := server.StageGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion:            APIVersion,
		Kind:                  "GenerationApplyRequest",
		ClientRequestId:       "req-plan-stage",
		Actor:                 "test-actor",
		ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
		RequestDigest:         result.RequestDigest,
		CandidateGenerationId: "generation-2",
		ConfigYaml:            configApplyYAML(generation.ApplyModeNextBoot),
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted.RequestDigest != result.RequestDigest {
		t.Fatalf("accepted digest = %q, want validation digest %q", accepted.RequestDigest, result.RequestDigest)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.ConfigApplyRequest == nil || record.ConfigApplyRequest.ConfigYAML != "" ||
		record.ConfigApplyRequest.ConfigYAMLPath == "" || record.ConfigApplyRequest.ConfigYAMLSHA256 == "" {
		t.Fatalf("config apply request = %+v, want persisted input metadata without inline YAML", record.ConfigApplyRequest)
	}
	persisted, err := readConfigApplyRequest(server.Root, *record.ConfigApplyRequest)
	if err != nil {
		t.Fatal(err)
	}
	if persisted != configApplyYAML(generation.ApplyModeNextBoot) {
		t.Fatalf("persisted config apply input did not round trip")
	}
}

// The validation result must carry what each domain would change, so that
// --plan can show it without re-deriving the planner's classification.
func TestValidateConfigReturnsDomainActionsWithPathKinds(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-plan-actions",
		Actor:                 "test-actor",
		ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
		ApplyMode:             generation.ApplyModeNextBoot,
		CandidateGenerationId: "generation-2",
		ConfigYaml:            configApplyYAML(generation.ApplyModeNextBoot),
	})
	if err != nil {
		t.Fatal(err)
	}
	var host *agentapi.ConfigApplyDomainAction
	for _, action := range result.GetDomainActions() {
		if action.GetDomain() == configapply.DomainHostConfiguration {
			host = action
		}
	}
	if host == nil || len(host.GetPaths()) == 0 {
		t.Fatalf("domain actions = %+v, want host configuration paths", result.GetDomainActions())
	}
	for _, path := range host.GetPaths() {
		switch host.GetPathKinds()[path] {
		case generation.PathAdded, generation.PathChanged, generation.PathRemoved:
		default:
			t.Fatalf("path %s has kind %q", path, host.GetPathKinds()[path])
		}
	}
}

func TestValidateConfigAutoLiveDigestMatchesConcreteSubmit(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	executor.ConfigApplyActivator = &fakeConfigApplyActivator{}
	executor.BootMover = server.BootMover
	server.Dispatcher = executor

	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-auto-live-digest",
		Actor:                 "test-actor",
		ApplyMode:             generation.ApplyModeAuto,
		CandidateGenerationId: "generation-auto-live-digest",
		ConfigYaml:            configApplyLiveYAML(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Accepted || result.RequestDigest == "" || result.RequestedApplyMode != generation.ApplyModeAuto || result.AcceptedApplyMode != generation.ApplyModeLive {
		t.Fatalf("validation result = %+v, want accepted auto->live with digest", result)
	}

	accepted, err := server.SubmitOperation(context.Background(), &agentapi.SubmitOperationRequest{
		ApiVersion:      APIVersion,
		Kind:            RequestKind,
		ClientRequestId: "req-auto-live-digest",
		OperationKind:   OperationKindGenerationApply,
		Actor:           "test-actor",
		RequestDigest:   result.RequestDigest,
		ConfigApply: &agentapi.ConfigApplyOperationRequest{
			CandidateGenerationId: "generation-auto-live-digest",
			ApplyMode:             generation.ApplyModeAuto,
			ConfigYaml:            configApplyLiveYAML(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted.RequestDigest != result.RequestDigest {
		t.Fatalf("accepted digest = %q, want validation digest %q", accepted.RequestDigest, result.RequestDigest)
	}
}

func TestValidateConfigWarnsForLiveNetworkChanges(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)

	config := configApplyLiveYAML() + `        network:
          files:
            - path: /etc/systemd/network/20-uplink.network
              content: |
                [Match]
                Name=ens3
                [Network]
                DHCP=yes
`
	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: "req-live-network",
		Actor: "test", CandidateGenerationId: "generation-network", ApplyMode: generation.ApplyModeLive,
		ConfigYaml: config,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Accepted || result.AcceptedApplyMode != generation.ApplyModeLive || len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0], "may interrupt management access") {
		t.Fatalf("validation = %+v, want live with warning", result)
	}
}

func TestValidateConfigRejectsPlanPolicyWithoutRecord(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)

	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-live-networkd",
		Actor:                 "test-actor",
		ExpectedMachineId:     "0123456789abcdef0123456789abcdef",
		ApplyMode:             generation.ApplyModeLive,
		CandidateGenerationId: "generation-live",
		ConfigYaml:            configApplyYAML(generation.ApplyModeLive),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Accepted || !strings.Contains(result.FailureReason, "rejected") || len(result.Diagnostics) == 0 {
		t.Fatalf("validation result = %+v, want rejected live policy plan", result)
	}
	if entries, err := os.ReadDir(server.Store.Root); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("operation store entries = %d, want no record for validation", len(entries))
	}
}

func TestApplyGenerationLiveRejectedRecordsPlanDiagnostics(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	server.Dispatcher = executor

	accepted, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion:            APIVersion,
		Kind:                  "GenerationApplyRequest",
		ClientRequestId:       "req-live-rejected",
		Actor:                 "test-actor",
		CandidateGenerationId: "generation-live-rejected",
		ConfigYaml:            configApplyYAML(generation.ApplyModeLive),
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != "failed" || record.RecoveryRequired || record.ExternalMutationStarted {
		t.Fatalf("record = %+v, want terminal failed before external mutation", record)
	}
	if !strings.Contains(record.FailureReason, "kernel module configuration is next-boot-only") {
		t.Fatalf("failure reason = %q, want next-boot module diagnostic", record.FailureReason)
	}
	if len(record.DiagnosticArtifacts) != 1 || record.DiagnosticArtifacts[0].ArtifactID != "config-apply-plan-diagnostics" {
		t.Fatalf("diagnostic artifacts = %+v", record.DiagnosticArtifacts)
	}
	attachment, err := os.ReadFile(filepath.Join(server.Store.Root, accepted.OperationId, record.DiagnosticArtifacts[0].Path))
	if err != nil {
		t.Fatalf("read diagnostic attachment: %v", err)
	}
	if !strings.Contains(string(attachment), "kernel module configuration is next-boot-only") {
		t.Fatalf("diagnostic attachment = %q, want next-boot module diagnostic", attachment)
	}
	status, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{
		OperationId:        accepted.OperationId,
		IncludeDiagnostics: "verbose",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Diagnostics) != 1 || status.Diagnostics[0].ArtifactId != "config-apply-plan-diagnostics" {
		t.Fatalf("operation status diagnostics = %+v", status.Diagnostics)
	}
}

func TestApplyGenerationLiveMarksMutationAndActivationState(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	runner := &fakeConfigApplyRunner{}
	activator := &fakeConfigApplyActivator{}
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = runner
	executor.ConfigApplyActivator = activator
	executor.BootMover = server.BootMover
	server.Dispatcher = executor

	accepted, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion:            APIVersion,
		Kind:                  "GenerationApplyRequest",
		ClientRequestId:       "req-live-generation",
		Actor:                 "test-actor",
		CandidateGenerationId: "generation-live",
		ConfigYaml:            configApplyLiveYAML(),
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || !record.ExternalMutationStarted {
		t.Fatalf("record = %+v, want terminal success with mutation started", record)
	}
	if record.ActivationState != operation.ActivationStateActiveLive || record.ConfigApplyPhase != generation.ConfigApplyPhaseActive {
		t.Fatalf("activation/config phase = %q/%q, want active-live/active", record.ActivationState, record.ConfigApplyPhase)
	}
	if record.GenerationCommitState != operation.GenerationCommitCommitted {
		t.Fatalf("generation commit state = %q, want committed", record.GenerationCommitState)
	}
	if record.BootHealthPending {
		t.Fatal("validated live configuration unexpectedly requires a reboot")
	}
	observed, err := server.GetGeneration(context.Background(), &agentapi.GetGenerationRequest{GenerationId: "generation-live", IncludeConfigApply: true})
	if err != nil {
		t.Fatal(err)
	}
	if observed.CommitState != generation.CommitStateCommitted || observed.HealthState != generation.HealthStateHealthy {
		t.Fatalf("live generation is not ready for dependent operations: %+v", observed)
	}
	if !contains(record.MutationScopes, "confext-activation") || !contains(record.MutationScopes, "config-domain:host-configuration") {
		t.Fatalf("mutation scopes = %v, want confext activation and host configuration domain", record.MutationScopes)
	}
	if len(record.Invocations) != 1 || record.Invocations[0].CompletedAt == nil || record.Invocations[0].Result != operation.ResultSucceeded {
		t.Fatalf("invocations = %+v, want completed live config apply invocation", record.Invocations)
	}
	if activator.activated == "" || runner.calls == 0 {
		t.Fatalf("live dependencies activated=%q runner calls=%d, want both used", activator.activated, runner.calls)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "generation-live" || selection.ActiveGenerationID != "generation-live" || selection.TargetBootGenerationID != "" || selection.TrialGenerationID != "" || selection.PendingHealthValidation {
		t.Fatalf("boot selection = %#v, want live generation as persistent default without a boot trial", selection)
	}
	candidateManifest, err := configapply.ReadGenerationManifest(server.Root, "generation-live")
	if err != nil {
		t.Fatal(err)
	}
	candidateFile := candidateManifest.Node.HostConfiguration.Sets["forwarding"].Files[0]
	if candidateFile.Content == nil || !strings.Contains(*candidateFile.Content, "net.ipv4.ip_forward = 1") {
		t.Fatalf("candidate manifest host configuration = %#v", candidateManifest.Node.HostConfiguration)
	}
	nextBase, err := configApplyBase(server.Root, "node-a", "generation-next", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	nextFile := nextBase.CurrentManifest.Node.HostConfiguration.Sets["forwarding"].Files[0]
	if nextBase.CurrentRecord.GenerationID != "generation-live" || nextFile.Content == nil || !strings.Contains(*nextFile.Content, "net.ipv4.ip_forward = 1") {
		t.Fatalf("next config apply base = generation %q manifest %#v", nextBase.CurrentRecord.GenerationID, nextBase.CurrentManifest.Node.HostConfiguration)
	}
	armTrialAfterLivePromotion(t, server.Root, server.BootMover, server.efi, "generation-live")
}

func TestConfigApplyBaseLoadsRetainedEndpointAdvertiser(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	writeRetainedEndpointAdvertiserArtifact(t, server.Root)
	base, err := configApplyBase(server.Root, "node-a", "generation-next", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if base.EndpointAdvertiserSysext == nil || base.EndpointAdvertiserSysext.Name != "endpoint-advertiser" || base.EndpointAdvertiserSysext.Path != installer.EndpointAdvertiserArtifactPath {
		t.Fatalf("retained endpoint advertiser = %#v", base.EndpointAdvertiserSysext)
	}
}

func TestConfigApplyBasePrefersActiveKubeadmConfext(t *testing.T) {
	root := t.TempDir()
	writeConfigApplyBaseState(t, root)
	const ref = "control-plane-profiled"
	writeConfigApplyManifestWithKubeadmRef(t, root, ref)
	writeStoredKubeadmConfig(t, root, ref)
	generationDir, err := generation.GenerationDir(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(generationDir, "confext", "etc", "katl", "kubeadm", ref)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	const active = "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nmaxPods: 120\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(active), 0o644); err != nil {
		t.Fatal(err)
	}

	base, err := configApplyBase(root, "node-a", "generation-next", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(base.KubeadmConfigs[ref].Config.Content); got != active {
		t.Fatalf("active config = %q, want %q", got, active)
	}
}

func TestConfigApplyBasePrefersDesiredKubeadmInput(t *testing.T) {
	root := t.TempDir()
	writeConfigApplyBaseState(t, root)
	const ref = "control-plane"
	writeConfigApplyManifestWithKubeadmRef(t, root, ref)
	confextDir := filepath.Join(root, "var/lib/katl/generations/generation-0/confext/etc/katl/kubeadm", ref)
	if err := os.MkdirAll(confextDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runtimeRendered := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\ncontrolPlaneEndpoint: api.katl.test:6443\n"
	if err := os.WriteFile(filepath.Join(confextDir, "config.yaml"), []byte(runtimeRendered), 0o644); err != nil {
		t.Fatal(err)
	}
	desired := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\n"
	plan, err := kubeadmconfig.PlanFromRenderedFiles(ref, []kubeadmconfig.File{{
		RenderPath: "/etc/katl/kubeadm/control-plane/config.yaml",
		Content:    []byte(desired),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := configapply.WriteGenerationKubeadmConfig(root, "generation-0", testNodeInput(t, plan)); err != nil {
		t.Fatal(err)
	}

	base, err := configApplyBase(root, "node-a", "generation-next", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(base.KubeadmConfigs[ref].Config.Content); got != desired {
		t.Fatalf("active desired config = %q, want %q", got, desired)
	}
}

func TestSubmitOperationAutoConfigApplyRejectsOperationKindMismatch(t *testing.T) {
	for _, tt := range []struct {
		name          string
		operationKind string
		configYAML    string
		wantMode      string
	}{
		{
			name:          "stage request cannot live apply",
			operationKind: OperationKindGenerationStage,
			configYAML:    configApplyLiveYAML(),
			wantMode:      generation.ApplyModeLive,
		},
		{
			name:          "apply request cannot stage",
			operationKind: OperationKindGenerationApply,
			configYAML:    configApplyYAML(generation.ApplyModeNextBoot),
			wantMode:      generation.ApplyModeNextBoot,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := newTestServer(t)
			writeConfigApplyBaseState(t, server.Root)
			server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error {
				t.Fatal("dispatcher should not run for operation kind mismatch")
				return nil
			})

			_, err := server.SubmitOperation(context.Background(), &agentapi.SubmitOperationRequest{
				ApiVersion:      APIVersion,
				Kind:            RequestKind,
				ClientRequestId: "req-auto-mismatch-" + strings.ReplaceAll(tt.name, " ", "-"),
				OperationKind:   tt.operationKind,
				Actor:           "test-actor",
				ConfigApply: &agentapi.ConfigApplyOperationRequest{
					CandidateGenerationId: "generation-auto-mismatch",
					ApplyMode:             generation.ApplyModeAuto,
					ConfigYaml:            tt.configYAML,
				},
			})
			if err == nil || !strings.Contains(err.Error(), "does not match accepted applyMode "+strconv.Quote(tt.wantMode)) {
				t.Fatalf("SubmitOperation() error = %v, want operation kind mismatch for %s", err, tt.wantMode)
			}
			if entries, err := os.ReadDir(server.Store.Root); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			} else if len(entries) != 0 {
				t.Fatalf("operation store entries = %d, want no record for operation kind mismatch", len(entries))
			}
		})
	}
}

func TestSubmitOperationAutoConfigApplyRunsAcceptedLivePath(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	runner := &fakeConfigApplyRunner{}
	activator := &fakeConfigApplyActivator{}
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = runner
	executor.ConfigApplyActivator = activator
	executor.BootMover = server.BootMover
	server.Dispatcher = executor

	accepted, err := server.SubmitOperation(context.Background(), &agentapi.SubmitOperationRequest{
		ApiVersion:      APIVersion,
		Kind:            RequestKind,
		ClientRequestId: "req-auto-live-generation",
		OperationKind:   OperationKindGenerationApply,
		Actor:           "test-actor",
		ConfigApply: &agentapi.ConfigApplyOperationRequest{
			CandidateGenerationId: "generation-auto-live",
			ApplyMode:             generation.ApplyModeAuto,
			ConfigYaml:            configApplyLiveYAML(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.ConfigApplyPhase != generation.ConfigApplyPhaseActive {
		t.Fatalf("record = %+v, want successful auto->live config apply", record)
	}
	if record.ConfigApplyRequest == nil || record.ConfigApplyRequest.ApplyMode != generation.ApplyModeAuto {
		t.Fatalf("config apply request = %+v", record.ConfigApplyRequest)
	}
	status, err := generation.ReadConfigApplyStatus(filepath.Join(server.Root, "var/lib/katl/generations/generation-auto-live/config-apply-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if status.RequestedApplyMode != generation.ApplyModeAuto || status.AcceptedApplyMode != generation.ApplyModeLive {
		t.Fatalf("config apply status = %#v, want requested auto accepted live", status)
	}
	if activator.activated == "" || runner.calls == 0 {
		t.Fatalf("live dependencies activated=%q runner calls=%d, want both used", activator.activated, runner.calls)
	}
}

func TestApplyGenerationLiveLoadsInstalledKubeadmInputs(t *testing.T) {
	server := newTestServer(t)
	writeCleanGenerationZeroState(t, server.Root)
	writeKernelParameter(t, server.Root, "net.ipv4.ip_forward", "0")
	writeConfigApplyManifestWithKubeadmRef(t, server.Root, "control-plane")
	writeStoredKubeadmConfig(t, server.Root, "control-plane")
	writeInstalledClusterIntent(t, server.Root, "v1.35.0", "/var/lib/katl/artifacts/katlos-image/katl-kubernetes.raw")
	runner := &fakeConfigApplyRunner{}
	activator := &fakeConfigApplyActivator{}
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = runner
	executor.ConfigApplyActivator = activator
	executor.BootMover = server.BootMover
	server.Dispatcher = executor

	accepted, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion:            APIVersion,
		Kind:                  "GenerationApplyRequest",
		ClientRequestId:       "req-live-generation-kubeadm",
		Actor:                 "test-actor",
		CandidateGenerationId: "generation-live-kubeadm",
		ConfigYaml:            configApplyLiveYAML(),
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.ConfigApplyPhase != generation.ConfigApplyPhaseActive {
		t.Fatalf("record = %+v, want successful live config apply", record)
	}
	if runner.calls == 0 || activator.activated == "" {
		t.Fatalf("live dependencies activated=%q runner calls=%d, want both used", activator.activated, runner.calls)
	}
	nodeMetadata, err := os.ReadFile(filepath.Join(server.Root, "var/lib/katl/generations/generation-live-kubeadm/confext/etc/katl/node.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nodeMetadata), `"payloadVersion": "v1.35.0"`) || !strings.Contains(string(nodeMetadata), `"activationPath": "/run/extensions/katl-kubernetes.raw"`) {
		t.Fatalf("node metadata = %s, want installed Kubernetes selection", nodeMetadata)
	}
}

func TestApplyGenerationLiveFailureRecordsRollbackState(t *testing.T) {
	for _, network := range []bool{false, true} {
		t.Run(fmt.Sprintf("network=%t", network), func(t *testing.T) {
			configYAML := configApplyLiveYAML()
			wantResult := operation.ResultFailedRolledBack
			wantGuidance := "correct the rejected configuration and retry"
			if network {
				configYAML += `            - path: /etc/systemd/network/30-rollback.netdev
              content: |
                [NetDev]
                Name=rollback0
                Kind=dummy
`
				wantResult = operation.ResultFailedNeedsRepair
				wantGuidance = "running networking may differ; inspect the network"
			}

			server := newTestServer(t)
			writeConfigApplyBaseState(t, server.Root)
			var acceptedRecord operation.OperationRecord
			server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
				acceptedRecord = record
				return nil
			})
			accepted, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
				ApiVersion:            APIVersion,
				Kind:                  "GenerationApplyRequest",
				ClientRequestId:       "req-live-generation-fail",
				Actor:                 "test-actor",
				CandidateGenerationId: "generation-live-fail",
				ConfigYaml:            configYAML,
			})
			if err != nil {
				t.Fatal(err)
			}
			runner := &fakeConfigApplyRunner{
				exitStatus: 1,
				stderr:     "sysctl apply failed",
				failName:   "sysctl-apply-net.ipv4.ip_forward",
			}
			if network {
				runner.failName = "networkd-reload"
				runner.stderr = "network reload partially failed"
			}

			activator := &fakeConfigApplyActivator{}
			executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
			executor.Async = false
			executor.ConfigApplyRunner = runner
			executor.ConfigApplyActivator = activator
			if err := executor.Execute(context.Background(), acceptedRecord); err == nil {
				t.Fatal("Execute() error = nil, want live action failure")
			}
			record, err := server.Store.Read(accepted.OperationId)
			if err != nil {
				t.Fatal(err)
			}
			if !record.Terminal || record.Result != wantResult || record.RecoveryRequired != network || !record.ExternalMutationStarted {
				t.Fatalf("record = %+v, want terminal rollback with result %s and recovery required %t", record, wantResult, network)
			}
			if network && !strings.Contains(record.FailureReason, "network reload partially failed") {
				t.Fatalf("failure did not reach network reload: %s", record.FailureReason)
			}
			if record.ActivationState != operation.ActivationStateRolledBack || record.ConfigApplyPhase != generation.ConfigApplyPhaseRolledBack {
				t.Fatalf("activation/config phase = %q/%q, want rolled-back/rolled-back", record.ActivationState, record.ConfigApplyPhase)
			}
			if len(record.Invocations) != 1 || record.Invocations[0].CompletedAt == nil || record.Invocations[0].Result != wantResult {
				t.Fatalf("invocations = %+v, want completed rolled-back live config apply invocation", record.Invocations)
			}
			if record.HostRollback != "generation-0" || !strings.Contains(record.NextAction, wantGuidance) {
				t.Fatalf("rollback/next action = %q/%q", record.HostRollback, record.NextAction)
			}
			if activator.rollbackTarget != "generation-0" {
				t.Fatalf("rollback target = %q, want generation-0", activator.rollbackTarget)
			}
			_, candidateStatus, err := generation.ReadGeneration(server.Root, "generation-live-fail")
			if err != nil {
				t.Fatal(err)
			}
			if candidateStatus.CommitState != generation.CommitStateAbandoned {
				t.Fatalf("rolled-back candidate commit state = %q", candidateStatus.CommitState)
			}
			if _, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
				ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "retry-after-live-rollback",
				Actor: "test-actor", CandidateGenerationId: "generation-live-retry", ConfigYaml: configApplyLiveYAML(),
			}); err != nil {
				t.Fatalf("retry after successful rollback: %v", err)
			}
		})
	}
}

func TestStageGenerationRejectsExistingCandidateBeforeRecord(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})

	_, err := server.StageGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion:            APIVersion,
		Kind:                  "GenerationApplyRequest",
		ClientRequestId:       "req-duplicate-generation",
		Actor:                 "test-actor",
		CandidateGenerationId: "generation-0",
		ConfigYaml:            configApplyYAML(generation.ApplyModeNextBoot),
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("StageGeneration error = %v, want existing candidate FailedPrecondition", err)
	}
	if dispatched.Load() != 0 {
		t.Fatalf("dispatcher calls = %d, want none", dispatched.Load())
	}
	if entries, err := os.ReadDir(server.Store.Root); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("operation store entries = %d, want no record for duplicate candidate", len(entries))
	}
}

func TestNodeStatusAdvertisesControlPlaneJoin(t *testing.T) {
	server := newTestServer(t)
	server.SupportedOperationKinds = []string{"bootstrap-init", "bootstrap-join-control-plane", "bootstrap-join-worker"}

	status, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"bootstrap-init", "bootstrap-join-control-plane", "bootstrap-join-worker"} {
		if !contains(status.SupportedOperationKinds, want) {
			t.Fatalf("supported operation kinds = %#v, missing %s", status.SupportedOperationKinds, want)
		}
	}
}

func TestSubmitOperationAcceptsControlPlaneJoin(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	writeStoredKubeadmConfig(t, server.Root, "default")
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})
	req := submitRequest("req-control-plane-join")
	req.OperationKind = "bootstrap-join-control-plane"
	req.Bootstrap.JoinMaterialRef = "opaque-control-plane-join-ref"
	req.Bootstrap.WorkerJoinMaterial = validControlPlaneJoinMaterial()

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatcher calls = %d, want 1", dispatched.Load())
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.OperationKind != "bootstrap-join-control-plane" || record.Scope != "kubeadm-state" {
		t.Fatalf("record = %+v", record)
	}
	if record.ExecutorPlan == nil || record.ExecutorPlan.Phase != "kubeadm-join-control-plane" {
		t.Fatalf("executor plan = %+v", record.ExecutorPlan)
	}
	if record.BootstrapRequest == nil || record.BootstrapRequest.JoinMaterialDigest == "" || record.BootstrapRequest.TemporaryJoinConfigPath == "" {
		t.Fatalf("bootstrap metadata = %+v", record.BootstrapRequest)
	}
	if _, err := os.Stat(filepath.Join(server.Root, "run/katl/bootstrap-join", accepted.OperationId, "config.yaml")); err != nil {
		t.Fatalf("temporary join config: %v", err)
	}
}

func TestSubmitOperationRejectsDigestMismatch(t *testing.T) {
	server := newTestServer(t)
	req := submitRequest("req-digest")
	req.RequestDigest = strings.Repeat("1", 64)

	_, err := server.SubmitOperation(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("SubmitOperation error = %v, want InvalidArgument", err)
	}
}

func TestSubmitOperationIdempotentClientRequest(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})
	req := submitRequest("req-idempotent")

	first, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := server.SubmitOperation(context.Background(), submitRequest("req-idempotent"))
	if err != nil {
		t.Fatal(err)
	}
	if first.OperationId != second.OperationId || first.RequestDigest != second.RequestDigest {
		t.Fatalf("idempotent response changed: first=%+v second=%+v", first, second)
	}

	different := submitRequest("req-idempotent")
	different.Actor = "other-actor"
	_, err = server.SubmitOperation(context.Background(), different)
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("SubmitOperation with reused client request = %v, want AlreadyExists", err)
	}
}

func TestSubmitOperationRejectsConflictingLocks(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})
	if _, err := server.SubmitOperation(context.Background(), submitRequest("req-first")); err != nil {
		t.Fatal(err)
	}

	_, err := server.SubmitOperation(context.Background(), submitRequest("req-second"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("SubmitOperation conflict = %v, want FailedPrecondition", err)
	}
}

func TestSubmitOperationRecordsWorkerJoinMaterializationFailureBeforeDispatch(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "worker")
	writeTestFile(t, filepath.Join(server.Root, "run/katl/bootstrap-join"), "blocked")
	var dispatched atomic.Int32
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		dispatched.Add(1)
		return nil
	})
	req := submitRequest("req-worker-material-failure")
	req.OperationKind = "bootstrap-join-worker"
	req.Bootstrap.SystemRole = "worker"
	req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
	req.Bootstrap.WorkerJoinMaterial.DiscoveryKubeconfig = []byte("token: discovery-secret-must-not-persist\n")

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if dispatched.Load() != 0 {
		t.Fatalf("dispatcher calls = %d, want none for terminal materialization failure", dispatched.Load())
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultFailedNeedsRepair || !record.RecoveryRequired || record.ExternalMutationStarted {
		t.Fatalf("record = %+v, want terminal pre-mutation materialization failure", record)
	}
	if record.BootstrapRequest == nil || record.BootstrapRequest.JoinMaterialDigest == "" || record.BootstrapRequest.TemporaryJoinConfigPath == "" {
		t.Fatalf("bootstrap metadata = %+v, want non-secret join material metadata", record.BootstrapRequest)
	}
	if _, err := os.Lstat(filepath.Join(server.Root, "run/katl/bootstrap-join", accepted.OperationId, "config.yaml")); err == nil {
		t.Fatalf("temporary join config exists after failed materialization: %v", err)
	}
}

func TestSubmitOperationDoesNotPersistRawWorkerJoinMaterial(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "worker")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})
	req := submitRequest("req-worker-material-no-persist")
	req.OperationKind = "bootstrap-join-worker"
	req.Bootstrap.SystemRole = "worker"
	req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	operationDir := filepath.Join(server.Store.Root, accepted.OperationId)
	err = filepath.WalkDir(operationDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "abcdef.0123456789abcdef") || strings.Contains(string(data), "discovery-secret-must-not-persist") {
			return fmt.Errorf("%s contains raw join credentials", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSubmitOperationSerializesConcurrentConflicts(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := server.SubmitOperation(context.Background(), submitRequest(fmt.Sprintf("req-race-%d", i)))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)

	var accepted, conflicted int
	for err := range errs {
		switch status.Code(err) {
		case codes.OK:
			accepted++
		case codes.FailedPrecondition:
			conflicted++
		default:
			t.Fatalf("unexpected SubmitOperation error: %v", err)
		}
	}
	if accepted != 1 || conflicted != 1 {
		t.Fatalf("accepted=%d conflicted=%d, want 1/1", accepted, conflicted)
	}
}

func TestSubmitOperationWithoutDispatcherRejectsBeforeRecord(t *testing.T) {
	server := newTestServer(t)

	_, err := server.SubmitOperation(context.Background(), submitRequest("req-no-dispatcher"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("SubmitOperation error = %v, want FailedPrecondition", err)
	}
	ids, err := server.Store.OperationIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("operation ids = %v, want none", ids)
	}
}

func TestDryRunDoesNotRequireDispatcher(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	req := submitRequest("req-dry-run-no-dispatcher")
	req.DryRun = true

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if accepted.OperationId != "" || accepted.InitialStatus.Phase != "dry-run" {
		t.Fatalf("dry run response = %+v", accepted)
	}
	nodeStatus, err := server.GetNodeStatus(context.Background(), &agentapi.GetNodeStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if nodeStatus.OperationLockHeld || len(nodeStatus.ActiveOperationIds) != 0 {
		t.Fatalf("node status = %+v, want no active lock after terminal dispatch failure", nodeStatus)
	}
}

func TestSubmitOperationValidatesRequestBodyAndUnsupportedExpectations(t *testing.T) {
	server := newTestServer(t)
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})

	tests := []struct {
		name string
		edit func(*agentapi.SubmitOperationRequest)
	}{
		{name: "missing body", edit: func(req *agentapi.SubmitOperationRequest) { req.Bootstrap = nil }},
		{name: "missing inventory node", edit: func(req *agentapi.SubmitOperationRequest) { req.Bootstrap.InventoryNodeName = "" }},
		{name: "bad role", edit: func(req *agentapi.SubmitOperationRequest) { req.Bootstrap.SystemRole = "database" }},
		{name: "worker role for init", edit: func(req *agentapi.SubmitOperationRequest) { req.Bootstrap.SystemRole = "worker" }},
		{name: "partial bundle ref", edit: func(req *agentapi.SubmitOperationRequest) {
			req.Bootstrap.KubernetesBundleSource = "https://artifacts.example.test/kubernetes"
		}},
		{name: "non https bundle source", edit: func(req *agentapi.SubmitOperationRequest) {
			req.Bootstrap.KubernetesBundleSource = "http://artifacts.example.test/kubernetes"
			req.Bootstrap.KubernetesBundleRef = req.Bootstrap.KubernetesPayloadVersion + "@sha256:" + strings.Repeat("a", 64)
		}},
		{name: "bundle version mismatch", edit: func(req *agentapi.SubmitOperationRequest) {
			req.Bootstrap.KubernetesBundleSource = "https://artifacts.example.test/kubernetes"
			req.Bootstrap.KubernetesBundleRef = "v1.36.1@sha256:" + strings.Repeat("a", 64)
		}},
		{name: "bad expected generation", edit: func(req *agentapi.SubmitOperationRequest) { req.ExpectedCurrentGenerationId = "../gen-1" }},
		{name: "bad expected cluster intent", edit: func(req *agentapi.SubmitOperationRequest) { req.ExpectedClusterIntentDigest = "not-a-digest" }},
		{name: "bad timeout", edit: func(req *agentapi.SubmitOperationRequest) { req.OperationTimeout = "-1s" }},
		{name: "too large timeout", edit: func(req *agentapi.SubmitOperationRequest) { req.OperationTimeout = "26m" }},
		{name: "raw worker join material", edit: func(req *agentapi.SubmitOperationRequest) {
			req.OperationKind = "bootstrap-join-worker"
			req.Bootstrap.SystemRole = "worker"
			req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
			req.Bootstrap.JoinMaterialRef = "kubeadm join api.katl.test:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		}},
		{name: "missing worker join material", edit: func(req *agentapi.SubmitOperationRequest) {
			req.OperationKind = "bootstrap-join-worker"
			req.Bootstrap.SystemRole = "worker"
		}},
		{name: "expired worker join material", edit: func(req *agentapi.SubmitOperationRequest) {
			req.OperationKind = "bootstrap-join-worker"
			req.Bootstrap.SystemRole = "worker"
			req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
			req.Bootstrap.WorkerJoinMaterial.ExpiresAt = "2026-06-15T11:59:59Z"
		}},
		{name: "bare control-plane certificate key", edit: func(req *agentapi.SubmitOperationRequest) {
			req.OperationKind = "bootstrap-join-control-plane"
			req.Bootstrap.SystemRole = "control-plane"
			req.Bootstrap.JoinMaterialRef = "opaque-control-plane-join-ref"
			req.Bootstrap.WorkerJoinMaterial = validControlPlaneJoinMaterial()
			req.Bootstrap.WorkerJoinMaterial.JoinArgv = append(validWorkerJoinMaterial().JoinArgv, "--control-plane", "--certificate-key")
		}},
		{name: "empty control-plane certificate key", edit: func(req *agentapi.SubmitOperationRequest) {
			req.OperationKind = "bootstrap-join-control-plane"
			req.Bootstrap.SystemRole = "control-plane"
			req.Bootstrap.JoinMaterialRef = "opaque-control-plane-join-ref"
			req.Bootstrap.WorkerJoinMaterial = validControlPlaneJoinMaterial()
			req.Bootstrap.WorkerJoinMaterial.JoinArgv = append(validWorkerJoinMaterial().JoinArgv, "--control-plane", "--certificate-key=")
		}},
		{name: "flag control-plane certificate key", edit: func(req *agentapi.SubmitOperationRequest) {
			req.OperationKind = "bootstrap-join-control-plane"
			req.Bootstrap.SystemRole = "control-plane"
			req.Bootstrap.JoinMaterialRef = "opaque-control-plane-join-ref"
			req.Bootstrap.WorkerJoinMaterial = validControlPlaneJoinMaterial()
			req.Bootstrap.WorkerJoinMaterial.JoinArgv = append(validWorkerJoinMaterial().JoinArgv, "--control-plane", "--certificate-key", "--skip-certificate-key-print")
		}},
		{name: "malformed control-plane certificate key", edit: func(req *agentapi.SubmitOperationRequest) {
			req.OperationKind = "bootstrap-join-control-plane"
			req.Bootstrap.SystemRole = "control-plane"
			req.Bootstrap.JoinMaterialRef = "opaque-control-plane-join-ref"
			req.Bootstrap.WorkerJoinMaterial = validControlPlaneJoinMaterial()
			req.Bootstrap.WorkerJoinMaterial.JoinArgv = append(validWorkerJoinMaterial().JoinArgv, "--control-plane", "--certificate-key", strings.Repeat("x", 64))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := submitRequest("req-" + strings.ReplaceAll(tt.name, " ", "-"))
			tt.edit(req)
			_, err := server.SubmitOperation(context.Background(), req)
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("SubmitOperation error = %v, want InvalidArgument", err)
			}
		})
	}
}

func TestSubmitOperationRecordsControlPlaneJoinMaterializationNextAction(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	writeTestFile(t, filepath.Join(server.Root, "run/katl/bootstrap-join"), "blocked")
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error {
		t.Fatal("dispatcher called after materialization failure")
		return nil
	})
	req := submitRequest("req-control-plane-materialization-fails")
	req.OperationKind = "bootstrap-join-control-plane"
	req.Bootstrap.SystemRole = "control-plane"
	req.Bootstrap.JoinMaterialRef = "opaque-control-plane-join-ref"
	req.Bootstrap.WorkerJoinMaterial = validControlPlaneJoinMaterial()

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatalf("SubmitOperation error = %v", err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.Result != operation.ResultFailedNeedsRepair || !record.RecoveryRequired || !record.Terminal {
		t.Fatalf("record = %+v, want terminal repair-required failure", record)
	}
	if !strings.Contains(record.NextAction, "control-plane join operation") {
		t.Fatalf("NextAction = %q, want control-plane join guidance", record.NextAction)
	}
}

func validWorkerJoinMaterial() *agentapi.WorkerJoinMaterial {
	return &agentapi.WorkerJoinMaterial{
		JoinArgv: []string{
			"kubeadm",
			"join",
			"api.katl.test:6443",
			"--token",
			"abcdef.0123456789abcdef",
			"--discovery-token-ca-cert-hash",
			"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		ExpiresAt: "2026-06-15T13:00:00Z",
	}
}

func validControlPlaneJoinMaterial() *agentapi.WorkerJoinMaterial {
	material := validWorkerJoinMaterial()
	material.JoinArgv = append(material.JoinArgv, "--control-plane", "--certificate-key", strings.Repeat("a", 64))
	return material
}

func TestCreateWorkerJoinMaterialRunsKubeadmTokenCreate(t *testing.T) {
	server := newTestServer(t)
	writeJoinMaterialAdminKubeconfig(t, server.Server)
	var calls [][]string
	server.RunJoinMaterial = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		calls = append(calls, append([]string(nil), argv...))
		return ToolResult{
			Stdout: []byte("kubeadm join api.katl.test:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"),
		}
	}

	response, err := server.CreateWorkerJoinMaterial(context.Background(), createWorkerJoinMaterialRequest())
	if err != nil {
		t.Fatal(err)
	}
	wantArgv := []string{"/usr/bin/kubeadm", "token", "create", "--print-join-command", "--ttl", "30m0s", "--kubeconfig", "/etc/kubernetes/admin.conf"}
	if !reflect.DeepEqual(calls, [][]string{wantArgv}) {
		t.Fatalf("RunJoinMaterial calls = %#v, want %#v", calls, [][]string{wantArgv})
	}
	if response.MaterialRef != "operation:bootstrap-init-1/worker:worker-1" || response.CreatedAt != "2026-06-15T12:00:00Z" {
		t.Fatalf("response metadata = %+v", response)
	}
	material := response.GetWorkerJoinMaterial()
	if material.GetExpiresAt() != "2026-06-15T12:30:00Z" {
		t.Fatalf("expiresAt = %q, want default ttl expiry", material.GetExpiresAt())
	}
	if !reflect.DeepEqual(material.GetJoinArgv(), []string{
		"kubeadm",
		"join",
		"api.katl.test:6443",
		"--token",
		"abcdef.0123456789abcdef",
		"--discovery-token-ca-cert-hash",
		"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}) {
		t.Fatalf("join argv = %#v", material.GetJoinArgv())
	}
	discovery := string(material.GetDiscoveryKubeconfig())
	for _, want := range []string{"server: https://api.katl.test:6443", "certificate-authority-data: ca-data", "token: abcdef.0123456789abcdef"} {
		if !strings.Contains(discovery, want) {
			t.Fatalf("discovery kubeconfig = %q, want %q", discovery, want)
		}
	}
	for _, secret := range []string{"client-certificate-data", "client-key-data"} {
		if strings.Contains(discovery, secret) {
			t.Fatalf("discovery kubeconfig exposed %s", secret)
		}
	}
}

func TestCreateWorkerJoinMaterialRejectsActiveOperationLock(t *testing.T) {
	server := newTestServer(t)
	createAgentOperation(t, server.Store, "bootstrap-init-active")
	server.RunJoinMaterial = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		t.Fatal("RunJoinMaterial called despite active operation lock")
		return ToolResult{}
	}

	_, err := server.CreateWorkerJoinMaterial(context.Background(), createWorkerJoinMaterialRequest())
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "active operation bootstrap-init-active") {
		t.Fatalf("CreateWorkerJoinMaterial error = %v, want active lock failed precondition", err)
	}
}

func TestCreateWorkerJoinMaterialSerializesWithSubmitOperation(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	writeJoinMaterialAdminKubeconfig(t, server.Server)
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})
	started := make(chan struct{})
	release := make(chan struct{})
	server.RunJoinMaterial = func(ctx context.Context, argv []string, startedPID func(int)) ToolResult {
		close(started)
		<-release
		return ToolResult{
			Stdout: []byte("kubeadm join api.katl.test:6443 --token abcdef.0123456789abcdef --discovery-token-ca-cert-hash sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"),
		}
	}

	createDone := make(chan error, 1)
	go func() {
		_, err := server.CreateWorkerJoinMaterial(context.Background(), createWorkerJoinMaterialRequest())
		createDone <- err
	}()
	select {
	case <-started:
	case err := <-createDone:
		t.Fatalf("CreateWorkerJoinMaterial returned before runner started: %v", err)
	case <-time.After(time.Second):
		t.Fatal("CreateWorkerJoinMaterial did not start runner")
	}

	submitDone := make(chan error, 1)
	go func() {
		_, err := server.SubmitOperation(context.Background(), submitRequest("req-submit-during-material"))
		submitDone <- err
	}()
	select {
	case err := <-submitDone:
		t.Fatalf("SubmitOperation completed while worker join material was minting: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-createDone; err != nil {
		t.Fatalf("CreateWorkerJoinMaterial error = %v", err)
	}
	if err := <-submitDone; err != nil {
		t.Fatalf("SubmitOperation error after material minting finished = %v", err)
	}
}

func writeJoinMaterialAdminKubeconfig(t *testing.T, server *Server) {
	t.Helper()
	writeTestFile(t, filepath.Join(server.Root, "etc/kubernetes/admin.conf"), `apiVersion: v1
kind: Config
clusters:
  - name: kubernetes
    cluster:
      certificate-authority-data: ca-data
      server: https://api.katl.test:6443
contexts:
  - name: admin
    context:
      cluster: kubernetes
      user: admin
current-context: admin
users:
  - name: admin
    user:
      client-certificate-data: cert-data
      client-key-data: key-data
`)
}

func TestCreateWorkerJoinMaterialRedactsKubeadmFailure(t *testing.T) {
	server := newTestServer(t)
	secret := "abcdef.0123456789abcdef"
	server.RunJoinMaterial = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{
			Stderr:     []byte("failed to create token " + secret),
			ExitStatus: 1,
		}
	}

	_, err := server.CreateWorkerJoinMaterial(context.Background(), createWorkerJoinMaterialRequest())
	if status.Code(err) != codes.FailedPrecondition || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[REDACTED BOOTSTRAP TOKEN]") {
		t.Fatalf("CreateWorkerJoinMaterial error = %v, want redacted failed precondition", err)
	}
}

func createWorkerJoinMaterialRequest() *agentapi.CreateWorkerJoinMaterialRequest {
	return &agentapi.CreateWorkerJoinMaterialRequest{
		ApiVersion:                APIVersion,
		Kind:                      WorkerJoinMaterialRequestKind,
		Actor:                     "test-actor",
		ExpectedEnrollmentId:      testEnrollmentID,
		ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId:         testMachineID,
		RequestRef:                "operation:bootstrap-init-1/worker:worker-1",
	}
}

func TestSubmitOperationAcceptsExpectedGenerationAndIntentConstraints(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})
	_, intentDigest, err := installer.ReadClusterIntent(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	req := submitRequest("req-constraints")
	req.ExpectedCurrentGenerationId = "0"
	req.ExpectedClusterIntentDigest = intentDigest
	req.Bootstrap.CandidateGenerationId = "generation-1"

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.ExpectedCurrentGenerationID != "0" ||
		record.PreviousGenerationID != "0" ||
		record.HostRollback != "0" ||
		record.ExpectedClusterIntentDigest != req.ExpectedClusterIntentDigest ||
		record.CandidateGenerationID != "generation-1" {
		t.Fatalf("record constraints = %+v", record)
	}

	staleGeneration := submitRequest("req-stale-generation")
	staleGeneration.ExpectedCurrentGenerationId = "generation-stale"
	_, err = server.SubmitOperation(context.Background(), staleGeneration)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("stale expected generation error = %v, want FailedPrecondition", err)
	}

	staleIntent := submitRequest("req-stale-intent")
	staleIntent.ExpectedClusterIntentDigest = "sha256:" + strings.Repeat("0", 64)
	_, err = server.SubmitOperation(context.Background(), staleIntent)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("stale expected cluster intent error = %v, want FailedPrecondition", err)
	}
}

func TestSubmitOperationDispatchFailureIsRedactedAndTerminal(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return errors.New("dispatch failed")
	})

	accepted, err := server.SubmitOperation(context.Background(), submitRequest("req-dispatch-fail"))
	if err != nil {
		t.Fatal(err)
	}
	status := accepted.InitialStatus
	if !status.Terminal || status.Phase != "dispatch-failed" || !status.RecoveryRequired {
		t.Fatalf("status = %+v, want terminal recovery-required failure", status)
	}
	if status.FailureReason != "dispatch failed" {
		t.Fatalf("failure reason = %q, want dispatcher error", status.FailureReason)
	}
}

func TestSubmitOperationDispatchFailureRemovesStagedKubernetesIdentity(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(context.Context, operation.OperationRecord) error {
		return errors.New("dispatch failed")
	})
	bundle, err := kubernetesidentity.Generate(kubernetesidentity.GenerateOptions{ClusterName: "homelab", Now: server.clock()})
	if err != nil {
		t.Fatal(err)
	}
	data, err := kubernetesidentity.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	info, err := kubernetesidentity.Validate(bundle, server.clock())
	if err != nil {
		t.Fatal(err)
	}
	request := submitRequest("req-dispatch-fail-identity")
	request.Bootstrap.KubernetesIdentity = data
	request.Bootstrap.KubernetesIdentityFingerprint = info.Fingerprint

	accepted, err := server.SubmitOperation(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if !accepted.GetInitialStatus().GetTerminal() || accepted.GetInitialStatus().GetPhase() != "dispatch-failed" {
		t.Fatalf("status = %+v", accepted.GetInitialStatus())
	}
	if _, err := os.Stat(kubernetesIdentityStagingPath(server.Store.Root, accepted.OperationId)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged Kubernetes identity after dispatch failure: %v", err)
	}
}

func TestDryRunDoesNotCreateRecord(t *testing.T) {
	server := newTestServer(t)
	req := submitRequest("req-dry-run")
	req.DryRun = true

	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if accepted.OperationId != "" || accepted.InitialStatus.Phase != "dry-run" {
		t.Fatalf("dry run response = %+v", accepted)
	}
	ids, err := server.Store.OperationIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 {
		t.Fatalf("operation ids = %v, want none", ids)
	}
}

func TestGetOperationChecksDigest(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		return nil
	})
	accepted, err := server.SubmitOperation(context.Background(), submitRequest("req-get"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = server.GetOperation(context.Background(), &agentapi.GetOperationRequest{
		OperationId:           accepted.OperationId,
		ExpectedRequestDigest: strings.Repeat("2", 64),
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("GetOperation error = %v, want FailedPrecondition", err)
	}
	got, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{
		OperationId:           accepted.OperationId,
		ExpectedRequestDigest: accepted.RequestDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.OperationId != accepted.OperationId {
		t.Fatalf("operation id = %q, want %q", got.OperationId, accepted.OperationId)
	}
}

func TestGetOperationHonorsDiagnosticsMode(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-diagnostics")
	if _, err := server.Store.AddDiagnosticArtifact(record.OperationID, "stderr", []byte("redacted output\n"), server.Now()); err != nil {
		t.Fatal(err)
	}

	normal, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: record.OperationID, IncludeDiagnostics: "normal"})
	if err != nil {
		t.Fatal(err)
	}
	if len(normal.Diagnostics) != 0 {
		t.Fatalf("normal diagnostics = %+v, want none", normal.Diagnostics)
	}
	verbose, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: record.OperationID, IncludeDiagnostics: "verbose"})
	if err != nil {
		t.Fatal(err)
	}
	if len(verbose.Diagnostics) != 1 || !verbose.Diagnostics[0].Redacted {
		t.Fatalf("verbose diagnostics = %+v", verbose.Diagnostics)
	}
	_, err = server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: record.OperationID, IncludeDiagnostics: "everything"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("GetOperation invalid diagnostics = %v, want InvalidArgument", err)
	}
}

func TestGetOperationCanReturnBootstrapKubeconfigOutput(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-kubeconfig")
	completedAt := server.Now()
	record, err := server.Store.Update(record.OperationID, "complete", "terminal", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.Terminal = true
		record.Result = operation.ResultSucceeded
		record.CompletedAt = &completedAt
		return record, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: ca-data
  name: kubernetes
users:
- name: kubernetes-admin
  user:
    client-certificate-data: cert-data
    client-key-data: key-data
`
	if err := os.MkdirAll(filepath.Join(server.Root, "etc/kubernetes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(server.Root, "etc/kubernetes/admin.conf"), []byte(kubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}

	normal, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: record.OperationID})
	if err != nil {
		t.Fatal(err)
	}
	if normal.AdminKubeconfig != "" {
		t.Fatalf("normal admin kubeconfig = %q, want empty", normal.AdminKubeconfig)
	}
	output, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{
		OperationId:        record.OperationID,
		IncludeDiagnostics: "bootstrap-output",
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.AdminKubeconfig != kubeconfig {
		t.Fatalf("admin kubeconfig = %q, want fixture", output.AdminKubeconfig)
	}
}

func TestWatchOperationWaitsForJournalUpdate(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-watch")
	stream := newWatchStream(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- server.WatchOperation(&agentapi.WatchOperationRequest{
			OperationId:     record.OperationID,
			AfterJournalSeq: int32(record.LatestJournalSeq),
			WatchTimeout:    "2s",
		}, stream)
	}()

	time.Sleep(50 * time.Millisecond)
	_, err := server.Store.Update(record.OperationID, "advance", "phase", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		completedAt := server.Now()
		record.Phase = "post-kubeadm-health"
		record.PostKubeadmHealthState = operation.PostKubeadmHealthRunning
		record.Terminal = true
		record.Result = operation.ResultSucceeded
		record.CompletedAt = &completedAt
		return record, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WatchOperation did not return after journal update")
	}
	if len(stream.events) != 1 || stream.events[0].JournalSeq <= int32(record.LatestJournalSeq) || stream.events[0].Status.PostKubeadmHealthState != operation.PostKubeadmHealthRunning {
		t.Fatalf("events = %+v", stream.events)
	}
	if stream.events[0].EventType != "phase" {
		t.Fatalf("event type = %q, want journal event type", stream.events[0].EventType)
	}
}

func TestWatchOperationTimesOutWithoutNewEvent(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-watch-timeout")
	stream := newWatchStream(context.Background())

	err := server.WatchOperation(&agentapi.WatchOperationRequest{
		OperationId:     record.OperationID,
		AfterJournalSeq: int32(record.LatestJournalSeq),
		WatchTimeout:    "25ms",
	}, stream)
	if err != nil {
		t.Fatal(err)
	}
	if len(stream.events) != 0 {
		t.Fatalf("events = %+v, want none", stream.events)
	}
}

func TestWatchOperationHonorsDiagnosticsModeAndTerminalAtCurrentSeq(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-watch-diagnostics")
	if _, err := server.Store.AddDiagnosticArtifact(record.OperationID, "stderr", []byte("redacted output\n"), server.Now()); err != nil {
		t.Fatal(err)
	}
	completed, err := server.Store.Update(record.OperationID, "complete", "terminal", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		completedAt := server.Now()
		record.Terminal = true
		record.Result = operation.ResultSucceeded
		record.CompletedAt = &completedAt
		return record, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	normal := newWatchStream(context.Background())
	if err := server.WatchOperation(&agentapi.WatchOperationRequest{
		OperationId:     record.OperationID,
		AfterJournalSeq: int32(record.LatestJournalSeq),
		WatchTimeout:    "1s",
	}, normal); err != nil {
		t.Fatal(err)
	}
	if len(normal.events) != 2 || hasDiagnostics(normal.events) {
		t.Fatalf("normal events = %+v", normal.events)
	}

	verbose := newWatchStream(context.Background())
	if err := server.WatchOperation(&agentapi.WatchOperationRequest{
		OperationId:        record.OperationID,
		AfterJournalSeq:    int32(record.LatestJournalSeq),
		WatchTimeout:       "1s",
		IncludeDiagnostics: "verbose",
	}, verbose); err != nil {
		t.Fatal(err)
	}
	if len(verbose.events) != 2 || !hasDiagnostics(verbose.events) {
		t.Fatalf("verbose events = %+v", verbose.events)
	}

	current := newWatchStream(context.Background())
	start := time.Now()
	if err := server.WatchOperation(&agentapi.WatchOperationRequest{
		OperationId:     record.OperationID,
		AfterJournalSeq: int32(completed.LatestJournalSeq),
	}, current); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("terminal current watch took %s, want immediate return", elapsed)
	}
	if len(current.events) != 0 {
		t.Fatalf("current events = %+v, want none", current.events)
	}
}

type testServer struct {
	*Server
	efi *fakeEFI
	// The boot the server's owner observes; see bootAs.
	bootID, rootPartUUID, running string
}

func (s *testServer) mutationDefaults(enrollmentID, nodeName, machineID, generationID *string) {
	if *enrollmentID == "" {
		*enrollmentID = testEnrollmentID
	}
	if *nodeName == "" {
		*nodeName = testInventoryNodeName
	}
	if *machineID == "" {
		*machineID = testMachineID
	}
	if *generationID == "" {
		if selection, err := generation.ReadBootSelection(s.Root); err == nil {
			*generationID = firstNonEmpty(selection.BootedGenerationID, selection.DefaultGenerationID)
		} else {
			selection := generation.BootSelectionRecord{
				APIVersion: generation.APIVersion, Kind: generation.BootSelectionKind,
				DefaultGenerationID: "generation-0", BootedGenerationID: "generation-0", Generation0FallbackID: "generation-0",
				DefaultBootEntry: "loader/entries/katl-generation-0.conf", BootedBootEntry: "loader/entries/katl-generation-0.conf", UpdatedAt: time.Now().UTC(),
			}
			if writeErr := generation.WriteBootSelection(s.Root, selection); writeErr == nil {
				*generationID = "generation-0"
			}
		}
	}
}

func (s *testServer) SubmitOperation(ctx context.Context, req *agentapi.SubmitOperationRequest) (*agentapi.OperationAccepted, error) {
	if req != nil {
		requestedNode := ""
		switch {
		case req.Bootstrap != nil:
			requestedNode = req.Bootstrap.InventoryNodeName
		case req.ConfigApply != nil:
			requestedNode = req.ConfigApply.NodeName
		case req.DestructiveReset != nil:
			requestedNode = req.DestructiveReset.InventoryNodeName
		case req.KubeadmControlPlaneConfig != nil:
			requestedNode = req.KubeadmControlPlaneConfig.NodeName
		}
		if req.ExpectedInventoryNodeName == "" && requestedNode != "" {
			req.ExpectedInventoryNodeName = requestedNode
			s.InventoryNodeName = requestedNode
		}
		s.mutationDefaults(&req.ExpectedEnrollmentId, &req.ExpectedInventoryNodeName, &req.ExpectedMachineId, &req.ExpectedCurrentGenerationId)
		if req.ConfigApply != nil && req.ConfigApply.NodeName == "" {
			req.ConfigApply.NodeName = req.ExpectedInventoryNodeName
		}
	}
	return s.Server.SubmitOperation(ctx, req)
}

func (s *testServer) ValidateConfig(ctx context.Context, req *agentapi.ValidateConfigRequest) (*agentapi.ConfigValidationResult, error) {
	if req != nil {
		if req.ExpectedInventoryNodeName == "" && req.NodeName != "" {
			req.ExpectedInventoryNodeName = req.NodeName
			s.InventoryNodeName = req.NodeName
		}
		s.mutationDefaults(&req.ExpectedEnrollmentId, &req.ExpectedInventoryNodeName, &req.ExpectedMachineId, &req.ExpectedCurrentGenerationId)
		if req.NodeName == "" {
			req.NodeName = testInventoryNodeName
		}
	}
	return s.Server.ValidateConfig(ctx, req)
}

func (s *testServer) StageGeneration(ctx context.Context, req *agentapi.GenerationApplyRequest) (*agentapi.OperationAccepted, error) {
	if req != nil {
		if req.ExpectedInventoryNodeName == "" && req.NodeName != "" {
			req.ExpectedInventoryNodeName = req.NodeName
			s.InventoryNodeName = req.NodeName
		}
		s.mutationDefaults(&req.ExpectedEnrollmentId, &req.ExpectedInventoryNodeName, &req.ExpectedMachineId, &req.ExpectedCurrentGenerationId)
		if req.NodeName == "" {
			req.NodeName = testInventoryNodeName
		}
	}
	return s.Server.StageGeneration(ctx, req)
}

func (s *testServer) ApplyGeneration(ctx context.Context, req *agentapi.GenerationApplyRequest) (*agentapi.OperationAccepted, error) {
	if req != nil {
		if req.ExpectedInventoryNodeName == "" && req.NodeName != "" {
			req.ExpectedInventoryNodeName = req.NodeName
			s.InventoryNodeName = req.NodeName
		}
		s.mutationDefaults(&req.ExpectedEnrollmentId, &req.ExpectedInventoryNodeName, &req.ExpectedMachineId, &req.ExpectedCurrentGenerationId)
		if req.NodeName == "" {
			req.NodeName = testInventoryNodeName
		}
	}
	return s.Server.ApplyGeneration(ctx, req)
}

func (s *testServer) Reboot(ctx context.Context, req *agentapi.RebootRequest) (*agentapi.RebootAccepted, error) {
	if req != nil {
		s.mutationDefaults(&req.ExpectedEnrollmentId, &req.ExpectedInventoryNodeName, &req.ExpectedMachineId, &req.ExpectedCurrentGenerationId)
	}
	return s.Server.Reboot(ctx, req)
}

func (s *testServer) Shutdown(ctx context.Context, req *agentapi.ShutdownRequest) (*agentapi.ShutdownAccepted, error) {
	if req != nil {
		s.mutationDefaults(&req.ExpectedEnrollmentId, &req.ExpectedInventoryNodeName, &req.ExpectedMachineId, &req.ExpectedCurrentGenerationId)
	}
	return s.Server.Shutdown(ctx, req)
}

func (s *testServer) CreateWorkerJoinMaterial(ctx context.Context, req *agentapi.CreateWorkerJoinMaterialRequest) (*agentapi.CreateWorkerJoinMaterialResponse, error) {
	if req != nil {
		s.mutationDefaults(&req.ExpectedEnrollmentId, &req.ExpectedInventoryNodeName, &req.ExpectedMachineId, &req.ExpectedCurrentGenerationId)
	}
	return s.Server.CreateWorkerJoinMaterial(ctx, req)
}

func (s *testServer) StageHostUpgradeArtifact(stream grpc.ClientStreamingServer[agentapi.StageHostUpgradeArtifactRequest, agentapi.HostUpgradeArtifactStaged]) error {
	if testStream, ok := stream.(*hostUpgradeArtifactServerStream); ok && len(testStream.requests) > 0 {
		request := testStream.requests[0]
		s.mutationDefaults(&request.ExpectedEnrollmentId, &request.ExpectedInventoryNodeName, &request.ExpectedMachineId, &request.ExpectedCurrentGenerationId)
	}
	return s.Server.StageHostUpgradeArtifact(stream)
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "var/lib/katl/identity"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "var/lib/katl/identity/machine-id"), []byte("0123456789abcdef0123456789abcdef\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(root, store)
	server.runBootctl = func(context.Context, []string, func(int)) ToolResult {
		return ToolResult{Stdout: []byte(`[{"id":"katl-generation-0.conf","isDefault":true}]`)}
	}
	// Tests opt in to a boot health unit; the host running them has none.
	server.RunBootHealthStatus = nil
	server.readManagementNetwork = readReadyManagementNetwork
	server.readAPIServerVersion = reportAPIServerVersion("v1.35.0")
	server.EnrollmentID = testEnrollmentID
	server.InventoryNodeName = testInventoryNodeName
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	var seq atomic.Int64
	server.Now = func() time.Time {
		return now.Add(time.Duration(seq.Load()) * time.Second)
	}
	server.OperationID = func(kind string, t time.Time) (string, error) {
		next := seq.Add(1)
		return fmt.Sprintf("%s-%02d", kind, next), nil
	}
	testServer := &testServer{Server: server, efi: &fakeEFI{root: root}}
	testServer.bootAs(t, "boot-1", defaultRootPartUUID, "generation-0")
	return testServer
}

func submitRequest(clientRequestID string) *agentapi.SubmitOperationRequest {
	return &agentapi.SubmitOperationRequest{
		ApiVersion:                APIVersion,
		Kind:                      RequestKind,
		ClientRequestId:           clientRequestID,
		OperationKind:             "bootstrap-init",
		Actor:                     "test-actor",
		ExpectedEnrollmentId:      testEnrollmentID,
		ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId:         testMachineID,
		Bootstrap: &agentapi.BootstrapOperationRequest{
			InventoryNodeName:        "node-a",
			SystemRole:               "control-plane",
			KubernetesPayloadVersion: "v1.35.0",
			BootstrapProfileRef:      "default",
			ControlPlaneEndpoint:     "node-a.example.test:6443",
		},
	}
}

func destructiveResetRequest(clientRequestID string) *agentapi.SubmitOperationRequest {
	return &agentapi.SubmitOperationRequest{
		ApiVersion:                APIVersion,
		Kind:                      RequestKind,
		ClientRequestId:           clientRequestID,
		OperationKind:             OperationKindDestructiveReset,
		Actor:                     "test-actor",
		ExpectedEnrollmentId:      testEnrollmentID,
		ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId:         testMachineID,
		DestructiveReset: &agentapi.DestructiveResetOperationRequest{
			InventoryNodeName:      "node-a",
			ResetScope:             "cluster",
			DiscardClusterIdentity: true,
			WipeSurfaces:           []string{"katlos-boot-artifacts", "disk-boot-path"},
		},
	}
}

func kubernetesSysextUpdateRequest(clientRequestID string, payloadVersion string, sha256Hex string) *agentapi.SubmitOperationRequest {
	return &agentapi.SubmitOperationRequest{
		ApiVersion:                APIVersion,
		Kind:                      RequestKind,
		ClientRequestId:           clientRequestID,
		OperationKind:             OperationKindKubeadmUpgrade,
		Actor:                     "test-actor",
		ExpectedEnrollmentId:      testEnrollmentID,
		ExpectedInventoryNodeName: testInventoryNodeName,
		ExpectedMachineId:         testMachineID,
		KubernetesSysextUpdate: &agentapi.KubernetesSysextUpdateOperationRequest{
			TargetPayloadVersion: payloadVersion,
			TargetSysextPath:     "/var/lib/katl/artifacts/katlos-image/katl-kubernetes.raw",
			TargetSysextSha256:   sha256Hex,
		},
	}
}

const (
	testEnrollmentID      = "00112233445566778899aabbccddeeff"
	testInventoryNodeName = "node-a"
	testMachineID         = "0123456789abcdef0123456789abcdef"
)

func writeBootSelection(t *testing.T, root string, generationID string) {
	t.Helper()
	if err := generation.WriteBootSelection(root, generation.BootSelectionRecord{
		APIVersion:            generation.APIVersion,
		Kind:                  generation.BootSelectionKind,
		DefaultGenerationID:   generationID,
		BootedGenerationID:    generationID,
		Generation0FallbackID: generationID,
		DefaultBootEntry:      "loader/entries/katl-" + generationID + ".conf",
		BootedBootEntry:       "loader/entries/katl-" + generationID + ".conf",
		UpdatedAt:             time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
}

func assertConfigApplyGenerationCommitted(t *testing.T, root string, candidate string, operationID string) {
	t.Helper()
	spec, status, err := generation.ReadGeneration(root, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if status.CommitState != generation.CommitStateCommitted || status.BootState != generation.BootStateTrying || status.CommittedAt == nil || status.CommittedByOperation != operationID {
		t.Fatalf("candidate status = %#v, want committed trying by %s", status, operationID)
	}
	if spec.Boot.UKIPath != "/efi/EFI/Linux/katl-generation-0.efi" || spec.Boot.LoaderEntryPath != "loader/entries/katl-"+candidate+".conf" {
		t.Fatalf("boot selection in spec = %#v", spec.Boot)
	}
	assertFileContains(t, filepath.Join(root, "efi", spec.Boot.LoaderEntryPath), "katl.generation="+candidate)
	selection, err := generation.ReadBootSelection(root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "generation-0" ||
		selection.TargetBootGenerationID != candidate ||
		selection.TrialGenerationID != candidate ||
		selection.PreviousKnownGoodGenerationID != "generation-0" ||
		selection.Generation0FallbackID != "generation-0" ||
		!selection.PendingHealthValidation ||
		selection.PersistentDefaultPromotion != generation.DefaultPromotionPending ||
		selection.PendingTransactionID != operationID {
		t.Fatalf("boot selection = %#v, want config apply generation %s armed for boot health", selection, candidate)
	}
	if selection.TargetBootEntry != spec.Boot.LoaderEntryPath || selection.TrialBootEntry != spec.Boot.LoaderEntryPath || selection.DefaultBootEntry != "loader/entries/katl-generation-0.conf" {
		t.Fatalf("boot entries = %#v, want staged target and unchanged default", selection)
	}
}

func assertConfigApplyGenerationKernelOptions(t *testing.T, root string, candidate string, options ...string) {
	t.Helper()
	spec, _, err := generation.ReadGeneration(root, candidate)
	if err != nil {
		t.Fatal(err)
	}
	gotOptions := strings.Join(spec.KernelCommandLine, " ")
	entryPath := filepath.Join(root, "efi", spec.Boot.LoaderEntryPath)
	data, err := os.ReadFile(entryPath)
	if err != nil {
		t.Fatalf("read candidate loader entry: %v", err)
	}
	entry := string(data)
	for _, option := range options {
		if !strings.Contains(gotOptions, option) {
			t.Fatalf("candidate kernelCommandLine = %q, want %q", gotOptions, option)
		}
		if !strings.Contains(entry, option) {
			t.Fatalf("candidate loader entry:\n%s\nwant option %q", entry, option)
		}
	}
	if strings.Contains(entry, "katl.generation=generation-0") {
		t.Fatalf("candidate loader entry inherited previous generation option:\n%s", entry)
	}
}

func writeProcCmdline(t *testing.T, root string, cmdline string) {
	t.Helper()
	path := filepath.Join(root, "proc/cmdline")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(cmdline+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeCleanGenerationZeroState(t *testing.T, root string) {
	t.Helper()
	record, err := generation.NewFirstInstallRecord(generation.FirstInstallRequest{
		Root: generation.RootSelection{
			RuntimeVersion:        "0.1.0",
			RuntimeInterface:      "katl-runtime-1",
			Architecture:          "x86_64",
			Slot:                  "root-a",
			PartitionUUID:         "11111111-1111-1111-1111-111111111111",
			RuntimeArtifactSHA256: testSHA(testBootRootImage()),
		},
		GenerationID: "generation-0",
		UKIPath:      "/efi/EFI/Linux/katl-generation-0.efi",
		GeneratedConfext: generation.GeneratedConfext{
			Name:           "katl-node",
			Path:           "/var/lib/katl/generations/generation-0/confext",
			ActivationPath: "/run/confexts/katl-node",
			SHA256:         strings.Repeat("b", 64),
			Compatibility:  generation.ConfextCompatibility{ID: "katlos", VersionID: "0.1.0", ConfextLevel: 1},
		},
		CreatedAt: time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := generation.SpecFromRecord(record)
	spec.Boot.LoaderEntryPath = "loader/entries/katl-generation-0.conf"
	digest, err := generation.CanonicalSpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, generation.StatusFromRecord(record, digest), generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	writeTestBootDisk(t, root, spec.Root.PartitionUUID)
	writeTestBootArtifacts(t, root, spec)
	writeBootSelection(t, root, "generation-0")
}

func writeTestBootArtifacts(t *testing.T, root string, spec generation.GenerationSpec) {
	t.Helper()
	writeTestLoaderEntry(t, root, spec)
	writeTestFile(t, filepath.Join(root, spec.Boot.UKIPath), "UKI")
	for _, ref := range spec.Confexts {
		if err := os.MkdirAll(filepath.Join(root, ref.Path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func writeKernelParameter(t *testing.T, root, key, value string) {
	t.Helper()
	path := filepath.Join(root, "proc/sys", strings.ReplaceAll(key, ".", "/"))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeConfigApplyBaseState(t *testing.T, root string) {
	t.Helper()
	writeKernelParameter(t, root, "net.ipv4.ip_forward", "0")
	sysext := extensionimagetest.KatlSysext(t, "kubernetes")
	sysextPath := filepath.Join(root, "var/lib/katl/generations/generation-0/sysext/kubernetes.raw")
	if err := os.MkdirAll(filepath.Dir(sysextPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sysextPath, sysext, 0o644); err != nil {
		t.Fatal(err)
	}
	record, err := generation.NewFirstInstallRecord(generation.FirstInstallRequest{
		Root: generation.RootSelection{
			RuntimeVersion:        "0.1.0",
			RuntimeInterface:      "katl-runtime-1",
			Architecture:          "x86_64",
			Slot:                  "root-a",
			PartitionUUID:         "11111111-1111-1111-1111-111111111111",
			RuntimeArtifactSHA256: testSHA(testBootRootImage()),
		},
		GenerationID: "generation-0",
		UKIPath:      "/efi/EFI/Linux/katl-generation-0.efi",
		Sysexts: []generation.ExtensionRef{{
			Name:            "kubernetes",
			Path:            "/var/lib/katl/generations/generation-0/sysext/kubernetes.raw",
			ActivationPath:  "/run/extensions/kubernetes.raw",
			SHA256:          digestBytesForAgentTest(sysext),
			ArtifactVersion: "0.1.0",
			PayloadVersion:  "v1.35.0",
			Architecture:    "x86_64",
			Compatibility:   generation.ExtensionCompatibility{RuntimeInterfaces: []string{"katl-runtime-1"}},
		}},
		GeneratedConfext: generation.GeneratedConfext{
			Name:           "katl-node",
			Path:           "/var/lib/katl/generations/generation-0/confext",
			ActivationPath: "/run/confexts/katl-node",
			SHA256:         strings.Repeat("b", 64),
			Compatibility:  generation.ConfextCompatibility{ID: "katlos", VersionID: "0.1.0", ConfextLevel: 1},
		},
		CreatedAt: time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := generation.SpecFromRecord(record)
	spec.Boot.LoaderEntryPath = "loader/entries/katl-generation-0.conf"
	state, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, state, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	writeTestBootDisk(t, root, spec.Root.PartitionUUID)
	writeTestBootArtifacts(t, root, spec)
	writeBootSelection(t, root, "generation-0")
	manifestPath := filepath.Join(root, "var/lib/katl/install/manifest.json")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, []byte(configApplyInstallManifestJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeRetainedEndpointAdvertiserArtifact(t *testing.T, root string) {
	t.Helper()
	content := extensionimagetest.KatlSysext(t, "katl-endpoint-advertiser")
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	artifactPath := filepath.Join(root, strings.TrimPrefix(installer.EndpointAdvertiserArtifactPath, "/"))
	writeTestFile(t, artifactPath, string(content))
	metadata := fmt.Sprintf(`{
  "apiVersion": "katl.dev/v1alpha1",
  "kind": "EndpointAdvertiserArtifact",
  "sizeBytes": %d,
  "extension": {
    "name": "endpoint-advertiser",
    "path": %q,
    "activationPath": "/run/extensions/katl-endpoint-advertiser.raw",
    "sha256": %q,
    "artifactVersion": "2026.7.0",
    "payloadVersion": "2026.7.0",
    "architecture": "x86_64",
    "compatibility": {"runtimeInterfaces": ["katl-runtime-1"]}
  }
}
`, len(content), installer.EndpointAdvertiserArtifactPath, digest)
	writeTestFile(t, filepath.Join(root, strings.TrimPrefix(installer.EndpointAdvertiserArtifactMetadata, "/")), metadata)
}

func writeConfigApplyManifestWithKubeadmRef(t *testing.T, root string, ref string) {
	t.Helper()
	manifestPath := filepath.Join(root, "var/lib/katl/install/manifest.json")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		t.Fatal(err)
	}
	data := strings.Replace(configApplyInstallManifestJSON, `"systemRole": "control-plane",`, `"systemRole": "control-plane",
    "kubernetes": {"kubeadm": {"configRef": "`+ref+`"}},`, 1)
	if err := os.WriteFile(manifestPath, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeStoredKubeadmConfig(t *testing.T, root string, ref string) {
	t.Helper()
	dir, err := installer.StoredKubeadmInputDir(root, ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	content := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeInstalledClusterIntent(t *testing.T, root string, kubernetesVersion string, sysextPath string) {
	t.Helper()
	intent := `{
  "apiVersion": "katl.dev/v1alpha1",
  "kind": "ClusterIntent",
  "generationID": "generation-0",
  "systemRole": "control-plane",
  "identity": {"hostname": "node-a"},
  "inventory": {"nodeName": "node-a"},
  "kubernetes": {
    "payloadVersion": "` + kubernetesVersion + `",
    "sysextPath": "` + sysextPath + `",
    "sysextSHA256": "` + strings.Repeat("d", 64) + `"
  },
  "katlosImage": {
    "localRef": "images/katlos.raw",
    "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "sizeBytes": 1024,
    "version": "0.1.0",
    "architecture": "x86_64",
    "runtimeInterface": "katl-runtime-1",
    "role": "install"
  },
  "source": {},
  "installedAt": "2026-06-15T11:00:00Z"
}
`
	writeClusterIntent(t, root, []byte(intent))
}

func TestClusterIntentKubernetesActivationPathDefaultsForSelectedPayload(t *testing.T) {
	intent := installer.ClusterIntent{
		Kubernetes: installer.ClusterIntentKubernetes{PayloadVersion: "v1.36.0"},
	}
	if got, want := clusterIntentKubernetesActivationPath(intent), "/run/extensions/katl-kubernetes.raw"; got != want {
		t.Fatalf("activation path = %q, want %q", got, want)
	}
	intent.Kubernetes.PayloadVersion = ""
	if got := clusterIntentKubernetesActivationPath(intent); got != "" {
		t.Fatalf("activation path without selected payload = %q, want empty", got)
	}
}

func currentKubernetesExtensionRef(t *testing.T, root string) generation.ExtensionRef {
	t.Helper()
	spec, _, err := generation.ReadGeneration(root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range spec.Sysexts {
		if ref.Name == "kubernetes" {
			return ref
		}
	}
	t.Fatal("current generation has no Kubernetes sysext")
	return generation.ExtensionRef{}
}

func writeKubeadmMutationEvidence(t *testing.T, server *Server, operationID string, kind string, scope string) {
	t.Helper()
	completedAt := server.Now()
	_, err := server.Store.Create(operation.OperationRecord{
		OperationID:             operationID,
		OperationKind:           kind,
		Scope:                   "kubeadm-state",
		RequestDigest:           strings.Repeat("1", 64),
		Phase:                   "complete",
		PhasePlan:               []string{"accepted", "kubeadm-mutation-started", "complete"},
		CompletedPhases:         []string{"accepted", "kubeadm-mutation-started", "complete"},
		PhaseIndex:              3,
		PreviousGenerationID:    "generation-0",
		ExternalMutationStarted: true,
		MutationScopes:          []string{scope},
		ActivationMode:          operation.ActivationModeNextBoot,
		ActivationState:         operation.ActivationStateActiveLive,
		GenerationCommitState:   operation.GenerationCommitCommitted,
		PostKubeadmHealthState:  operation.PostKubeadmHealthPassed,
		ResourceLocks:           []string{"generation-state.lock", "kubeadm-state.lock"},
		Terminal:                true,
		Result:                  operation.ResultSucceeded,
		CompletedAt:             &completedAt,
		CreatedAt:               server.Now(),
		UpdatedAt:               server.Now(),
	}, "accepted", server.Now())
	if err != nil {
		t.Fatal(err)
	}
}

func configApplyYAML(mode string) string {
	return strings.Join([]string{
		"apiVersion: katl.dev/v1alpha1",
		"kind: NodeConfigurationChange",
		"metadata:",
		"  sourceID: operator",
		"  desiredVersion: \"2\"",
		"apply:",
		"  mode: " + mode,
		"spec:",
		"  clusterDefaults:",
		"    hostConfiguration:",
		"      sets:",
		"        forwarding:",
		"          files:",
		"            - path: /etc/sysctl.d/80-forwarding.conf",
		"              content: |",
		"                net.ipv4.ip_forward = 0",
		"        network:",
		"          files:",
		"            - path: /etc/modprobe.d/80-storage.conf",
		"              content: |",
		"                options loop max_loop=64",
		"",
	}, "\n")
}

func configApplyNoChangesYAML() string {
	return strings.Join([]string{
		"apiVersion: katl.dev/v1alpha1",
		"kind: NodeConfigurationChange",
		"metadata:",
		"  sourceID: operator",
		"  desiredVersion: \"4\"",
		"apply:",
		"  mode: auto",
		"spec:",
		"  clusterDefaults:",
		"    identity:",
		"      hostname: node-a",
		"      authorizedKeys:",
		"        - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl",
		"    systemRole: control-plane",
		"",
	}, "\n")
}

func configApplyLiveYAML() string {
	return strings.Join([]string{
		"apiVersion: katl.dev/v1alpha1",
		"kind: NodeConfigurationChange",
		"metadata:",
		"  sourceID: operator",
		"  desiredVersion: \"3\"",
		"apply:",
		"  mode: live",
		"spec:",
		"  clusterDefaults:",
		"    hostConfiguration:",
		"      sets:",
		"        forwarding:",
		"          files:",
		"            - path: /etc/sysctl.d/80-forwarding.conf",
		"              content: |",
		"                net.ipv4.ip_forward = 1",
		"",
	}, "\n")
}

type fakeConfigApplyRunner struct {
	calls      int
	exitStatus int
	stdout     string
	stderr     string
	err        error
	sysctls    map[string]string
	failName   string
}

func (r *fakeConfigApplyRunner) Run(ctx context.Context, command configapply.Command) (configapply.CommandResult, error) {
	r.calls++
	if len(command.Argv) > 1 && command.Argv[0] == "ip" && command.Argv[1] == "-j" {
		return configapply.CommandResult{Stdout: "[]"}, nil
	}
	shouldFail := (r.exitStatus != 0 || r.err != nil || r.stderr != "") && (r.failName == "" || r.failName == command.Name)
	if len(command.Argv) >= 3 && command.Argv[0] == "/usr/sbin/sysctl" && !shouldFail {
		if r.sysctls == nil {
			r.sysctls = map[string]string{}
		}
		switch command.Argv[1] {
		case "-n":
			value := r.sysctls[command.Argv[2]]
			if value == "" {
				value = "0"
			}
			return configapply.CommandResult{ExitStatus: 0, Stdout: value + "\n"}, nil
		case "-w":
			key, value, ok := strings.Cut(command.Argv[2], "=")
			if ok {
				r.sysctls[key] = value
			}
			return configapply.CommandResult{ExitStatus: 0, Stdout: command.Argv[2] + "\n"}, nil
		}
	}
	if !shouldFail {
		return configapply.CommandResult{ExitStatus: 0, Stdout: r.stdout}, nil
	}
	result := configapply.CommandResult{ExitStatus: r.exitStatus, Stdout: r.stdout, Stderr: r.stderr}
	err := r.err
	r.exitStatus = 0
	r.stderr = ""
	r.err = nil
	r.failName = ""
	return result, err
}

type fakeConfigApplyActivator struct {
	activated       string
	rollbackTarget  string
	rollbackTargets []string
}

func (a *fakeConfigApplyActivator) Activate(ctx context.Context, record generation.Record) error {
	a.activated = record.GenerationID
	return nil
}

func (a *fakeConfigApplyActivator) CheckConfextMerge(context.Context, string) error {
	return nil
}

func (a *fakeConfigApplyActivator) Rollback(ctx context.Context, targetGenerationID string) error {
	a.rollbackTarget = targetGenerationID
	a.rollbackTargets = append(a.rollbackTargets, targetGenerationID)
	return nil
}

func digestBytesForAgentTest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

const configApplyInstallManifestJSON = `{
  "apiVersion": "install.katl.dev/v1alpha1",
  "kind": "InstallManifest",
  "node": {
    "identity": {
      "hostname": "node-a",
      "ssh": {
        "authorizedKeys": ["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVm katl"]
      }
    },
    "systemRole": "control-plane",
    "hostConfiguration": {
      "sets": {
        "forwarding": {
          "state": "present",
          "files": [
            {
              "path": "/etc/sysctl.d/80-forwarding.conf",
              "content": "net.ipv4.ip_forward = 0\n",
              "mode": 420
            }
          ]
        }
      }
    }
  },
  "install": {
    "wipeTarget": true,
    "targetDisk": {"serial": "root"}
  },
  "katlosImage": {
    "localRef": "images/katlos.raw",
    "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "sizeBytes": 1024,
    "version": "0.1.0",
    "architecture": "x86_64",
    "runtimeInterface": "katl-runtime-1",
    "role": "install"
  }
}`

func writeClusterIntent(t *testing.T, root string, content []byte) string {
	t.Helper()
	dir := filepath.Join(root, "var/lib/katl/cluster")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "intent.json"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func hasDiagnostics(events []*agentapi.OperationEvent) bool {
	for _, event := range events {
		if len(event.Diagnostics) > 0 {
			return true
		}
	}
	return false
}

type watchStream struct {
	agentapi.KatlcAgent_WatchOperationServer
	ctx    context.Context
	events []*agentapi.OperationEvent
}

type hostUpgradeArtifactServerStream struct {
	grpc.ServerStream
	ctx      context.Context
	requests []*agentapi.StageHostUpgradeArtifactRequest
	response *agentapi.HostUpgradeArtifactStaged
}

func newHostUpgradeArtifactServerStream(requests ...*agentapi.StageHostUpgradeArtifactRequest) *hostUpgradeArtifactServerStream {
	return &hostUpgradeArtifactServerStream{ctx: context.Background(), requests: requests}
}

func (s *hostUpgradeArtifactServerStream) Recv() (*agentapi.StageHostUpgradeArtifactRequest, error) {
	if len(s.requests) == 0 {
		return nil, io.EOF
	}
	request := s.requests[0]
	s.requests = s.requests[1:]
	return request, nil
}

func (s *hostUpgradeArtifactServerStream) SendAndClose(response *agentapi.HostUpgradeArtifactStaged) error {
	s.response = response
	return nil
}

func (s *hostUpgradeArtifactServerStream) Context() context.Context {
	return s.ctx
}

func newWatchStream(ctx context.Context) *watchStream {
	return &watchStream{ctx: ctx}
}

func (s *watchStream) Send(event *agentapi.OperationEvent) error {
	s.events = append(s.events, event)
	return nil
}

func (s *watchStream) Context() context.Context {
	return s.ctx
}

func (s *watchStream) SetHeader(metadata.MD) error {
	return nil
}

func (s *watchStream) SendHeader(metadata.MD) error {
	return nil
}

func (s *watchStream) SetTrailer(metadata.MD) {}

func (s *watchStream) SendMsg(any) error {
	return nil
}

func (s *watchStream) RecvMsg(any) error {
	return nil
}

func TestLiveApplyPromotionFailure(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	var pending operation.OperationRecord
	server.Dispatcher = dispatchFunc(func(_ context.Context, record operation.OperationRecord) error {
		pending = record
		return nil
	})
	accepted, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "promotion-failure",
		Actor: "test", CandidateGenerationId: "live-promotion-failure", ConfigYaml: configApplyLiveYAML(),
	})
	if err != nil {
		t.Fatal(err)
	}

	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.ConfigApplyRunner = &fakeConfigApplyRunner{}
	executor.ConfigApplyActivator = &fakeConfigApplyActivator{}
	executor.BootMover = server.BootMover
	server.efi.defaultErr = fmt.Errorf("boot default unavailable")
	if err := executor.Execute(context.Background(), pending); err == nil {
		t.Fatal("apply succeeded without a durable boot default")
	}

	status, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: accepted.OperationId})
	if err != nil {
		t.Fatal(err)
	}
	if !status.Terminal || status.Result == operation.ResultSucceeded {
		t.Fatalf("promotion failure reported success: %+v", status)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "generation-0" || selection.PendingHealthValidation {
		t.Fatalf("failed promotion changed boot selection: %+v", selection)
	}
}

func TestApplyGenerationLiveRefusesSuppliedBundles(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	server.Dispatcher = executor

	accepted, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion:            APIVersion,
		Kind:                  "GenerationApplyRequest",
		ClientRequestId:       "req-live-bundles",
		Actor:                 "test-actor",
		CandidateGenerationId: "generation-live-bundles",
		ConfigYaml:            configApplyLiveYAML() + "  systemExtensionBundles:\n    - reference: registry.example/driver\n",
	})

	refusal := "accepted only with an OS upgrade"
	if err != nil {
		if !strings.Contains(err.Error(), refusal) {
			t.Fatal(err)
		}
		return
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil || record.Result != "failed" || record.ExternalMutationStarted || !strings.Contains(record.FailureReason, refusal) {
		t.Fatalf("record = %+v, %v", record, err)
	}
}

func TestApplyGenerationRefusedBeforeActivationAbandonsCandidate(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	var acceptedRecord operation.OperationRecord
	server.Dispatcher = dispatchFunc(func(ctx context.Context, record operation.OperationRecord) error {
		acceptedRecord = record
		return nil
	})
	accepted, err := server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion:            APIVersion,
		Kind:                  "GenerationApplyRequest",
		ClientRequestId:       "req-live-generation-refused",
		Actor:                 "test-actor",
		CandidateGenerationId: "generation-live-refused",
		ConfigYaml:            configApplyLiveYAML(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Reading the current sysctl value happens before activation.
	runner := &fakeConfigApplyRunner{exitStatus: 1, stderr: "sysctl read failed", failName: "sysctl-snapshot-net.ipv4.ip_forward"}
	activator := &fakeConfigApplyActivator{}
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, server.AgentStartID)
	executor.Async = false
	executor.ConfigApplyRunner = runner
	executor.ConfigApplyActivator = activator
	if err := executor.Execute(context.Background(), acceptedRecord); err == nil {
		t.Fatal("Execute() error = nil, want refusal")
	}

	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != "failed" || record.RecoveryRequired || record.GenerationCommitState != operation.GenerationCommitAbandoned || !strings.Contains(record.NextAction, "before changing the running system") {
		t.Fatalf("record = %+v, want a terminal refusal with an abandoned candidate", record)
	}
	if activator.activated != "" {
		t.Fatalf("activated %q, want no activation", activator.activated)
	}
	_, candidateStatus, err := generation.ReadGeneration(server.Root, "generation-live-refused")
	if err != nil || candidateStatus.CommitState != generation.CommitStateAbandoned {
		t.Fatalf("candidate status = %+v err = %v, want abandoned", candidateStatus, err)
	}
	if err := server.validateCandidateGenerationAvailable("generation-next"); err != nil {
		t.Fatalf("next apply is blocked: %v", err)
	}
}

func TestValidateConfigWarnsOfReplacedRegistrationWithoutChange(t *testing.T) {
	server := newTestServer(t)
	writeConfigApplyBaseState(t, server.Root)
	configuration, err := configapply.ReadGenerationConfiguration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	configuration.Manifest.Node.Kubernetes.Address = "10.0.0.21"
	configuration.Manifest.Node.Kubernetes.Kubeadm.ConfigRef = "control-plane"
	plan, err := kubeadmconfig.PlanFromRenderedFiles("control-plane", []kubeadmconfig.File{{
		RenderPath: "/etc/katl/kubeadm/control-plane/config.yaml",
		Content:    []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n---\napiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nkubernetesVersion: v1.35.0\n"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if configuration.Kubeadm, err = kubeadmconfig.ForNode(plan, configuration.Manifest.Node); err != nil {
		t.Fatal(err)
	}
	if err := configapply.WriteGenerationConfiguration(server.Root, "generation-0", configuration); err != nil {
		t.Fatal(err)
	}

	// Only the node-ip, which Katl owns, differs from the installed input.
	result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
		ApiVersion:            APIVersion,
		Kind:                  "ValidateConfigRequest",
		ClientRequestId:       "req-registration-warning",
		Actor:                 "test-actor",
		ApplyMode:             generation.ApplyModeAuto,
		CandidateGenerationId: "generation-registration-warning",
		ConfigYaml: strings.Join([]string{
			"apiVersion: katl.dev/v1alpha1",
			"kind: NodeConfigurationChange",
			"metadata:",
			"  sourceID: operator",
			"  desiredVersion: \"4\"",
			"apply:",
			"  mode: auto",
			"spec:",
			"  kubeadmConfigs:",
			"    control-plane:",
			"      config: |",
			"        apiVersion: kubeadm.k8s.io/v1beta4",
			"        kind: InitConfiguration",
			"        nodeRegistration:",
			"          kubeletExtraArgs:",
			"            - name: node-ip",
			"              value: 10.9.9.9",
			"        ---",
			"        apiVersion: kubeadm.k8s.io/v1beta4",
			"        kind: ClusterConfiguration",
			"        kubernetesVersion: v1.35.0",
			"",
		}, "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	if !result.GetAccepted() || !result.GetNoChanges() {
		t.Fatalf("validation result = %+v, want accepted no-op", result)
	}
	if len(result.GetDiagnostics()) != 0 {
		t.Fatalf("diagnostics = %q, want none on a no-change result", result.GetDiagnostics())
	}
	if len(result.GetWarnings()) != 1 || !strings.Contains(result.GetWarnings()[0], "node-ip") {
		t.Fatalf("warnings = %q, want one naming node-ip", result.GetWarnings())
	}
}

// A record damaged or lost after a trial is armed does not get a reboot refused.
func TestRebootWithDamagedTrialRecord(t *testing.T) {
	for _, tc := range []struct {
		name, damaged, target string
		removed               bool
	}{
		{name: "damaged fallback", damaged: "generation-0", target: "candidate"},
		{name: "missing fallback", damaged: "generation-0", target: "candidate", removed: true},
		{name: "damaged candidate", damaged: "candidate", target: "generation-0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t)
			writeCleanGenerationZeroState(t, server.Root)
			armTestTrial(t, server)
			dir := filepath.Join(server.Root, generation.GenerationRecordsDir, tc.damaged)
			if !tc.removed {
				writeTestFile(t, filepath.Join(dir, "status.json"), "{")
			} else if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			entries := server.efi.observed()
			efiDir := rootedPath(server.Root, efiVarsPath)
			server.efiStatfs = testEFIVarFS
			writeTestEFIVariable(t, efiDir, "LoaderEntryDefault", entries.Default)
			if tc.target == "candidate" {
				writeTestEFIVariable(t, efiDir, "LoaderEntryOneShot", entries.OneShot)
			}
			server.runBootctl = func(context.Context, []string, func(int)) ToolResult {
				return ToolResult{Stdout: []byte(`[{"id":"katl-` + tc.target + `.conf","isDefault":true}]`)}
			}
			var scheduled bool
			server.RunReboot = func(context.Context, []string, func(int)) ToolResult {
				scheduled = true
				return ToolResult{}
			}

			_, err := server.Reboot(t.Context(), &agentapi.RebootRequest{
				ApiVersion: APIVersion, Kind: RebootRequestKind, Actor: "test",
				ExpectedMachineId: testMachineID, TargetGenerationId: tc.target,
			})

			if err != nil || !scheduled {
				t.Fatalf("reboot = %v, scheduled = %t, want %s booted", err, scheduled, tc.target)
			}
			if tc.target != "candidate" && server.efi.observed().OneShot != "" {
				t.Fatalf("one-shot = %q, want cleared", server.efi.observed().OneShot)
			}
		})
	}
}

// armTestTrial arms generation "candidate" over a known-good generation-0.
func armTestTrial(t *testing.T, server *testServer) {
	t.Helper()
	spec, status, err := generation.ReadGeneration(server.Root, "generation-0")
	if err != nil {
		t.Fatal(err)
	}
	status.CommitState, status.BootState, status.HealthState = generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy
	if err := generation.WriteGenerationStatus(server.Root, spec, status); err != nil {
		t.Fatal(err)
	}
	spec.GenerationID, spec.PreviousGenerationID = "candidate", "generation-0"
	spec.Boot.LoaderEntryPath = "loader/entries/katl-candidate.conf"
	spec.Confexts = nil
	digest, err := generation.CanonicalSpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	status.GenerationID, status.SpecDigest = "candidate", digest
	status.CommitState, status.BootState, status.HealthState = generation.CommitStateCandidate, generation.BootStatePending, generation.HealthStateUnknown
	status.CommittedAt, status.CommittedByOperation, status.StatusTransitions = nil, "", nil
	if err := generation.WriteGeneration(server.Root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	writeTestBootArtifacts(t, server.Root, spec)
	if _, err := server.BootMover.ArmTrial(generation.TrialRequest{OperationID: "apply-1", GenerationID: "candidate", Reason: "trial armed"}); err != nil {
		t.Fatal(err)
	}
}
