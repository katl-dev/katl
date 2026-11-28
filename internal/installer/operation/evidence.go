package operation

import (
	"reflect"
)

type recordedFieldClass int

const (
	// outputEvidence is a digest or receipt of state an operation produced on
	// the node. Recording it is a claim, so it changes only with a completed
	// phase.
	outputEvidence recordedFieldClass = iota + 1
	// inputIdentity names an input the operation was given or resolved
	// before it acted on it. It claims nothing about node state.
	inputIdentity
	// diagnosticAttachment is not a claim any later step trusts.
	diagnosticAttachment
)

type recordedField struct {
	class  recordedFieldClass
	reason string
}

// recordedFields classifies every record field whose JSON name names a
// digest, snapshot or backup, keyed by "Type.Field".
// TestRecordedFieldsClassified keeps the list complete.
var recordedFields = map[string]recordedField{
	"OperationRecord.ExpectedClusterIntentDigest":         {inputIdentity, "precondition on the cluster intent the request was built from"},
	"OperationRecord.RequestDigest":                       {inputIdentity, "digest of the submitted request"},
	"BootstrapRequest.KubernetesBundleManifestDigest":     {inputIdentity, "bundle the bootstrap runtime was resolved from"},
	"BootstrapRequest.KubernetesSysextPayloadDigest":      {inputIdentity, "Kubernetes sysext the bootstrap runtime was resolved from"},
	"BootstrapRequest.KubeadmInputDigest":                 {inputIdentity, "kubeadm input snapshot the request pins"},
	"BootstrapRequest.JoinMaterialDigest":                 {inputIdentity, "join credentials the request supplies"},
	"BootstrapRequest.PreviousJoinMaterialDigest":         {inputIdentity, "join credentials an earlier attempt supplied"},
	"BootstrapRequest.KubernetesIdentityDigest":           {inputIdentity, "Kubernetes identity bundle the request supplies"},
	"ConfigApplyRequest.ConfigYAMLSHA256":                 {inputIdentity, "configuration the request applies"},
	"KubeadmControlPlaneConfig.DesiredConfigSHA256":       {inputIdentity, "desired kubeadm configuration"},
	"KubeadmControlPlaneConfig.ExpectedLiveConfigSHA256":  {inputIdentity, "live configuration observed as the precondition before mutation"},
	"KubeadmControlPlaneConfig.KubernetesPayloadSHA256":   {inputIdentity, "Kubernetes payload the request targets"},
	"KubeadmControlPlaneConfig.SnapshotRef":               {inputIdentity, "operator-supplied etcd snapshot the request requires"},
	"KubeadmControlPlaneConfig.SnapshotDigest":            {inputIdentity, "operator-supplied etcd snapshot the request requires"},
	"KubeadmControlPlaneConfig.SnapshotRevision":          {inputIdentity, "operator-supplied etcd snapshot the request requires"},
	"KubeadmControlPlaneConfig.CapturedMemberListDigest":  {inputIdentity, "membership of the operator-supplied etcd snapshot"},
	"KubeadmControlPlaneConfig.SnapshotCreatedAt":         {inputIdentity, "operator-supplied etcd snapshot the request requires"},
	"KubeadmControlPlaneConfig.SnapshotStorageLocation":   {inputIdentity, "operator-supplied etcd snapshot the request requires"},
	"KubeadmControlPlaneConfig.SnapshotOperatorIdentity":  {inputIdentity, "operator-supplied etcd snapshot the request requires"},
	"KubeadmControlPlaneConfig.BeforeManifestSHA256":      {outputEvidence, "backup of the static pod manifests taken on the node"},
	"KubeadmControlPlaneConfig.AfterManifestSHA256":       {outputEvidence, "static pod manifests kubeadm wrote"},
	"KubeadmControlPlaneConfig.BeforeKubeletConfigSHA256": {outputEvidence, "backup of the kubelet configuration taken on the node"},
	"KubeadmControlPlaneConfig.AfterKubeletConfigSHA256":  {outputEvidence, "kubelet configuration kubeadm or Katl wrote"},
	"KubernetesSysextUpdate.TargetSysextSHA256":           {inputIdentity, "verified target Kubernetes sysext the upgrade installs"},
	"KubernetesSysextUpdate.SnapshotRef":                  {outputEvidence, "etcd snapshot the upgrade captured on the node"},
	"KubernetesSysextUpdate.SnapshotDigest":               {outputEvidence, "etcd snapshot the upgrade captured on the node"},
	"KubernetesSysextUpdate.SnapshotRevision":             {outputEvidence, "revision read from the captured etcd snapshot"},
	"KubernetesSysextUpdate.SnapshotCreatedAt":            {outputEvidence, "time the etcd snapshot was captured"},
	"KubernetesSysextUpdate.CapturedMemberListDigest":     {outputEvidence, "etcd membership captured with the snapshot"},
	"KubernetesSysextUpdate.SnapshotStorageLocation":      {outputEvidence, "path of the captured etcd snapshot"},
	"KubernetesSysextUpdate.SnapshotOperatorIdentity":     {outputEvidence, "actor recorded with the captured etcd snapshot"},
	"KubernetesSysextUpdate.BundleManifestDigest":         {inputIdentity, "bundle the target sysext was resolved from"},
	"KubeadmUpgradeEvidence.TargetKubeadmArtifactDigest":  {inputIdentity, "verified target kubeadm the upgrade runs"},
	"EtcdUpgradeEvidence.Snapshot":                        {outputEvidence, "verified etcd snapshot on the node"},
	"EtcdUpgradeEvidence.RetainedSnapshots":               {outputEvidence, "etcd snapshots left on the node after pruning"},
	"EtcdSnapshot.SHA256":                                 {outputEvidence, "digest of the etcd snapshot on the node"},
	"HostUpgrade.ImageSHA256":                             {inputIdentity, "verified KatlOS image the upgrade installs"},
	"PreExecMutationMarker.ArgvDigest":                    {inputIdentity, "command the operation is about to run"},
	"DiagnosticArtifact.SHA256":                           {diagnosticAttachment, "redacted log Katl writes durably itself"},
}

type evidenceValue struct {
	field string
	value any
}

// outputEvidenceOf returns the non-zero output evidence a record carries.
func outputEvidenceOf(record OperationRecord) []evidenceValue {
	var values []evidenceValue
	collectOutputEvidence(reflect.ValueOf(record), &values)
	return values
}

func collectOutputEvidence(value reflect.Value, values *[]evidenceValue) {
	switch value.Kind() {
	case reflect.Pointer:
		if !value.IsNil() {
			collectOutputEvidence(value.Elem(), values)
		}
	case reflect.Slice:
		for i := range value.Len() {
			collectOutputEvidence(value.Index(i), values)
		}
	case reflect.Struct:
		recordType := value.Type()
		for i := range recordType.NumField() {
			field := recordType.Field(i)
			if !field.IsExported() {
				continue
			}
			name := recordType.Name() + "." + field.Name
			if recordedFields[name].class == outputEvidence {
				if !value.Field(i).IsZero() {
					*values = append(*values, evidenceValue{field: name, value: value.Field(i).Interface()})
				}
				continue
			}
			collectOutputEvidence(value.Field(i), values)
		}
	}
}

func outputEvidenceChanged(previous, next OperationRecord) bool {
	return !reflect.DeepEqual(outputEvidenceOf(previous), outputEvidenceOf(next))
}
