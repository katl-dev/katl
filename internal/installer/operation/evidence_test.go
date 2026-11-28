package operation

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// Every recorded digest, snapshot or backup is classified, so a new evidence
// field cannot be published without a completed phase by being forgotten.
func TestRecordedFieldsClassified(t *testing.T) {
	seen := map[string]bool{}
	visited := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(recordType reflect.Type) {
		for recordType.Kind() == reflect.Pointer || recordType.Kind() == reflect.Slice || recordType.Kind() == reflect.Map {
			recordType = recordType.Elem()
		}
		if recordType.Kind() != reflect.Struct || recordType.PkgPath() != reflect.TypeFor[OperationRecord]().PkgPath() || visited[recordType] {
			return
		}
		visited[recordType] = true
		for i := range recordType.NumField() {
			field := recordType.Field(i)
			name := recordType.Name() + "." + field.Name
			jsonName := strings.ToLower(strings.Split(field.Tag.Get("json"), ",")[0])
			for _, word := range []string{"sha256", "digest", "snapshot", "backup"} {
				if strings.Contains(jsonName, word) {
					seen[name] = true
					if entry, ok := recordedFields[name]; !ok || entry.class == 0 || entry.reason == "" {
						t.Errorf("%s (json %q) is not classified; add it to recordedFields as output evidence, input identity or a diagnostic attachment, with its reason", name, jsonName)
					}
					break
				}
			}
			walk(field.Type)
		}
	}
	walk(reflect.TypeFor[OperationRecord]())

	for name := range recordedFields {
		if !seen[name] {
			t.Errorf("recordedFields classifies %s, which no longer names a digest, snapshot or backup field; remove it", name)
		}
	}
}

func TestTransitionCompletionGuards(t *testing.T) {
	base := baseRecord("op-guards")
	base.OperationKind = "kubeadm-control-plane-config"
	base.KubeadmControlPlaneConfig = validControlPlaneConfigBody()
	base.CompletedPhases = []string{"cordon-complete"}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	for _, tt := range []struct {
		name    string
		mutate  func(*OperationRecord)
		wantErr string
	}{
		{name: "evidence with a completed phase", mutate: func(r *OperationRecord) {
			r.KubeadmControlPlaneConfig.BeforeManifestSHA256 = map[string]string{"etcd.yaml": strings.Repeat("a", 64)}
			r.CompletePhase("manifest-backup-complete")
		}},
		{name: "evidence without a completed phase", mutate: func(r *OperationRecord) {
			r.KubeadmControlPlaneConfig.AfterKubeletConfigSHA256 = strings.Repeat("b", 64)
		}, wantErr: "output evidence changes only with a completed phase"},
		{name: "nested snapshot evidence without a completed phase", mutate: func(r *OperationRecord) {
			r.KubeadmUpgradeEvidence = &KubeadmUpgradeEvidence{Etcd: &EtcdUpgradeEvidence{Snapshot: &EtcdSnapshot{Path: "/var/lib/etcd/katl-snapshots/pre", SHA256: strings.Repeat("c", 64)}}}
		}, wantErr: "output evidence changes only with a completed phase"},
		{name: "input identity without a completed phase", mutate: func(r *OperationRecord) {
			r.ExternalMutationStarted = true
			r.PreExecMutationMarkers = append(r.PreExecMutationMarkers, PreExecMutationMarker{MarkerID: "m", Phase: "cordon-running", Tool: "kubectl", ArgvDigest: strings.Repeat("d", 64), MarkedAt: now})
		}},
		{name: "failure completing a phase", mutate: func(r *OperationRecord) {
			r.CompletePhase("control-plane-manifests-complete")
			r.Fail(now, "kubeadm failed", "repair")
		}, wantErr: "a failed operation cannot complete a phase"},
		{name: "failure without a new phase", mutate: func(r *OperationRecord) {
			r.Fail(now, "kubeadm failed", "repair")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			next := cloneRecord(base)
			tt.mutate(&next)
			err := ValidateTransition(base, next)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("ValidateTransition() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("ValidateTransition() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
