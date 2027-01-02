package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionimage/extensionimagetest"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer"
	"github.com/katl-dev/katl/internal/installer/artifact"
	"github.com/katl-dev/katl/internal/installer/bootstrapplan"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/installer/sysextcatalog"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/kubernetesidentity"
)

func TestPrepareKubernetesIdentityInstallsSharedPKIAndRemovesStaging(t *testing.T) {
	server := newTestServer(t)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Now = server.Now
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
	record := operation.OperationRecord{
		OperationID: "bootstrap-init-identity",
		BootstrapRequest: &operation.BootstrapRequest{
			KubernetesIdentityCluster:     info.ClusterName,
			KubernetesIdentityFingerprint: info.Fingerprint,
			KubernetesIdentityDigest:      kubernetesidentity.Digest(data),
		},
	}
	stagingPath := kubernetesIdentityStagingPath(server.Store.Root, record.OperationID)
	if err := kubernetesidentity.Stage(stagingPath, data); err != nil {
		t.Fatal(err)
	}
	if err := executor.prepareKubernetesIdentity(record); err != nil {
		t.Fatalf("prepareKubernetesIdentity() error = %v", err)
	}
	if _, err := os.Stat(stagingPath); !os.IsNotExist(err) {
		t.Fatalf("staged identity remains after installation: %v", err)
	}
	files, err := kubernetesidentity.Files(bundle)
	if err != nil {
		t.Fatal(err)
	}
	for relative, want := range files {
		got, err := os.ReadFile(filepath.Join(server.Root, "etc/kubernetes/pki", filepath.FromSlash(relative)))
		if err != nil {
			t.Fatalf("read installed %s: %v", relative, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("installed %s differs", relative)
		}
	}
	if err := executor.prepareKubernetesIdentity(record); err != nil {
		t.Fatalf("prepareKubernetesIdentity() retry after staging removal error = %v", err)
	}
}

func TestExecutorRemovesStagedKubernetesIdentityAfterPreparationFailure(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "identity failure kubernetes sysext")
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
	record, err := server.Store.Create(operation.OperationRecord{
		OperationID:                 "op-identity-fail",
		OperationKind:               "bootstrap-init",
		Scope:                       "kubeadm-state",
		Actor:                       "test",
		RequestDigest:               strings.Repeat("1", 64),
		Phase:                       "accepted",
		PhasePlan:                   []string{"accepted", "prepare-bootstrap-runtime", "bootstrap-runtime-ready", "kubeadm-init"},
		PreviousGenerationID:        "0",
		CandidateGenerationID:       "candidate-identity-fail",
		ExpectedCurrentGenerationID: "0",
		ResourceLocks:               []string{"generation:0", "kubeadm-state"},
		ExecutorPlan: &operation.ExecutorPlan{
			Phase:          "kubeadm-init",
			MarkerID:       "kubeadm-init",
			MutationScopes: []string{"kubeadm-state", "etc-kubernetes"},
			Argv:           []string{"/usr/bin/kubeadm", "init", "--config", "/etc/katl/bootstrap/kubeadm-init.yaml"},
		},
		BootstrapRequest: &operation.BootstrapRequest{
			InventoryNodeName:             "node-a",
			SystemRole:                    "control-plane",
			KubernetesPayloadVersion:      "v1.35.0",
			KubernetesBundleSource:        source,
			KubernetesBundleRef:           ref,
			BootstrapProfileRef:           "default",
			CandidateGenerationID:         "candidate-identity-fail",
			KubernetesIdentityCluster:     info.ClusterName,
			KubernetesIdentityFingerprint: info.Fingerprint,
			KubernetesIdentityDigest:      "sha256:" + strings.Repeat("f", 64),
			KubeadmInputDigest:            bootstrapInputDigest(t, server.Root),
		},
		ClientRequestID: "client-op-identity-fail",
	}, "accepted", server.clock())
	if err != nil {
		t.Fatal(err)
	}
	stagingPath := kubernetesIdentityStagingPath(server.Store.Root, record.OperationID)
	if err := kubernetesidentity.Stage(stagingPath, data); err != nil {
		t.Fatal(err)
	}
	executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult {
		t.Fatal("readiness ran after Kubernetes identity preparation failed")
		return ToolResult{}
	}
	executor.RunTool = func(context.Context, []string, func(int)) ToolResult {
		t.Fatal("kubeadm ran after Kubernetes identity preparation failed")
		return ToolResult{}
	}

	err = executor.Execute(context.Background(), record)
	if err == nil || !strings.Contains(err.Error(), "does not match accepted digest") {
		t.Fatalf("Execute() error = %v, want identity digest conflict", err)
	}
	if _, err := os.Stat(stagingPath); !os.IsNotExist(err) {
		t.Fatalf("staged identity remains after terminal preparation failure: %v", err)
	}
	failed, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !failed.Terminal || failed.RecoveryRequired || failed.Result != "failed" {
		t.Fatalf("record = %+v, want terminal refusal without repair", failed)
	}
}

func TestSubmitOperationExecutesThroughAgentExecutor(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "executor init kubernetes sysext")
	executor.BootMover = server.BootMover
	efi := server.efi
	ready := false
	var direct []string
	executor.RunEndpointLifecycle = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		direct = append(direct, argv[0])
		return ToolResult{}
	}
	executor.RunReadiness = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		assertBootstrapRuntimePrepared(t, server.Root, "bootstrap-init-01-candidate")
		if strings.Join(argv, " ") != "bootstrap-init-01-candidate /etc/katl/bootstrap/kubeadm-init.yaml" {
			t.Fatalf("readiness argv = %v, want candidate generation and kubeadm config path", argv)
		}
		ready = true
		return ToolResult{ExitStatus: 0}
	}
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		if !ready {
			t.Fatal("kubeadm ran before katl-kubeadm-ready.target gate")
		}
		if strings.Join(argv, " ") != "/usr/bin/kubeadm init --config /etc/katl/bootstrap/kubeadm-init.yaml" {
			t.Fatalf("argv = %v, want operation-scoped kubeadm config", argv)
		}
		hosts, err := os.ReadFile(filepath.Join(server.Root, "run/katl/bootstrap-init/bootstrap-init-01/hosts"))
		if err != nil || !strings.Contains(string(hosts), " node-a.example.test "+directAPIHostsMarker) {
			t.Fatalf("hosts during kubeadm init = %q, %v, want the canonical name mapped to this node", hosts, err)
		}
		started(123)
		return ToolResult{
			Stdout:     []byte("created token Bearer abc.def\n"),
			Stderr:     []byte("warning\n"),
			ExitStatus: 0,
			PID:        123,
		}
	}
	executor.RunPostHealth = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{
			Stdout:     []byte("readyz ok\n"),
			ExitStatus: 0,
		}
	}
	server.Dispatcher = executor

	req := submitRequest("req-execute")
	setSubmitRequestBundle(req, source, ref)
	req.OperationTimeout = "7s"
	req.Bootstrap.ControlPlaneEndpoint = "node-a.example.test:6443"
	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(direct, []string{directAPINFT, directAPIMount, directAPIUnmount}) {
		t.Fatalf("direct control-plane path commands = %v, want the override removed after kubeadm", direct)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if record.ExecutorPlan == nil || record.ExecutorPlan.Timeout != "7s" {
		t.Fatalf("executor plan = %+v, want operation timeout", record.ExecutorPlan)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.Phase != "record-operation-complete" {
		t.Fatalf("record = %+v, want terminal success after generation commit", record)
	}
	if !contains(record.CompletedPhases, "prepare-bootstrap-runtime") || !contains(record.CompletedPhases, "bootstrap-runtime-ready") || !contains(record.CompletedPhases, "kubeadm-init") || !contains(record.CompletedPhases, "post-kubeadm-health") || !contains(record.CompletedPhases, "record-operation-complete") {
		t.Fatalf("completed phases = %v", record.CompletedPhases)
	}
	if record.GenerationCommitState != operation.GenerationCommitCommitted || record.PostKubeadmHealthState != operation.PostKubeadmHealthPassed || record.BootHealthPending || record.ActivationState != operation.ActivationStateActiveLive {
		t.Fatalf("lifecycle state = commit %q health %q pending %v", record.GenerationCommitState, record.PostKubeadmHealthState, record.BootHealthPending)
	}
	if got := efi.observed(); got.Default != "katl-bootstrap-init-01-candidate.conf" || got.OneShot != "" {
		t.Fatalf("firmware boot variables = %+v, want the candidate as default and no one-shot", got)
	}
	if len(record.PreExecMutationMarkers) != 1 || record.PreExecMutationMarkers[0].MarkerID != "kubeadm-init" {
		t.Fatalf("markers = %+v", record.PreExecMutationMarkers)
	}
	if len(record.Invocations) != 1 {
		t.Fatalf("invocations = %+v", record.Invocations)
	}
	invocation := record.Invocations[0]
	if invocation.SystemdInvocationID != "" || invocation.UnitName != "" {
		t.Fatalf("invocation used systemd identity: %+v", invocation)
	}
	if invocation.AgentStartID != "agent-test" || invocation.ExecutorAttemptID == "" || invocation.PID != 123 || invocation.ExitStatus != 0 {
		t.Fatalf("invocation missing agent executor metadata: %+v", invocation)
	}
	if strings.Join(invocation.ChildProcess, "\x00") != strings.Join([]string{"/usr/bin/kubeadm", "init", "--config", "/etc/katl/bootstrap/kubeadm-init.yaml"}, "\x00") {
		t.Fatalf("invocation child process = %#v, want kubeadm argv", invocation.ChildProcess)
	}
	for _, scope := range []string{"etc-kubernetes", "kubelet-state", "etcd-state", "cluster-objects"} {
		if !contains(record.MutationScopes, scope) {
			t.Fatalf("mutation scopes = %v, missing %s", record.MutationScopes, scope)
		}
	}
	if !record.MutatingToolRan {
		t.Fatalf("mutation state = scopes %v ran %v", record.MutationScopes, record.MutatingToolRan)
	}
	assertBootstrapGenerationLive(t, server.Root, accepted.OperationId+"-candidate", accepted.OperationId)
	armTrialAfterLivePromotion(t, server.Root, server.BootMover, efi, accepted.OperationId+"-candidate")
	if got := readFirstArtifact(t, server.Store, record); strings.Contains(got, "abc.def") || !strings.Contains(got, "Bearer [REDACTED]") {
		t.Fatalf("artifact was not redacted: %q", got)
	}
	status, err := server.GetOperation(context.Background(), &agentapi.GetOperationRequest{OperationId: accepted.OperationId})
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Invocations) != 1 || status.Invocations[0].AgentStartId != "agent-test" || status.Invocations[0].ExitStatus != 0 {
		t.Fatalf("status invocations = %+v", status.Invocations)
	}
}

// Invocation records redact argv one element at a time, apart from the flag
// that identifies its value.
func TestRedactArgvRedactsDiscoveryHashValue(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	got := redactArgv([]string{"kubeadm", "join", "--discovery-token-ca-cert-hash", digest, "--image", digest})

	want := []string{"kubeadm", "join", "--discovery-token-ca-cert-hash", "[REDACTED DISCOVERY TOKEN HASH]", "--image", digest}
	if !slices.Equal(got, want) {
		t.Fatalf("redactArgv() = %q, want %q", got, want)
	}
}

func TestNewExecutorProvidesBundleHTTPClient(t *testing.T) {
	executor := NewExecutor(t.TempDir(), operation.Store{}, "agent-test")
	if executor.BundleClient == nil {
		t.Fatal("BundleClient = nil, want default HTTP client")
	}
}

func TestRunChildProcessCancellationStopsOwnedDescendants(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "descendant-finished")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan ToolResult, 1)
	go func() {
		done <- runChildProcess(ctx, []string{"sh", "-c", "(sleep 0.2; touch '" + marker + "') & wait"}, nil)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	result := <-done
	if result.Err == nil {
		t.Fatalf("cancelled child result = %+v", result)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("owned descendant survived cancellation: %v", err)
	}
}

func TestSubmitOperationExecutesDestructiveReset(t *testing.T) {
	server := newTestServer(t)
	writeResetGenerationZero(t, server.Root)
	writeBootSelection(t, server.Root, "1")
	writeTestFile(t, filepath.Join(server.Root, "efi/loader/entries/katl-0.conf"), "title Katl 0")
	writeTestFile(t, filepath.Join(server.Root, "efi/loader/entries/katl-1.conf"), "title Katl 1")
	writeTestFile(t, filepath.Join(server.Root, "efi/loader/entries/rescue.conf"), "title Rescue")
	writeTestFile(t, filepath.Join(server.Root, "efi/EFI/Linux/katl-0.efi"), "uki 0")
	writeTestFile(t, filepath.Join(server.Root, "efi/EFI/Linux/katl-1.EFI"), "uki 1")
	writeTestFile(t, filepath.Join(server.Root, "efi/EFI/katl/katl-root-a-1.efi"), "slot a uki")
	writeTestFile(t, filepath.Join(server.Root, "efi/EFI/katl/katl-root-b-1.EFI"), "slot b uki")
	writeTestFile(t, filepath.Join(server.Root, "efi/EFI/Linux/rescue.efi"), "rescue")
	writeTestFile(t, filepath.Join(server.Root, "efi/EFI/BOOT/BOOTX64.EFI"), "katl fallback")
	writeTestFile(t, filepath.Join(server.Root, "efi/EFI/systemd/systemd-bootx64.efi"), "systemd-boot")
	writeTestFile(t, filepath.Join(server.Root, "var/lib/katl/generations/1/sysext/kubernetes.raw"), "kubernetes")
	writeTestFile(t, filepath.Join(server.Root, "var/lib/katl/kubernetes/etc-kubernetes/admin.conf"), "cluster-admin")
	writeTestFile(t, filepath.Join(server.Root, "etc/kubernetes/manifests/kube-apiserver.yaml"), "pod")
	writeTestFile(t, filepath.Join(server.Root, "var/lib/kubelet/config.yaml"), "kubelet")
	writeTestFile(t, filepath.Join(server.Root, "var/lib/etcd/member/snap/db"), "etcd")
	writeTestFile(t, filepath.Join(server.Root, "var/lib/cni/networks/pod/last_reserved_ip"), "pod-ip")
	writeTestFile(t, filepath.Join(server.Root, "var/lib/containerd/io.containerd.metadata.v1.bolt/meta.db"), "containerd")
	if err := os.MkdirAll(filepath.Join(server.Root, "run/extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/var/lib/katl/generations/1/sysext/kubernetes.raw", filepath.Join(server.Root, "run/extensions/katl-kubernetes.raw")); err != nil {
		t.Fatal(err)
	}
	_, err := server.Store.Create(operation.OperationRecord{
		OperationID:             "old-bootstrap",
		OperationKind:           "bootstrap-init",
		Scope:                   "kubeadm-state",
		RequestDigest:           strings.Repeat("1", 64),
		Phase:                   "kubeadm-init",
		ExternalMutationStarted: true,
		MutatingToolRan:         true,
		MutationScopes:          []string{"etc-kubernetes", "kubelet-state", "etcd-state"},
	}, "accepted", time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}

	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	var poweroffArgv []string
	executor.RunPoweroff = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		poweroffArgv = slices.Clone(argv)
		records, err := server.Store.List()
		if err != nil {
			t.Fatalf("list operations before poweroff scheduling: %v", err)
		}
		for _, current := range records {
			if current.OperationKind == OperationKindDestructiveReset {
				if current.Terminal {
					t.Fatalf("destructive reset became terminal before delayed poweroff was scheduled: %+v", current)
				}
				return ToolResult{ExitStatus: 0}
			}
		}
		t.Fatal("destructive reset record missing before poweroff scheduling")
		return ToolResult{ExitStatus: 1}
	}
	server.Dispatcher = executor

	accepted, err := server.SubmitOperation(context.Background(), destructiveResetRequest("req-reset-execute"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.Phase != operation.HostBookkeepingCompletionPhase {
		t.Fatalf("record = %+v, want terminal successful reset", record)
	}
	if !reflect.DeepEqual(record.MutationScopes, destructiveResetMutationScopes) {
		t.Fatalf("mutation scopes = %v, want %v", record.MutationScopes, destructiveResetMutationScopes)
	}
	if !record.ExternalMutationStarted || !record.MutatingToolRan {
		t.Fatalf("mutation state = started %v ran %v", record.ExternalMutationStarted, record.MutatingToolRan)
	}
	if !reflect.DeepEqual(poweroffArgv, destructiveResetPoweroffArgv) {
		t.Fatalf("poweroff argv = %#v, want %#v", poweroffArgv, destructiveResetPoweroffArgv)
	}
	if !contains(record.CompletedPhases, "schedule-poweroff") || !contains(record.MutatingToolInvocations, "systemd-run katl-destructive-reset-poweroff") {
		t.Fatalf("poweroff completion evidence = phases %#v invocations %#v", record.CompletedPhases, record.MutatingToolInvocations)
	}
	if record.NextAction != "node is powering off; select installer media or PXE, then start it to reinstall" {
		t.Fatalf("next action = %q", record.NextAction)
	}
	for _, path := range []string{
		"efi/loader/entries/katl-0.conf",
		"efi/loader/entries/katl-1.conf",
		"efi/EFI/Linux/katl-0.efi",
		"efi/EFI/Linux/katl-1.EFI",
		"efi/EFI/katl/katl-root-a-1.efi",
		"efi/EFI/katl/katl-root-b-1.EFI",
		"efi/EFI/BOOT/BOOTX64.EFI",
		"efi/EFI/systemd/systemd-bootx64.efi",
	} {
		if _, err := os.Lstat(filepath.Join(server.Root, path)); !os.IsNotExist(err) {
			t.Fatalf("%s exists after destructive reset: %v", path, err)
		}
	}
	for _, path := range []string{
		"efi/loader/entries/rescue.conf",
		"efi/EFI/Linux/rescue.efi",
		"var/lib/katl/generations/1",
		"var/lib/katl/kubernetes/etc-kubernetes/admin.conf",
		"etc/kubernetes/manifests/kube-apiserver.yaml",
		"var/lib/kubelet/config.yaml",
		"var/lib/etcd/member/snap/db",
		"var/lib/cni/networks/pod/last_reserved_ip",
		"var/lib/containerd/io.containerd.metadata.v1.bolt/meta.db",
		"var/lib/katl/operations/old-bootstrap/record.json",
		"run/extensions/katl-kubernetes.raw",
	} {
		if _, err := os.Lstat(filepath.Join(server.Root, path)); err != nil {
			t.Fatalf("%s missing after destructive reset: %v", path, err)
		}
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "1" || selection.BootedGenerationID != "1" {
		t.Fatalf("boot selection = %#v, want existing generation selection preserved", selection)
	}
	machineID, err := os.ReadFile(filepath.Join(server.Root, "var/lib/katl/identity/machine-id"))
	if err != nil {
		t.Fatalf("read machine id: %v", err)
	}
	if got := strings.TrimSpace(string(machineID)); got != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("machine id = %q, want preserved install identity", got)
	}
	if _, err := os.Stat(filepath.Join(server.Root, "var/lib/katl/operations", accepted.OperationId, "record.json")); err != nil {
		t.Fatalf("current reset operation record missing: %v", err)
	}
}

func TestDestructiveResetRequiresPoweroffToBeScheduled(t *testing.T) {
	server := newTestServer(t)
	writeResetGenerationZero(t, server.Root)
	writeTestFile(t, filepath.Join(server.Root, "efi/loader/entries/katl-0.conf"), "title Katl 0")

	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	executor.RunPoweroff = func(context.Context, []string, func(int)) ToolResult {
		return ToolResult{ExitStatus: 1, Err: errors.New("systemd-run failed")}
	}
	server.Dispatcher = executor

	accepted, err := server.SubmitOperation(context.Background(), destructiveResetRequest("req-reset-poweroff-fails"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultFailedNeedsRepair || !record.RecoveryRequired {
		t.Fatalf("record = %+v, want terminal recovery-required poweroff failure", record)
	}
	if record.Phase != "destructive-reset" || !strings.Contains(record.NextAction, "power off the node manually") {
		t.Fatalf("failure handoff = phase %q next action %q", record.Phase, record.NextAction)
	}
	if _, err := os.Stat(filepath.Join(server.Root, "efi/loader/entries/katl-0.conf")); !os.IsNotExist(err) {
		t.Fatalf("Katl boot entry still exists after poweroff scheduling failed: %v", err)
	}
}

func TestRuntimeBootRootSourcesPreferActiveVMESP(t *testing.T) {
	got := runtimeBootRootSources()
	wantPrefix := []string{
		"/dev/disk/by-label/KATLEFI",
		"/dev/disk/by-id/virtio-katl-efi",
		"/dev/disk/by-id/virtio-katl-efi-part1",
	}
	if len(got) < len(wantPrefix) {
		t.Fatalf("runtime boot root sources = %#v", got)
	}
	for i, want := range wantPrefix {
		if got[i] != want {
			t.Fatalf("runtime boot root sources = %#v, want active EFI source %q at index %d", got, want, i)
		}
	}
	for _, source := range got {
		if strings.Contains(source, "by-partlabel") {
			t.Fatalf("runtime boot root sources = %#v; an installed ESP must come from efi.mount, not a label lookup", got)
		}
	}
}

func TestExecutorDispatchSurvivesClientCancellation(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	done := make(chan struct{})
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "executor cancellation kubernetes sysext")
	executor.RunReadiness = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{ExitStatus: 0}
	}
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		started(456)
		close(done)
		return ToolResult{ExitStatus: 0, PID: 456}
	}
	executor.RunPostHealth = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{ExitStatus: 0}
	}
	server.Dispatcher = executor

	ctx, cancel := context.WithCancel(context.Background())
	req := submitRequest("req-disconnect")
	setSubmitRequestBundle(req, source, ref)
	accepted, err := server.SubmitOperation(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("executor did not run after client cancellation")
	}
	waitForOperation(t, server.Store, accepted.OperationId, func(record operation.OperationRecord) bool {
		return record.Terminal && record.Result == operation.ResultSucceeded
	})
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := executor.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	if err := executor.Dispatch(context.Background(), operation.OperationRecord{OperationID: "op-after-shutdown"}); err == nil {
		t.Fatal("executor accepted dispatch after shutdown")
	}
}

func TestExecutorRecordsFailedChildProcess(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-fail")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		started(789)
		return ToolResult{
			Stderr:     []byte("certificate-key=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"),
			ExitStatus: 42,
			PID:        789,
			Err:        errors.New("exit status 42"),
		}
	}

	err := executor.Execute(context.Background(), record)
	if err == nil {
		t.Fatal("Execute succeeded, want child process error")
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || !read.RecoveryRequired || read.Result != operation.ResultFailedNeedsRepair {
		t.Fatalf("record = %+v, want terminal failed-needs-repair", read)
	}
	if strings.Contains(read.FailureReason, "0123456789abcdef") || !strings.Contains(read.FailureReason, "[REDACTED]") {
		t.Fatalf("failure reason was not redacted: %q", read.FailureReason)
	}
}

func TestExecutorMarksMissingJournalPlanTerminal(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-missing-plan")
	if _, err := server.Store.Update(record.OperationID, "clear-plan", "test-clear-plan", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.ExecutorPlan = nil
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now

	err = executor.Execute(context.Background(), record)
	if err == nil {
		t.Fatal("Execute succeeded, want missing plan error")
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || read.RecoveryRequired || read.Result != "failed" || read.Phase != "dispatch-failed" {
		t.Fatalf("record = %+v, want terminal dispatch failure", read)
	}
}

func TestExecutorRejectsMissingPlanBeforeBootstrapRuntimePrep(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	record := createBootstrapOperationWithoutPlan(t, server.Store, "op-missing-bootstrap-plan")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	executor.RunReadiness = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		t.Fatal("readiness gate ran for missing executor plan")
		return ToolResult{}
	}
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		t.Fatal("kubeadm ran for missing executor plan")
		return ToolResult{}
	}

	err := executor.Execute(context.Background(), record)
	if err == nil {
		t.Fatal("Execute succeeded, want missing plan error")
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || read.RecoveryRequired || read.Result != "failed" || read.Phase != "dispatch-failed" {
		t.Fatalf("record = %+v, want terminal dispatch failure", read)
	}
	if _, _, err := generation.ReadGeneration(server.Root, "candidate-missing-plan"); err == nil {
		t.Fatal("candidate generation was prepared before executor plan validation")
	}
}

func TestExecutorRefusesInitRecordThatReadsInputPath(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "legacy init argv")
	// An init record accepted before the init config became its own file reads
	// the input path, which no longer holds the rendered init config.
	record := createAcceptedBootstrapOperation(t, server.Store, "op-legacy-init", "candidate-legacy-init", source, ref, &operation.ExecutorPlan{
		Phase:          "kubeadm-init",
		MarkerID:       "kubeadm-init",
		MutationScopes: []string{"kubeadm-state", "etc-kubernetes"},
		Argv:           []string{"/usr/bin/kubeadm", "init", "--config", "/etc/katl/kubeadm/default/config.yaml"},
	})
	executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult {
		t.Fatal("readiness gate ran for a legacy init plan")
		return ToolResult{}
	}
	executor.RunTool = func(context.Context, []string, func(int)) ToolResult {
		t.Fatal("kubeadm ran for a legacy init plan")
		return ToolResult{}
	}

	err := executor.Execute(context.Background(), record)
	if err == nil || !strings.Contains(err.Error(), "resubmit the bootstrap") {
		t.Fatalf("Execute() error = %v, want an actionable refusal", err)
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || read.ExternalMutationStarted || read.MutatingToolRan || len(read.PreExecMutationMarkers) != 0 {
		t.Fatalf("record = %+v, want a terminal refusal before any mutation", read)
	}
	if _, _, err := generation.ReadGeneration(server.Root, "candidate-legacy-init"); err == nil {
		t.Fatal("candidate generation was prepared for a refused init plan")
	}
}

func TestExecutorStopsBeforeKubeadmWhenReadinessFails(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "readiness failure kubernetes sysext")
	record := createAcceptedBootstrapOperation(t, server.Store, "op-ready-fail", "candidate-ready-fail", source, ref, &operation.ExecutorPlan{
		Phase:          "kubeadm-init",
		MarkerID:       "kubeadm-init",
		MutationScopes: []string{"kubeadm-state", "etc-kubernetes"},
		Argv:           []string{"/usr/bin/kubeadm", "init", "--config", "/etc/katl/bootstrap/kubeadm-init.yaml"},
	})
	executor.RunReadiness = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{
			Stderr:     []byte("containerd.service failed\n"),
			ExitStatus: 1,
			Err:        errors.New("exit status 1"),
		}
	}
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		t.Fatal("kubeadm ran after readiness failure")
		return ToolResult{}
	}

	err := executor.Execute(context.Background(), record)
	if err == nil {
		t.Fatal("Execute succeeded, want readiness error")
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || !read.RecoveryRequired || read.Phase != "bootstrap-runtime-ready" || read.ExternalMutationStarted || len(read.PreExecMutationMarkers) != 0 || read.MutatingToolRan {
		t.Fatalf("record = %+v, want pre-kubeadm readiness failure", read)
	}
	if !strings.Contains(read.FailureReason, "bootstrap runtime readiness gate") {
		t.Fatalf("failure reason = %q, want readiness gate", read.FailureReason)
	}
	if got := readFirstArtifact(t, server.Store, read); !strings.Contains(got, "containerd.service failed") {
		t.Fatalf("readiness artifact = %q", got)
	}

	// The candidate stays pending with the activation links leading into it,
	// so its removal is refused and every message has to start with a reboot.
	_, status, err := generation.ReadGeneration(server.Root, "candidate-ready-fail")
	if err != nil || status.CommitState != generation.CommitStateCandidate {
		t.Fatalf("candidate status = %+v, %v, want pending candidate", status, err)
	}
	if err := server.BootMover.Remove("candidate-ready-fail"); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("Remove of linked candidate = %v, want it protected as in use", err)
	}
	const reboot = "run 'katlctl node reboot <node> --config cluster.yaml', then run 'katlctl node generations remove candidate-ready-fail <node> --config cluster.yaml'"
	if !strings.Contains(read.NextAction, reboot) {
		t.Fatalf("next action = %q, want reboot before removal", read.NextAction)
	}
	if err := server.BootMover.ValidateMutationBase(""); err == nil || !strings.Contains(err.Error(), reboot) {
		t.Fatalf("refusal = %v, want reboot before removal", err)
	}

	// A reboot empties /run, which releases the candidate.
	for _, dir := range []string{generation.DefaultExtensionsActivationDir, generation.DefaultConfextsActivationDir} {
		if err := os.RemoveAll(filepath.Join(server.Root, dir)); err != nil {
			t.Fatal(err)
		}
	}
	err = server.BootMover.ValidateMutationBase("")
	if err == nil || !strings.Contains(err.Error(), "generations remove candidate-ready-fail") || strings.Contains(err.Error(), "node reboot") {
		t.Fatalf("refusal after reboot = %v, want removal alone", err)
	}
	if err := server.BootMover.Remove("candidate-ready-fail"); err != nil {
		t.Fatal(err)
	}
	if err := server.BootMover.ValidateMutationBase(""); err != nil {
		t.Fatalf("refusal after removal = %v", err)
	}
}

func TestBootstrapReadinessReloadsSystemdAfterExtensionActivation(t *testing.T) {
	commands := bootstrapReadinessCommands("candidate-1", "/etc/katl/bootstrap/kubeadm-init.yaml")
	assertCommandOrder(
		t, commands,
		"katl-generation-activate --root=/ --generation candidate-1",
		"katlc extensions mount --root=/ --generation candidate-1",
		"systemd-confext refresh",
		"katl-generation-activate --root=/ --generation candidate-1 --observe-merge",
		"systemctl daemon-reload",
		"test -x /usr/bin/kubelet",
		"systemctl start katl-kubeadm-ready.target",
		"test -s /etc/katl/bootstrap/kubeadm-init.yaml",
	)
}

func TestControlPlaneHealthOperations(t *testing.T) {
	tests := map[string]bool{
		bootstrapplan.OperationKindInit:             true,
		bootstrapplan.OperationKindJoinControlPlane: true,
		OperationKindKubeadmControlPlaneConfig:      false,
		bootstrapplan.OperationKindJoinWorker:       false,
	}
	for kind, want := range tests {
		if got := requiresLocalControlPlaneHealth(kind); got != want {
			t.Errorf("requiresLocalControlPlaneHealth(%q) = %t, want %t", kind, got, want)
		}
	}
}

func TestExecutorPostKubeadmHealthFailureRequiresRepair(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "post health failure kubernetes sysext")
	record := createAcceptedBootstrapOperation(t, server.Store, "op-health-fail", "candidate-health-fail", source, ref, &operation.ExecutorPlan{
		Phase:          "kubeadm-init",
		MarkerID:       "kubeadm-init",
		MutationScopes: []string{"etc-kubernetes", "kubelet-state", "etcd-state", "cluster-objects"},
		Argv:           []string{"/usr/bin/kubeadm", "init", "--config", "/etc/katl/bootstrap/kubeadm-init.yaml"},
	})
	executor.RunReadiness = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{ExitStatus: 0}
	}
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		started(321)
		return ToolResult{ExitStatus: 0, PID: 321}
	}
	executor.RunPostHealth = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{
			Stderr:     []byte("readyz failed certificate-key=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"),
			ExitStatus: 1,
			Err:        errors.New("exit status 1"),
		}
	}

	err := executor.Execute(context.Background(), record)
	if err == nil {
		t.Fatal("Execute succeeded, want post-kubeadm health error")
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || !read.RecoveryRequired || read.Result != operation.ResultFailedNeedsRepair || read.Phase != "post-kubeadm-health" {
		t.Fatalf("record = %+v, want terminal post-health repair state", read)
	}
	if !read.ExternalMutationStarted || !read.MutatingToolRan || len(read.PreExecMutationMarkers) != 1 {
		t.Fatalf("mutation markers = started %v ran %v markers %+v", read.ExternalMutationStarted, read.MutatingToolRan, read.PreExecMutationMarkers)
	}
	if read.GenerationCommitState != operation.GenerationCommitCandidate || read.PostKubeadmHealthState != operation.PostKubeadmHealthFailed {
		t.Fatalf("lifecycle state = commit %q health %q", read.GenerationCommitState, read.PostKubeadmHealthState)
	}
	if read.BootHealthPending {
		t.Fatalf("bootHealthPending = true after post-health failure")
	}
	if strings.Contains(read.FailureReason, "0123456789abcdef") || !strings.Contains(read.FailureReason, "[REDACTED]") {
		t.Fatalf("failure reason was not redacted: %q", read.FailureReason)
	}
	spec, status, err := generation.ReadGeneration(server.Root, "candidate-health-fail")
	if err != nil {
		t.Fatal(err)
	}
	if status.CommitState != generation.CommitStateCandidate || status.BootState != generation.BootStatePending {
		t.Fatalf("candidate status = %#v", status)
	}
	if spec.Boot.LoaderEntryPath != "loader/entries/katl-candidate-health-fail.conf" {
		t.Fatalf("loader entry path = %q", spec.Boot.LoaderEntryPath)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "0" || selection.TargetBootGenerationID != "" || selection.TrialGenerationID != "" || selection.PendingHealthValidation {
		t.Fatalf("boot selection = %#v, want generation 0 fallback inspectable", selection)
	}
	if got := readArtifact(t, server.Store, read, "post-kubeadm-health-stderr"); strings.Contains(got, "0123456789abcdef") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("health artifact was not redacted: %q", got)
	}
	if got := readArtifact(t, server.Store, read, "post-kubeadm-health-evidence"); strings.Contains(got, "certificate-key") || !strings.Contains(got, "staticPodManifestEvidence") {
		t.Fatalf("evidence artifact = %q", got)
	}
}

func TestBootstrapPromotionFailure(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "bootstrap promotion failure")
	record := createAcceptedBootstrapOperation(t, server.Store, "op-promotion-fail", "candidate-promotion-fail", source, ref, &operation.ExecutorPlan{
		Phase:          "kubeadm-init",
		MarkerID:       "kubeadm-init",
		MutationScopes: []string{"etc-kubernetes", "kubelet-state", "etcd-state", "cluster-objects"},
		Argv:           []string{"/usr/bin/kubeadm", "init", "--config", "/etc/katl/bootstrap/kubeadm-init.yaml"},
	})
	executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
	executor.RunTool = func(_ context.Context, _ []string, started func(int)) ToolResult {
		started(321)
		return ToolResult{PID: 321}
	}
	executor.RunPostHealth = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
	executor.BootMover = server.BootMover
	efi := server.efi
	efi.defaultErr = errors.New("EFI write failed")

	err := executor.Execute(context.Background(), record)
	if err == nil || !strings.Contains(err.Error(), "EFI write failed") {
		t.Fatalf("Execute() = %v, want boot default failure", err)
	}

	failed, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !failed.Terminal || !failed.RecoveryRequired || failed.Result != operation.ResultFailedNeedsRepair || failed.BootHealthPending {
		t.Fatalf("operation = %+v, want repair without a boot trial", failed)
	}
	selection, err := generation.ReadBootSelection(server.Root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "0" || selection.TrialGenerationID != "" || selection.PendingHealthValidation {
		t.Fatalf("boot selection = %+v, want original default without a trial", selection)
	}
}

func TestSubmitOperationCommitsWorkerGenerationAfterJoinHealth(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "worker")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "worker join kubernetes sysext")
	ready := false
	executor.RunReadiness = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		assertBootstrapRuntimePreparedForRole(t, server.Root, "bootstrap-join-worker-01-candidate", "worker")
		ready = true
		return ToolResult{ExitStatus: 0}
	}
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		if !ready {
			t.Fatal("kubeadm join ran before bootstrap runtime readiness")
		}
		wantConfig := "/run/katl/bootstrap-join/bootstrap-join-worker-01/config.yaml"
		if strings.Join(argv, " ") != "/usr/bin/kubeadm join --config "+wantConfig {
			t.Fatalf("argv = %v, want worker join through operation config", argv)
		}
		configPath := filepath.Join(server.Root, strings.TrimPrefix(wantConfig, "/"))
		info, err := os.Stat(configPath)
		if err != nil {
			t.Fatalf("temporary join config was not materialized: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("temporary join config mode = %#o, want 0600", info.Mode().Perm())
		}
		assertFileContains(t, configPath, "abcdef.0123456789abcdef")
		discoveryPath := filepath.Join(filepath.Dir(configPath), "discovery.conf")
		discoveryInfo, err := os.Stat(discoveryPath)
		if err != nil {
			t.Fatalf("temporary discovery kubeconfig was not materialized: %v", err)
		}
		if discoveryInfo.Mode().Perm() != 0o600 {
			t.Fatalf("temporary discovery kubeconfig mode = %#o, want 0600", discoveryInfo.Mode().Perm())
		}
		assertFileContains(t, configPath, "kubeConfigPath: /run/katl/bootstrap-join/bootstrap-join-worker-01/discovery.conf")
		assertFileContains(t, discoveryPath, "ephemeral discovery credentials")
		started(456)
		return ToolResult{
			Stdout:     []byte("joined node using token abcdef.0123456789abcdef\n"),
			ExitStatus: 0,
			PID:        456,
		}
	}
	executor.RunPostHealth = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		if len(argv) != 1 || argv[0] != "bootstrap-join-worker" {
			t.Fatalf("post health argv = %v, want worker join kind", argv)
		}
		return ToolResult{Stdout: []byte("worker kubelet healthy\n"), ExitStatus: 0}
	}
	server.Dispatcher = executor

	req := submitRequest("req-worker-join")
	setSubmitRequestBundle(req, source, ref)
	req.OperationKind = "bootstrap-join-worker"
	req.Bootstrap.SystemRole = "worker"
	req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
	req.Bootstrap.WorkerJoinMaterial.DiscoveryKubeconfig = []byte("ephemeral discovery credentials\n")
	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	read, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || read.Result != operation.ResultSucceeded || read.PostKubeadmHealthState != operation.PostKubeadmHealthPassed || read.BootHealthPending || read.ActivationState != operation.ActivationStateActiveLive {
		t.Fatalf("record = %+v, want worker join success with persistent live generation", read)
	}
	if !contains(read.CompletedPhases, "post-kubeadm-health") || read.GenerationCommitState != operation.GenerationCommitCommitted {
		t.Fatalf("completed phases = %v commit = %q", read.CompletedPhases, read.GenerationCommitState)
	}
	assertBootstrapGenerationLive(t, server.Root, accepted.OperationId+"-candidate", accepted.OperationId)
	if got := readArtifact(t, server.Store, read, "kubeadm-join-worker-stdout"); strings.Contains(got, "abcdef.0123456789abcdef") || !strings.Contains(got, "[REDACTED BOOTSTRAP TOKEN]") {
		t.Fatalf("join stdout artifact was not redacted: %q", got)
	}
	if got := readArtifact(t, server.Store, read, "post-kubeadm-health-evidence"); strings.Contains(got, "bootstrap-init-01") || !strings.Contains(got, "joinMaterialEvidence") {
		t.Fatalf("worker health evidence = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(server.Root, "run/katl/bootstrap-join/bootstrap-join-worker-01/config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("temporary join config was not deleted after kubeadm: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(server.Root, "run/katl/bootstrap-join/bootstrap-join-worker-01/discovery.conf")); !os.IsNotExist(err) {
		t.Fatalf("temporary discovery kubeconfig was not deleted after kubeadm: %v", err)
	}
}

func TestControlPlaneJoinUsesDirectDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name              string
		existing, managed bool
	}{
		{"initial managed endpoint", false, true},
		{"initial unmanaged endpoint", false, false},
		{"replacement unmanaged endpoint", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(t)
			server.seedBootstrapRuntime(t, "control-plane")
			writeTestFile(t, filepath.Join(server.Root, "etc/hosts"), "127.0.0.1 localhost\n")
			if tc.managed {
				writeManagedEndpointTestConfig(t, server.Root)
			}
			executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
			executor.Async = false
			executor.Now = server.Now
			source, ref := configureExecutorBundle(t, executor, "v1.35.0", "control-plane join Kubernetes sysext")
			var sequence []string
			executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult {
				sequence = append(sequence, "readiness")
				return ToolResult{}
			}
			executor.RunEndpointLifecycle = func(_ context.Context, argv []string, _ func(int)) ToolResult {
				switch argv[0] {
				case directAPIMount:
					sequence = append(sequence, "direct-path-mount")
				case directAPIUnmount:
					sequence = append(sequence, "direct-path-unmount")
				case directAPINFT:
					if argv[1] != "destroy" {
						t.Fatalf("redirect configured for a hosts-only path: %v", argv)
					}
				default:
					t.Fatalf("managed endpoint lifecycle ran for direct discovery: %v", argv)
				}
				return ToolResult{}
			}
			executor.RunTool = func(_ context.Context, _ []string, started func(int)) ToolResult {
				wantPrefix := []string{"readiness", "direct-path-mount"}
				if !reflect.DeepEqual(sequence, wantPrefix) {
					t.Fatalf("sequence before kubeadm = %#v, want %#v", sequence, wantPrefix)
				}
				hosts, err := os.ReadFile(filepath.Join(server.Root, "run/katl/bootstrap-join/bootstrap-join-control-plane-01/hosts"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(hosts), "10.0.0.11 node-a.example.test "+directAPIHostsMarker) {
					t.Fatalf("direct join hosts = %s", hosts)
				}
				sequence = append(sequence, "kubeadm")
				started(456)
				return ToolResult{ExitStatus: 0, PID: 456}
			}
			executor.RunPostHealth = func(context.Context, []string, func(int)) ToolResult {
				sequence = append(sequence, "post-health")
				return ToolResult{}
			}
			server.Dispatcher = executor

			req := submitRequest("req-control-plane-managed-endpoint")
			setSubmitRequestBundle(req, source, ref)
			req.OperationKind = "bootstrap-join-control-plane"
			req.Bootstrap.ExistingClusterJoin = tc.existing
			req.Bootstrap.WorkerJoinMaterial = validControlPlaneJoinMaterial()
			req.Bootstrap.WorkerJoinMaterial.DiscoveryKubeconfig = []byte("apiVersion: v1\nkind: Config\nclusters:\n  - name: katl-discovery\n    cluster:\n      server: https://10.0.0.11:6443\nusers:\n  - name: katl-bootstrap\n    user:\n      token: ephemeral\n")
			accepted, err := server.SubmitOperation(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{
				"readiness",
				"direct-path-mount",
				"kubeadm",
				"direct-path-unmount",
				"post-health",
			}
			if !reflect.DeepEqual(sequence, want) {
				t.Fatalf("control-plane join sequence = %#v, want %#v", sequence, want)
			}
			hosts, err := os.ReadFile(filepath.Join(server.Root, "etc/hosts"))
			if err != nil {
				t.Fatal(err)
			}
			if string(hosts) != "127.0.0.1 localhost\n" {
				t.Fatalf("direct join hosts after kubeadm = %q", hosts)
			}
			record, err := server.Store.Read(accepted.OperationId)
			if err != nil {
				t.Fatal(err)
			}
			if !record.Terminal || record.Result != operation.ResultSucceeded {
				t.Fatalf("record = %+v, want successful direct endpoint join", record)
			}
			if record.BootHealthPending {
				t.Fatal("control-plane join requires a boot trial")
			}
			assertBootstrapGenerationLive(t, server.Root, record.CandidateGenerationID, record.OperationID)
			for _, phase := range []string{"kubeadm-join-control-plane", "post-kubeadm-health"} {
				if !contains(record.CompletedPhases, phase) {
					t.Fatalf("completed phases = %v, missing %s", record.CompletedPhases, phase)
				}
			}
		})
	}
}

func TestExistingClusterControlPlaneJoinPinsStableEndpointToCoordinator(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "control-plane")
	writeManagedEndpointTestConfig(t, server.Root)
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "replacement control-plane Kubernetes sysext")
	var sequence []string
	executor.RunReadiness = func(context.Context, []string, func(int)) ToolResult { return ToolResult{} }
	executor.RunEndpointLifecycle = func(_ context.Context, argv []string, _ func(int)) ToolResult {
		command := strings.Join(argv, " ")
		if len(argv) > 0 && argv[0] == managedEndpointKubectl {
			command = managedEndpointKubectl + " probe-stable-endpoint"
		}
		sequence = append(sequence, command)
		if reflect.DeepEqual(argv, []string{managedEndpointIP, "-json", "route", "get", "10.0.0.11"}) {
			return ToolResult{Stdout: []byte(`[{"dst":"10.0.0.11","dev":"enp1s0"}]`)}
		}
		return ToolResult{}
	}
	executor.RunTool = func(context.Context, []string, func(int)) ToolResult {
		sequence = append(sequence, "kubeadm")
		return ToolResult{}
	}
	executor.RunPostHealth = func(context.Context, []string, func(int)) ToolResult {
		sequence = append(sequence, "post-health")
		return ToolResult{}
	}
	server.Dispatcher = executor

	req := submitRequest("req-existing-cluster-control-plane")
	setSubmitRequestBundle(req, source, ref)
	req.OperationKind = "bootstrap-join-control-plane"
	req.Bootstrap.ExistingClusterJoin = true
	req.Bootstrap.WorkerJoinMaterial = validControlPlaneJoinMaterial()
	req.Bootstrap.WorkerJoinMaterial.DiscoveryKubeconfig = []byte("apiVersion: v1\nkind: Config\nclusters:\n  - name: katl-discovery\n    cluster:\n      server: https://10.0.0.11:6443\nusers:\n  - name: katl-bootstrap\n    user:\n      token: ephemeral\n")
	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	record, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Terminal || record.Result != operation.ResultSucceeded || record.BootstrapRequest == nil || !record.BootstrapRequest.ExistingClusterJoin {
		t.Fatalf("record = %+v, want successful existing-cluster join", record)
	}
	want := []string{
		managedEndpointIP + " -4 route flush proto 197",
		managedEndpointIP + " -6 route flush proto 197",
		managedEndpointIP + " -json route get 10.0.0.11",
		managedEndpointIP + " route add 10.40.0.10/32 via 10.0.0.11 dev enp1s0 proto 197",
		managedEndpointKubectl + " probe-stable-endpoint",
		"kubeadm",
		managedEndpointIP + " route del 10.40.0.10/32 via 10.0.0.11 dev enp1s0",
		"post-health",
	}
	if !reflect.DeepEqual(sequence, want) {
		t.Fatalf("existing-cluster join sequence = %#v, want %#v", sequence, want)
	}
	for _, phase := range []string{"suspend-managed-endpoint", "restore-managed-endpoint"} {
		if contains(record.CompletedPhases, phase) {
			t.Fatalf("existing-cluster completed phases = %v, unexpectedly includes %s", record.CompletedPhases, phase)
		}
	}
}

func TestSubmitOperationRejectsExpiredWorkerJoinMaterialBeforeMutation(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "worker")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "expired worker join kubernetes sysext")
	executor.RunReadiness = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{ExitStatus: 0}
	}
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		t.Fatal("kubeadm join ran with expired material")
		return ToolResult{}
	}
	server.Dispatcher = executor

	req := submitRequest("req-worker-join-expired-after-ready")
	setSubmitRequestBundle(req, source, ref)
	req.OperationKind = "bootstrap-join-worker"
	req.Bootstrap.SystemRole = "worker"
	req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
	req.Bootstrap.WorkerJoinMaterial.ExpiresAt = "2026-06-15T12:00:01Z"
	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	read, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || read.Result != operation.ResultFailedNeedsRepair || read.ExternalMutationStarted || read.MutatingToolRan {
		t.Fatalf("record = %+v, want terminal pre-mutation expiry failure", read)
	}
	if read.Phase != "bootstrap-runtime-ready" || !strings.Contains(read.FailureReason, "expired") {
		t.Fatalf("phase = %q failure = %q", read.Phase, read.FailureReason)
	}
}

func TestSubmitOperationPreservesFailedJoin(t *testing.T) {
	server := newTestServer(t)
	server.seedBootstrapRuntime(t, "worker")
	executor := newExecutorFor(server.BootMover, server.Root, server.Store, "agent-test")
	executor.Async = false
	executor.Now = server.Now
	source, ref := configureExecutorBundle(t, executor, "v1.35.0", "already joined worker kubernetes sysext")
	executor.RunReadiness = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		return ToolResult{ExitStatus: 0}
	}
	executor.RunTool = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		started(456)
		return ToolResult{
			Stderr:     []byte("this node has already joined the cluster\n"),
			ExitStatus: 1,
			Err:        errors.New("exit status 1"),
			PID:        456,
		}
	}
	var healthChecks int
	executor.RunPostHealth = func(ctx context.Context, argv []string, started func(int)) ToolResult {
		healthChecks++
		return ToolResult{Stdout: []byte("worker kubelet healthy\n"), ExitStatus: 0}
	}
	server.Dispatcher = executor

	req := submitRequest("req-worker-already-joined")
	setSubmitRequestBundle(req, source, ref)
	req.OperationKind = "bootstrap-join-worker"
	req.Bootstrap.SystemRole = "worker"
	req.Bootstrap.WorkerJoinMaterial = validWorkerJoinMaterial()
	accepted, err := server.SubmitOperation(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	read, err := server.Store.Read(accepted.OperationId)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || read.Result != operation.ResultFailedNeedsRepair || !read.RecoveryRequired {
		t.Fatalf("record = %+v, want failed join preserved for repair", read)
	}
	if healthChecks != 0 {
		t.Fatalf("post-health checks = %d after failed kubeadm", healthChecks)
	}
}

func TestAuditStartupClassifiesInterruptedOperation(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-interrupted")
	startedAt := server.Now()
	if _, err := server.Store.Update(record.OperationID, "marker-start", "pre-exec-mutation", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.ExternalMutationStarted = true
		record.PreExecMutationMarkers = append(record.PreExecMutationMarkers, operation.PreExecMutationMarker{
			MarkerID:   "marker-start",
			Phase:      "kubeadm-init",
			Tool:       "kubeadm",
			ArgvDigest: strings.Repeat("1", 64),
			MarkedAt:   startedAt,
		})
		record.Phase = "kubeadm-init"
		record.UpdatedAt = startedAt
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}

	report, err := AuditStartup(server.Store, server.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Operations) != 1 || report.Operations[0].StaleClass != operation.StalePostMutation {
		t.Fatalf("report = %+v, want stale-post-mutation", report)
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.RecoveryRequired || read.Result != operation.ResultFailedNeedsRepair {
		t.Fatalf("record = %+v, want recovery-required failed-needs-repair", read)
	}
}

func TestStartupEndsAcceptedButNotStartedOperation(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-not-started")
	bundle, err := kubernetesidentity.Generate(kubernetesidentity.GenerateOptions{ClusterName: "homelab", Now: server.clock()})
	if err != nil {
		t.Fatal(err)
	}
	data, err := kubernetesidentity.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	stagingPath := kubernetesIdentityStagingPath(server.Store.Root, record.OperationID)
	if err := kubernetesidentity.Stage(stagingPath, data); err != nil {
		t.Fatal(err)
	}

	report, err := AuditStartup(server.Store, server.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Operations) != 1 || report.Operations[0].StaleClass != operation.StaleAmbiguous {
		t.Fatalf("report = %+v, want stale-ambiguous before terminal not-started classification", report)
	}
	if err := recoverInterruptedOperations(server.BootMover, server.Store, server.Now(), nil); err != nil {
		t.Fatal(err)
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !read.Terminal || read.Result != operation.ResultFailed || read.RecoveryRequired || read.NextAction == "" {
		t.Fatalf("record = %+v, want the never-started operation failed with nothing to repair", read)
	}
	if _, err := os.Stat(stagingPath); !os.IsNotExist(err) {
		t.Fatalf("staged identity remains after startup terminalized operation: %v", err)
	}
}

func TestAuditStartupCompletesBootstrapWait(t *testing.T) {
	server := newTestServer(t)
	record, err := server.Store.Create(operation.OperationRecord{
		OperationID: "op-interrupted-bootstrap-wait", OperationKind: "bootstrap-init", Scope: "kubeadm-state", Actor: "test", RequestDigest: strings.Repeat("1", 64),
		BootstrapRequest: &operation.BootstrapRequest{InventoryNodeName: "node-a", SystemRole: "control-plane", KubernetesPayloadVersion: "v1.35.0", KubernetesBundleSource: "https://example.test", KubernetesBundleRef: "example.test/kubernetes:v1.35.0", BootstrapProfileRef: "default", ControlPlaneEndpoint: "api.example.test:6443"},
		ExecutorPlan:     &operation.ExecutorPlan{Phase: "kubeadm-init", MarkerID: "kubeadm-init", Argv: []string{"/usr/bin/kubeadm", "init"}},
		Phase:            "post-kubeadm-health", PhasePlan: []string{"accepted", "kubeadm-init", "post-kubeadm-health"}, CompletedPhases: []string{"accepted", "kubeadm-init"}, PhaseIndex: 2, ExternalMutationStarted: true,
	}, "started", server.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AuditStartup(server.Store, server.Now()); err != nil {
		t.Fatal(err)
	}
	interrupted, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if !bootstrapContinuationEligible(interrupted) || interrupted.CompletedAt == nil || !interrupted.RecoveryRequired {
		t.Fatalf("interrupted bootstrap still appears active: %+v", interrupted)
	}
	if _, err := AuditStartup(server.Store, server.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	repeated, err := server.Store.Read(record.OperationID)
	if err != nil || repeated.RecordRevision != interrupted.RecordRevision {
		t.Fatalf("completed interruption changed on repeated startup: record=%+v err=%v", repeated, err)
	}
}

func TestAuditStartupPreservesLiveAgentChild(t *testing.T) {
	server := newTestServer(t)
	record := createAgentOperation(t, server.Store, "op-live-child")
	startedAt := server.Now()
	if _, err := server.Store.Update(record.OperationID, "child-start", "child-process-started", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.ExternalMutationStarted = true
		record.PreExecMutationMarkers = append(record.PreExecMutationMarkers, operation.PreExecMutationMarker{
			MarkerID:   "marker-live",
			Phase:      "kubeadm-init",
			Tool:       "kubeadm",
			ArgvDigest: strings.Repeat("1", 64),
			MarkedAt:   startedAt,
		})
		record.Invocations = append(record.Invocations, operation.InvocationRecord{
			InvocationID:      "marker-live",
			AgentStartID:      "previous-agent",
			ExecutorAttemptID: "executor-live",
			BootID:            currentBootID(),
			PID:               os.Getpid(),
			StartedAt:         startedAt,
			Result:            "started",
		})
		record.Phase = "kubeadm-init"
		record.UpdatedAt = startedAt
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}

	report, err := AuditStartup(server.Store, server.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Operations) != 1 || report.Operations[0].StaleClass != operation.StaleNotStale {
		t.Fatalf("report = %+v, want not-stale", report)
	}
	read, err := server.Store.Read(record.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if read.RecoveryRequired {
		t.Fatalf("record = %+v, want live child left unclassified", read)
	}
}

func createAgentOperation(t *testing.T, store operation.Store, id string) operation.OperationRecord {
	t.Helper()
	record, err := store.Create(operation.OperationRecord{
		OperationID:   id,
		OperationKind: "bootstrap-init",
		Scope:         "kubeadm-state",
		Actor:         "test",
		RequestDigest: strings.Repeat("1", 64),
		Phase:         "accepted",
		PhasePlan:     []string{"accepted", "kubeadm-init"},
		ResourceLocks: []string{"generation-state.lock", "kubeadm-state.lock"},
		ExecutorPlan: &operation.ExecutorPlan{
			Phase:          "kubeadm-init",
			MarkerID:       "kubeadm-init",
			MutationScopes: []string{"kubeadm-state", "etc-kubernetes"},
			Argv:           []string{"/usr/bin/kubeadm", "init", "--config", "/etc/katl/kubeadm/init.yaml"},
		},
		ClientRequestID: "client-" + id,
	}, "accepted", time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func createBootstrapOperationWithoutPlan(t *testing.T, store operation.Store, id string) operation.OperationRecord {
	t.Helper()
	return createAcceptedBootstrapOperation(t, store, id, "candidate-missing-plan", "", "", nil)
}

func createAcceptedBootstrapOperation(t *testing.T, store operation.Store, id string, candidate string, bundleSource string, bundleRef string, plan *operation.ExecutorPlan) operation.OperationRecord {
	t.Helper()
	root := filepath.Clean(filepath.Join(store.Root, "../../../.."))
	inputDigest := bootstrapInputDigest(t, root)
	record, err := store.Create(operation.OperationRecord{
		OperationID:                 id,
		OperationKind:               "bootstrap-init",
		Scope:                       "kubeadm-state",
		Actor:                       "test",
		RequestDigest:               strings.Repeat("1", 64),
		Phase:                       "accepted",
		PhasePlan:                   []string{"accepted", "prepare-bootstrap-runtime", "bootstrap-runtime-ready", "kubeadm-init"},
		PreviousGenerationID:        "0",
		CandidateGenerationID:       candidate,
		ExpectedCurrentGenerationID: "0",
		ResourceLocks:               []string{"generation:0", "kubeadm-state"},
		ExecutorPlan:                plan,
		BootstrapRequest: &operation.BootstrapRequest{
			KubeadmInputDigest:       inputDigest,
			InventoryNodeName:        "node-a",
			SystemRole:               "control-plane",
			KubernetesPayloadVersion: "v1.35.0",
			KubernetesBundleSource:   bundleSource,
			KubernetesBundleRef:      bundleRef,
			BootstrapProfileRef:      "default",
			CandidateGenerationID:    candidate,
		},
		ClientRequestID: "client-" + id,
	}, "accepted", time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func bootstrapInputDigest(t *testing.T, root string) string {
	t.Helper()
	configuration, err := configapply.ReadGenerationConfiguration(root, "0")
	if err != nil {
		t.Fatal(err)
	}
	selected := configuration.Kubeadm
	inputDigest, err := selected.InputDigest()
	if err != nil {
		t.Fatal(err)
	}
	return inputDigest
}

func configureExecutorBundle(t *testing.T, executor *Executor, payloadVersion string, payload string) (string, string) {
	t.Helper()
	executor.ConfigureLocalAPI = func(context.Context, string, operation.BootstrapRequest, ToolRunner) error { return nil }
	fixture := writeExecutorKubernetesBundleFixture(t, payloadVersion, payload)
	server := httptest.NewTLSServer(http.FileServer(http.Dir(fixture.root)))
	t.Cleanup(server.Close)
	executor.BundleClient = server.Client()
	return server.URL, fixture.ref
}

func setSubmitRequestBundle(req *agentapi.SubmitOperationRequest, source string, ref string) {
	req.Bootstrap.KubernetesBundleSource = source
	req.Bootstrap.KubernetesBundleRef = ref
}

type executorKubernetesBundleFixture struct {
	root string
	ref  string
}

func writeExecutorKubernetesBundleFixture(t *testing.T, payloadVersion string, payload string) executorKubernetesBundleFixture {
	t.Helper()
	sourceDir := t.TempDir()
	outputDir := t.TempDir()
	rawPath := filepath.Join(sourceDir, "katl-kubernetes-"+payloadVersion+".raw")
	image := extensionimagetest.KatlSysext(t, "katl-kubernetes", payload)
	if err := os.WriteFile(rawPath, image, 0o600); err != nil {
		t.Fatal(err)
	}
	meta := artifact.LocalMeta{
		Name:           sysextcatalog.KubernetesName,
		Kind:           artifact.ArtifactSysext,
		Format:         "sysext",
		Path:           filepath.Base(rawPath),
		SizeBytes:      int64(len(image)),
		SHA256:         digestBytes(image),
		Version:        payloadVersion + "-build.1",
		PayloadVersion: payloadVersion,
		Architecture:   "x86_64",
		SourceRepo: &artifact.SourceRepo{
			ID:      "kubernetes",
			BaseURL: "https://pkgs.k8s.io/core:/stable:/v1.35/rpm/",
			Minor:   "v1.35",
		},
		PackageVersions: map[string]string{
			"cri-tools": "0:" + strings.TrimPrefix(payloadVersion, "v") + "-150500.1.1",
			"kubeadm":   "0:" + strings.TrimPrefix(payloadVersion, "v") + "-150500.1.1",
			"kubectl":   "0:" + strings.TrimPrefix(payloadVersion, "v") + "-150500.1.1",
			"kubelet":   "0:" + strings.TrimPrefix(payloadVersion, "v") + "-150500.1.1",
		},
		RuntimeInterface: "katl-runtime-1",
		CompatibleRuntime: &artifact.Compat{
			Interface:    "katl-runtime-1",
			ArtifactPath: filepath.Join(sourceDir, "katl-runtime-root.squashfs"),
		},
		Created: "2026-06-15T12:00:00Z",
	}
	metadataPath := rawPath + ".json"
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metadataPath, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	staged, err := sysextcatalog.StageKubernetesSysext(sysextcatalog.StageRequest{
		MetadataPath: metadataPath,
		OutputDir:    outputDir,
	})
	if err != nil {
		t.Fatalf("StageKubernetesSysext() error = %v", err)
	}
	return executorKubernetesBundleFixture{
		root: outputDir,
		ref:  payloadVersion + "@" + staged.BundleManifestDigest,
	}
}

func readFirstArtifact(t *testing.T, store operation.Store, record operation.OperationRecord) string {
	t.Helper()
	if len(record.DiagnosticArtifacts) == 0 {
		t.Fatal("record has no diagnostic artifacts")
	}
	path := filepath.Join(store.Root, record.OperationID, record.DiagnosticArtifacts[0].Path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func readArtifact(t *testing.T, store operation.Store, record operation.OperationRecord, artifactID string) string {
	t.Helper()
	for _, artifact := range record.DiagnosticArtifacts {
		if artifact.ArtifactID != artifactID {
			continue
		}
		data, err := os.ReadFile(filepath.Join(store.Root, record.OperationID, artifact.Path))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	t.Fatalf("record has no artifact %s: %+v", artifactID, record.DiagnosticArtifacts)
	return ""
}

func waitForOperation(t *testing.T, store operation.Store, operationID string, done func(operation.OperationRecord) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		record, err := store.Read(operationID)
		if err == nil && done(record) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	record, _ := store.Read(operationID)
	t.Fatalf("operation %s did not reach expected state: %+v", operationID, record)
}

func seedBootstrapRuntimeRoot(t *testing.T, root string) {
	t.Helper()
	seedBootstrapRuntimeRootForRole(t, root, "control-plane")
}

func writeResetGenerationZero(t *testing.T, root string) {
	t.Helper()
	spec := generation.GenerationSpec{
		APIVersion:     generation.APIVersion,
		Kind:           "GenerationSpec",
		GenerationID:   "0",
		RuntimeVersion: "0.1.0",
		Root: generation.RootSelection{
			Slot:                  "root-a",
			PartitionUUID:         "11111111-2222-3333-4444-555555555555",
			RuntimeVersion:        "0.1.0",
			RuntimeInterface:      "katl-runtime-1",
			Architecture:          "x86_64",
			RuntimeArtifactSHA256: strings.Repeat("a", 64),
		},
		Boot: generation.BootSelection{
			UKIPath:         "/efi/EFI/Linux/katl-0.efi",
			LoaderEntryPath: "loader/entries/katl-0.conf",
		},
		KernelCommandLine: []string{"katl.generation=0"},
		CreatedAt:         time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC),
	}
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
}

func seedBootstrapRuntimeRootForRole(t *testing.T, root string, role string) {
	t.Helper()
	record, err := generation.NewFirstInstallRecord(generation.FirstInstallRequest{
		Root: generation.RootSelection{
			RuntimeVersion:        "0.1.0",
			RuntimeInterface:      "katl-runtime-1",
			Architecture:          "x86_64",
			Slot:                  "root-a",
			PartitionUUID:         "11111111-2222-3333-4444-555555555555",
			RuntimeArtifactSHA256: testSHA(testBootRootImage()),
		},
		GenerationID: "0",
		UKIPath:      "/efi/EFI/Linux/katl-0.efi",
		GeneratedConfext: generation.GeneratedConfext{
			Name:           "katl-node",
			Path:           "/var/lib/katl/generations/0/confext",
			ActivationPath: "/run/confexts/katl-node",
			SHA256:         strings.Repeat("b", 64),
			Compatibility: generation.ConfextCompatibility{
				ID:           "katlos",
				VersionID:    "0.1.0",
				ConfextLevel: 1,
			},
		},
		CreatedAt: time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := generation.SpecFromRecord(record)
	spec.Boot.LoaderEntryPath = "loader/entries/katl-0.conf"
	writeTestBootDisk(t, root, spec.Root.PartitionUUID)
	writeTestBootArtifacts(t, root, spec)
	digest, err := generation.CanonicalSpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, generation.StatusFromRecord(record, digest), generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "var/lib/katl/generations/0/confext/etc/systemd/network/80-test-dhcp.network"), "[Match]\nName=en*\n\n[Network]\nDHCP=yes\n")
	writeTestFile(t, filepath.Join(root, "var/lib/katl/generations/0/confext/etc/extension-release.d/extension-release.katl-node"), "ID=katlos\n")
	writeTestFile(t, filepath.Join(root, "var/lib/katl/identity/machine-id"), "0123456789abcdef0123456789abcdef\n")
	writeBootSelection(t, root, "0")
	configuration := validVolumeStatusManifest()
	configuration.Node = bootstrapRuntimeManifest(role).Node
	configuration.Node.Identity.SSH = validVolumeStatusManifest().Node.Identity.SSH
	if err := configapply.WriteGenerationManifest(root, "0", configuration); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.WriteClusterIntent(installer.ClusterIntentRequest{
		TargetRoot:         root,
		Manifest:           bootstrapRuntimeManifest(role),
		KubeadmConfigs:     bootstrapRuntimeKubeadmConfigs(role),
		KubernetesVersion:  "v1.35.0",
		GenerationID:       "0",
		RequestDigest:      strings.Repeat("c", 64),
		InstalledAt:        time.Date(2026, 6, 15, 11, 5, 0, 0, time.UTC),
		TargetDiskStableID: "/dev/disk/by-id/test-root",
	}); err != nil {
		t.Fatal(err)
	}
}

func bootstrapRuntimeManifest(role string) manifest.Manifest {
	return manifest.Manifest{
		APIVersion: manifest.APIVersion,
		Kind:       manifest.Kind,
		Node: manifest.NodeConfig{
			Identity:   manifest.NodeIdentity{Hostname: "node-a"},
			SystemRole: role,
			Kubernetes: manifest.KubernetesConfig{
				Kubeadm: manifest.KubeadmReference{ConfigRef: "default"},
			},
			Bootstrap: &manifest.BootstrapIntent{
				ClusterName:          "lab",
				InventoryNodeName:    "node-a",
				ControlPlaneEndpoint: "node-a.example.test:6443",
				BootstrapProfileRef:  "default",
				ProfileResolvedID:    "kubeadm:default",
			},
		},
		KatlosImage: manifest.KatlosImage{
			SHA256:           strings.Repeat("d", 64),
			Version:          "0.1.0",
			Architecture:     "x86_64",
			RuntimeInterface: "katl-runtime-1",
			Role:             "install",
		},
	}
}

func bootstrapRuntimeKubeadmConfigs(role string) map[string]kubeadmconfig.Plan {
	kind := "InitConfiguration"
	content := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n---\napiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\n"
	documents := []kubeadmconfig.Document{
		{APIVersion: "kubeadm.k8s.io/v1beta4", Kind: "InitConfiguration"},
		{APIVersion: "kubeadm.k8s.io/v1beta4", Kind: "ClusterConfiguration"},
	}
	if role == "worker" {
		kind = "JoinConfiguration"
		content = "apiVersion: kubeadm.k8s.io/v1beta4\nkind: JoinConfiguration\n"
		documents = []kubeadmconfig.Document{{APIVersion: "kubeadm.k8s.io/v1beta4", Kind: kind}}
	}
	return map[string]kubeadmconfig.Plan{
		"default": {
			Name: "default",
			Config: kubeadmconfig.File{
				RenderPath: "/etc/katl/kubeadm/default/config.yaml",
				Content:    []byte(content),
			},
			Documents: documents,
		},
	}
}

func assertBootstrapRuntimePrepared(t *testing.T, root string, candidate string) {
	t.Helper()
	assertBootstrapRuntimePreparedForRole(t, root, candidate, "control-plane")
}

func assertBootstrapRuntimePreparedForRole(t *testing.T, root string, candidate string, role string) {
	t.Helper()
	spec, status, err := generation.ReadGeneration(root, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if status.CommitState != generation.CommitStateCandidate || status.BootState != generation.BootStatePending {
		t.Fatalf("candidate status = %#v", status)
	}
	if len(spec.Sysexts) != 1 || spec.Sysexts[0].PayloadVersion != "v1.35.0" {
		t.Fatalf("candidate sysexts = %#v", spec.Sysexts)
	}
	kind := "InitConfiguration"
	if role == "worker" {
		kind = "JoinConfiguration"
	}
	assertFileContains(t, filepath.Join(root, "var/lib/katl/generations", candidate, "confext/etc/katl/kubeadm/default/config.yaml"), kind)
	assertFileContains(t, filepath.Join(root, "var/lib/katl/generations", candidate, "confext/etc/katl/bootstrap-runtime.json"), `"systemRole": "`+role+`"`)
	assertFileContains(t, filepath.Join(root, "run/katl/activated-generation"), candidate)
	// Readiness mounts the payload, so preparing leaves it out of the merge.
	if _, err := os.Lstat(filepath.Join(root, "run/extensions/katl-kubernetes.raw")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Kubernetes payload is set to merge: %v", err)
	}
	selection, err := generation.ReadBootSelection(root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != "0" || selection.TargetBootGenerationID != "" || selection.TrialGenerationID != "" {
		t.Fatalf("boot selection changed = %#v", selection)
	}
	if _, err := os.Lstat(filepath.Join(root, "etc/systemd/system/multi-user.target.wants/katl-kubeadm-ready.target")); !os.IsNotExist(err) {
		t.Fatalf("katl-kubeadm-ready.target was enabled: %v", err)
	}
}

func assertBootstrapGenerationLive(t *testing.T, root string, candidate string, operationID string) {
	t.Helper()
	spec, status, err := generation.ReadGeneration(root, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if status.CommitState != generation.CommitStateCommitted || status.BootState != generation.BootStateGood || status.HealthState != generation.HealthStateHealthy || status.CommittedAt == nil || status.CommittedByOperation != operationID {
		t.Fatalf("candidate status = %#v, want healthy live generation by %s", status, operationID)
	}
	if spec.Boot.LoaderEntryPath != "loader/entries/katl-"+candidate+".conf" {
		t.Fatalf("loader entry path = %q", spec.Boot.LoaderEntryPath)
	}
	assertFileContains(t, filepath.Join(root, "efi", spec.Boot.LoaderEntryPath), "katl.generation="+candidate)
	selection, err := generation.ReadBootSelection(root)
	if err != nil {
		t.Fatal(err)
	}
	if selection.DefaultGenerationID != candidate ||
		selection.ActiveGenerationID != candidate ||
		selection.TargetBootGenerationID != "" ||
		selection.TrialGenerationID != "" ||
		selection.PreviousKnownGoodGenerationID != "0" ||
		selection.BootedGenerationID != "0" ||
		selection.PendingHealthValidation ||
		selection.PersistentDefaultPromotion != generation.DefaultPromotionDone ||
		selection.PendingTransactionID != "" {
		t.Fatalf("boot selection = %#v, want generation %s active and persistent", selection, candidate)
	}
	if selection.TargetBootEntry != "" || selection.TrialBootEntry != "" || selection.DefaultBootEntry != spec.Boot.LoaderEntryPath || selection.BootedBootEntry == spec.Boot.LoaderEntryPath {
		t.Fatalf("boot entries = %#v, want candidate default without a reboot", selection)
	}
}

func assertFileContains(t *testing.T, path string, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), want) {
		t.Fatalf("%s = %q, want %q", path, data, want)
	}
}

func assertSymlinkTarget(t *testing.T, path string, want string) {
	t.Helper()
	got, err := os.Readlink(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("symlink %s -> %s, want %s", path, got, want)
	}
}

func assertSymlinkTargetPrefix(t *testing.T, path string, wantPrefix string) {
	t.Helper()
	got, err := os.Readlink(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("symlink %s -> %s, want prefix %s", path, got, wantPrefix)
	}
}

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// writeTestLoaderEntry stores the loader entry the spec's generation boots
// through, rendered by the production renderer, on the ESP under root.
func writeTestLoaderEntry(t *testing.T, root string, spec generation.GenerationSpec) {
	t.Helper()
	entry, err := generation.RenderEntry(generation.LoaderRequest{
		Record:    generation.RecordFromSplit(spec, generation.GenerationStatus{}),
		MachineID: testMachineID,
	})
	if err != nil {
		t.Fatalf("RenderEntry(%s) error = %v", spec.GenerationID, err)
	}
	writeTestFile(t, filepath.Join(root, "efi", spec.Boot.LoaderEntryPath), entry.Content)
}
