package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/extensionprovenance/verify"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// extensionAdmissionLookups is replaced by tests that cannot reach Sigstore or GitHub.
var extensionAdmissionLookups = verify.WorkstationLookups

// extensionAdmissionReport is one extension's stored admission and whether
// this workstation accepts it again.
type extensionAdmissionReport struct {
	Verdict    extensionprovenance.Verdict `json:"verdict"`
	Reverified bool                        `json:"reverified"`
	Reason     string                      `json:"reason,omitempty"`
}

// extensionAdmissions is what status shows of the node's admission records.
// Note explains why Reports is empty or incomplete when the node cannot supply
// records, which is not an error for status.
type extensionAdmissions struct {
	Reports map[string]*extensionAdmissionReport
	Note    string
}

// readExtensionAdmissions fetches the current generation's admission records
// from the node and verifies each selected extension's record again here.
// The policy they must verify under comes from --config when given, and is
// otherwise the default policy.
func readExtensionAdmissions(ctx context.Context, session *managementSession, configPath string, extensions []*agentapi.SystemExtensionStatus, generationID string) (extensionAdmissions, error) {
	node := hostTargetName(session.target)
	selected := false
	for _, extension := range extensions {
		selected = selected || extension.GetSubmittedReference() != ""
	}
	if !selected {
		return extensionAdmissions{}, nil
	}

	response, err := session.client.GetExtensionAdmissions(session.ctx, &agentapi.GetExtensionAdmissionsRequest{GenerationId: generationID})
	switch status.Code(err) {
	case codes.OK:
	case codes.Unimplemented:
		return extensionAdmissions{Note: fmt.Sprintf("node %s's release does not report extension admissions; upgrade %s to a release that does", node, node)}, nil
	case codes.DataLoss, codes.FailedPrecondition:
		return extensionAdmissions{Note: fmt.Sprintf("node %s's stored admission records cannot be re-verified: %s", node, status.Convert(err).Message())}, nil
	default:
		return extensionAdmissions{}, fmt.Errorf("read extension admissions from %s: %w", node, err)
	}
	records, err := extensionprovenance.DecodeRecords(response.GetRecords(), extensionrelease.ValidateRepository)
	if err != nil {
		return extensionAdmissions{Note: fmt.Sprintf("node %s returned extension admission records that cannot be read: %v", node, err)}, nil
	}

	policy, policyNote := extensionprovenance.Policy{}, "; no --config was given, so the default policy was assumed"
	if strings.TrimSpace(configPath) != "" {
		if policy, err = configuredExtensionPolicy(configPath, session.target.nodeName); err != nil {
			return extensionAdmissions{}, err
		}
		policyNote = ""
	}
	lookups := extensionAdmissionLookups(ctx)
	reports := make(map[string]*extensionAdmissionReport)
	for _, extension := range extensions {
		record, ok := admissionRecordFor(records, extension)
		if !ok {
			continue
		}
		report := &extensionAdmissionReport{Verdict: record.Verdict}
		switch {
		case record.Verdict == extensionprovenance.Inherited:
			report.Reason = "inherited from the installed release; it carries no evidence to verify"
		default:
			result := verify.Reverify(record, policy, lookups)
			report.Reverified = result.Verified
			if !result.Verified {
				report.Reason = result.Reason
				if result.PolicyMismatch {
					report.Reason += policyNote
				}
			}
		}
		reports[extension.GetName()] = report
	}
	return extensionAdmissions{Reports: reports}, nil
}

// admissionRecordFor finds the record bound to the exact repository and
// manifest digest the node reports for an extension.
func admissionRecordFor(records extensionprovenance.Records, extension *agentapi.SystemExtensionStatus) (extensionprovenance.Record, bool) {
	reference, err := payloadbundle.ParseReference(extension.GetSubmittedReference())
	if err != nil {
		return extensionprovenance.Record{}, false
	}
	for _, record := range records.Records {
		if record.Repository == reference.Name() && record.OCIManifestDigest == extension.GetOciManifestDigest() {
			return record, true
		}
	}
	return extensionprovenance.Record{}, false
}

// configuredExtensionPolicy reads the systemExtensionPolicy a node's
// configuration applies, from ClusterConfig YAML or a compiled bundle.
func configuredExtensionPolicy(path, nodeName string) (extensionprovenance.Policy, error) {
	data, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return extensionprovenance.Policy{}, fmt.Errorf("read --config %s: %w", path, err)
	}
	if source, err := configbundle.DecodeSource(bytes.NewReader(data)); err == nil {
		return source.Spec.SystemExtensionPolicy, nil
	}
	selected, err := configbundle.ReadSelectedNode(bytes.NewReader(data), configbundle.ReadOptions{NodeName: nodeName, AllowMissingKatlosImage: true})
	if err != nil {
		return extensionprovenance.Policy{}, fmt.Errorf("read --config %s: %w", path, err)
	}
	return selected.InstallManifest.Node.SystemExtensionPolicy, nil
}

func admissionVerdict(report *extensionAdmissionReport) string {
	if report == nil {
		return "-"
	}
	return string(report.Verdict)
}

func (report extensionAdmissionReport) describe() string {
	switch {
	case report.Reverified:
		return string(report.Verdict) + "; re-verified on this workstation"
	case report.Verdict == extensionprovenance.Inherited:
		return report.Reason
	}
	return string(report.Verdict) + "; does not re-verify: " + report.Reason
}
