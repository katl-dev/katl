package status

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

func TestRedactSourceRemovesCredentialsAndQuery(t *testing.T) {
	got := RedactSource("https://user:secret@example.invalid/path/katlos.squashfs?token=secret#frag")
	want := "https://example.invalid/path/katlos.squashfs"
	if got != want {
		t.Fatalf("RedactSource() = %q, want %q", got, want)
	}
}

func TestRedactErrorRemovesEmbeddedURLSecrets(t *testing.T) {
	got := RedactError(errors.New("download failed: https://user:secret@example.invalid/path?token=secret"))
	want := "download failed: https://example.invalid/path"
	if got != want {
		t.Fatalf("RedactError() = %q, want %q", got, want)
	}
}

func TestReadFileRejectsUnsupportedEnvelopeVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	data, err := persistedrecord.MarshalEnvelope(persistedrecord.Envelope{
		RecordType:    RecordType,
		RecordVersion: 2,
		Payload:       []byte("{}\n"),
	})
	if err != nil {
		t.Fatalf("MarshalEnvelope() error = %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write status: %v", err)
	}
	_, err = ReadFile(path)
	if err == nil || !strings.Contains(err.Error(), "unsupported persisted record") {
		t.Fatalf("ReadFile() error = %v, want unsupported persisted record", err)
	}
}

func TestValidateCleanGenerationZeroRejectsOperationMutationEvidence(t *testing.T) {
	root := t.TempDir()
	writeCleanGenerationZero(t, root)
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	_, err = store.Create(operation.OperationRecord{
		OperationID:             "bootstrap-001",
		OperationKind:           "bootstrap-init",
		Scope:                   "kubeadm-state",
		RequestDigest:           "sha256:" + strings.Repeat("1", 64),
		PreviousGenerationID:    "0",
		CandidateGenerationID:   "1",
		MutatingToolRan:         true,
		MutatingToolInvocations: []string{"kubeadm init"},
	}, "accepted", time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	err = ValidateCleanGenerationZero(root, "0")
	if err == nil || !strings.Contains(err.Error(), "operation bootstrap-001 has mutation evidence") {
		t.Fatalf("ValidateCleanGenerationZero() error = %v, want operation mutation refusal", err)
	}
}

func TestValidateCleanPreBootstrapGenerationAllowsAcceptedOperation(t *testing.T) {
	root := t.TempDir()
	writeCleanGenerationZero(t, root)
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	_, err = store.Create(operation.OperationRecord{
		OperationID:           "bootstrap-accepted",
		OperationKind:         "bootstrap-init",
		Scope:                 "kubeadm-state",
		RequestDigest:         strings.Repeat("1", 64),
		PreviousGenerationID:  "0",
		CandidateGenerationID: "1",
		Phase:                 "accepted",
	}, "accepted", time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := ValidateCleanGenerationZero(root, "0"); err == nil || !strings.Contains(err.Error(), "stale mutation evidence") {
		t.Fatalf("ValidateCleanGenerationZero() error = %v, want generic refusal", err)
	}
	if err := ValidateCleanPreBootstrapGenerationForOperation(root, "0", "bootstrap-accepted"); err != nil {
		t.Fatalf("ValidateCleanPreBootstrapGenerationForOperation() error = %v", err)
	}
	if _, err := store.Update("bootstrap-accepted", "marker-start", "pre-exec-mutation", func(record operation.OperationRecord) (operation.OperationRecord, error) {
		record.ExternalMutationStarted = true
		return record, nil
	}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if err := ValidateCleanPreBootstrapGenerationForOperation(root, "0", "bootstrap-accepted"); err == nil || !strings.Contains(err.Error(), "mutation evidence") {
		t.Fatalf("ValidateCleanPreBootstrapGenerationForOperation() error = %v, want mutation refusal", err)
	}
}

func TestValidateCleanGenerationZeroAllowsRenderedKubeadmInput(t *testing.T) {
	root := t.TempDir()
	writeCleanGenerationZero(t, root)
	writeFile(t, root, "etc/katl/kubeadm/control-plane/config.yaml", "apiVersion: kubeadm.k8s.io/v1beta4\n")
	writeFile(t, root, "var/lib/katl/generations/0/confext/etc/katl/kubeadm/control-plane/config.yaml", "apiVersion: kubeadm.k8s.io/v1beta4\n")

	if err := ValidateCleanGenerationZero(root, "0"); err != nil {
		t.Fatalf("ValidateCleanGenerationZero() error = %v, want rendered kubeadm input allowed", err)
	}
}

func TestValidateCleanGenerationZeroAllowsNonKubernetesSysext(t *testing.T) {
	root := t.TempDir()
	writeCleanGenerationZeroWithSysexts(t, root, []generation.ExtensionRef{{
		Name:           "endpoint-advertiser",
		ActivationPath: "/run/extensions/katl-endpoint-advertiser.raw",
	}})

	if err := ValidateCleanGenerationZero(root, "0"); err != nil {
		t.Fatalf("ValidateCleanGenerationZero() error = %v, want endpoint advertiser allowed", err)
	}
}

func TestValidateCleanGenerationZeroRejectsKubernetesSysext(t *testing.T) {
	root := t.TempDir()
	writeCleanGenerationZeroWithSysexts(t, root, []generation.ExtensionRef{{
		Name:           "kubernetes",
		ActivationPath: "/run/extensions/katl-kubernetes.raw",
	}})

	err := ValidateCleanGenerationZero(root, "0")
	if err == nil || !strings.Contains(err.Error(), "selected Kubernetes sysexts are forbidden") {
		t.Fatalf("ValidateCleanGenerationZero() error = %v, want Kubernetes sysext refusal", err)
	}
}

func TestValidateCleanPreBootstrapGenerationAllowsHostUpgradeButRejectsKubeadmMutation(t *testing.T) {
	root := t.TempDir()
	currentGeneration := "katlos-2026.7.0-dev.25"
	writeCleanGeneration(t, root, currentGeneration, []generation.ExtensionRef{{
		Name:           "endpoint-advertiser",
		ActivationPath: "/run/extensions/katl-endpoint-advertiser.raw",
	}})
	store, err := operation.NewStore(filepath.Join(root, "var/lib/katl/operations"))
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	hostUpgradeCompletedAt := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	_, err = store.Create(operation.OperationRecord{
		OperationID:             "host-upgrade-1",
		OperationKind:           "host-upgrade",
		Scope:                   "host-generation",
		RequestDigest:           strings.Repeat("1", 64),
		ExternalMutationStarted: true,
		MutationScopes:          []string{"runtime-root", "runtime-uki", "boot-selection"},
		HostUpgradeRequest: &operation.HostUpgrade{
			ImageLocalRef:         "host-upgrade.squashfs",
			CandidateGenerationID: currentGeneration,
		},
		Terminal:    true,
		Result:      operation.ResultSucceeded,
		CompletedAt: &hostUpgradeCompletedAt,
	}, "accepted", hostUpgradeCompletedAt)
	if err != nil {
		t.Fatalf("create host upgrade operation: %v", err)
	}
	if err := ValidateCleanPreBootstrapGeneration(root, currentGeneration); err != nil {
		t.Fatalf("ValidateCleanPreBootstrapGeneration() error = %v, want host upgrade allowed", err)
	}
	_, err = store.Create(operation.OperationRecord{
		OperationID:             "bootstrap-failed",
		OperationKind:           "bootstrap-init",
		Scope:                   "kubeadm-state",
		RequestDigest:           strings.Repeat("2", 64),
		ExternalMutationStarted: true,
		MutationScopes:          []string{"etc-kubernetes"},
	}, "accepted", time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("create bootstrap operation: %v", err)
	}
	err = ValidateCleanPreBootstrapGeneration(root, currentGeneration)
	if err == nil || !strings.Contains(err.Error(), "bootstrap-failed has mutation evidence") {
		t.Fatalf("ValidateCleanPreBootstrapGeneration() error = %v, want kubeadm mutation refusal", err)
	}
}

func writeCleanGenerationZero(t *testing.T, root string) {
	t.Helper()
	writeCleanGenerationZeroWithSysexts(t, root, nil)
}

func writeCleanGenerationZeroWithSysexts(t *testing.T, root string, sysexts []generation.ExtensionRef) {
	t.Helper()
	writeCleanGeneration(t, root, "0", sysexts)
}

func writeCleanGeneration(t *testing.T, root string, generationID string, sysexts []generation.ExtensionRef) {
	t.Helper()
	for i := range sysexts {
		sysexts[i].Path = "/var/lib/katl/generations/" + generationID + "/sysext/" + sysexts[i].Name + ".raw"
		sysexts[i].SHA256 = strings.Repeat("c", 64)
		sysexts[i].ArtifactVersion = "0.1.0"
		sysexts[i].PayloadVersion = "0.1.0"
		sysexts[i].Architecture = "x86_64"
		sysexts[i].Compatibility.RuntimeInterfaces = []string{"katl-runtime-1"}
	}
	record := generation.Record{
		APIVersion:     generation.APIVersion,
		Kind:           generation.Kind,
		GenerationID:   generationID,
		RuntimeVersion: "0.1.0",
		Root: generation.RootSelection{
			Slot:                  "root-a",
			PartitionUUID:         "11111111-2222-3333-4444-555555555555",
			RuntimeVersion:        "0.1.0",
			RuntimeInterface:      "katl-runtime-1",
			Architecture:          "x86_64",
			RuntimeArtifactSHA256: strings.Repeat("b", 64),
		},
		Boot: generation.BootSelection{
			UKIPath: "/efi/EFI/Linux/katl-0.efi",
		},
		Sysexts:   sysexts,
		CreatedAt: time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC),
	}
	spec := generation.SpecFromRecord(record)
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStatePending, generation.HealthStateUnknown, record.CreatedAt)
	if err != nil {
		t.Fatalf("NewGenerationStatus() error = %v", err)
	}
	if err := generation.WriteGeneration(root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatalf("WriteGeneration() error = %v", err)
	}
}

func writeFile(t *testing.T, root string, path string, data string) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFailureSummaryForConfig(t *testing.T) {
	record := Record{LastError: "disk missing", RetryHint: "run katlctl install apply --config <cluster-config> --node cp-1"}
	for name, tc := range map[string]struct {
		path string
		want string
	}{
		"console placeholder": {"", "disk missing; run katlctl install apply --config <cluster-config> --node cp-1"},
		"plain path":          {"/srv/lab/cluster.yaml", "disk missing; run katlctl install apply --config /srv/lab/cluster.yaml --node cp-1"},
		"space":               {"/srv/my lab/cluster.yaml", "disk missing; run katlctl install apply --config '/srv/my lab/cluster.yaml' --node cp-1"},
		"quote":               {"/srv/it's.yaml", `disk missing; run katlctl install apply --config '/srv/it'\''s.yaml' --node cp-1`},
		"shell metacharacter": {"a;rm -rf x.yaml", "disk missing; run katlctl install apply --config 'a;rm -rf x.yaml' --node cp-1"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := record.FailureSummaryFor(tc.path); got != tc.want {
				t.Fatalf("FailureSummaryFor(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestFailureSummary(t *testing.T) {
	for name, tc := range map[string]struct {
		record Record
		want   string
	}{
		"reason and hint":  {Record{LastError: "disk missing", RetryHint: "fix and rerun"}, "disk missing; fix and rerun"},
		"refusal first":    {Record{RefusalReason: "refused", LastError: "other", RetryHint: "fix"}, "refused; fix"},
		"hint repeats":     {Record{LastError: "same", RetryHint: "same"}, "same"},
		"reason only":      {Record{LastError: "disk missing"}, "disk missing"},
		"hint only":        {Record{RetryHint: "fix"}, "fix"},
		"nothing recorded": {Record{}, "inspect installer status and console"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tc.record.FailureSummary(); got != tc.want {
				t.Fatalf("FailureSummary() = %q, want %q", got, tc.want)
			}
		})
	}
}
