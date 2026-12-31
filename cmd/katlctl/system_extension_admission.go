package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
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

// defaultPolicyAssumption is how status says that it re-verified admissions
// without a configured extension policy.
const defaultPolicyAssumption = "no --config was given, so the default policy was assumed"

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
	// DefaultPolicyAssumed is set when a record was checked under the default
	// policy because no --config supplied one.
	DefaultPolicyAssumed bool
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

	records, note, err := fetchExtensionAdmissions(session.ctx, session.client, node, generationID)
	if err != nil || note != "" {
		return extensionAdmissions{Note: note}, err
	}

	policy, assumed := extensionprovenance.Policy{}, strings.TrimSpace(configPath) == ""
	if !assumed {
		if policy, err = configuredExtensionPolicy(configPath, session.target.nodeName); err != nil {
			return extensionAdmissions{}, err
		}
	}
	lookups := invocationLookups(ctx, io.Discard)
	admissions := extensionAdmissions{Reports: make(map[string]*extensionAdmissionReport)}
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
			admissions.DefaultPolicyAssumed = assumed
			report.Reverified = result.Verified
			if !result.Verified {
				report.Reason = result.Reason
				if result.PolicyMismatch && assumed {
					report.Reason += "; " + defaultPolicyAssumption
				}
			}
		}
		admissions.Reports[extension.GetName()] = report
	}
	return admissions, nil
}

// fetchExtensionAdmissions reads the admission records of a node's generation,
// or of its current one when generationID is empty. note says why the node
// cannot supply them.
func fetchExtensionAdmissions(ctx context.Context, client agentapi.KatlcAgentClient, node, generationID string) (records extensionprovenance.Records, note string, err error) {
	response, err := client.GetExtensionAdmissions(ctx, &agentapi.GetExtensionAdmissionsRequest{GenerationId: generationID})
	switch status.Code(err) {
	case codes.OK:
	case codes.Unimplemented:
		return records, fmt.Sprintf("node %s's release does not report extension admissions; upgrade %s to a release that does", node, node), nil
	case codes.DataLoss, codes.FailedPrecondition:
		return records, fmt.Sprintf("node %s's stored admission records cannot be re-verified: %s", node, status.Convert(err).Message()), nil
	default:
		return records, "", fmt.Errorf("read extension admissions from %s: %w", node, err)
	}
	records, err = extensionprovenance.DecodeRecords(response.GetRecords(), extensionrelease.ValidateRepository)
	if err != nil {
		return extensionprovenance.Records{}, fmt.Sprintf("node %s returned extension admission records that cannot be read: %v", node, err), nil
	}
	return records, "", nil
}

// reverificationError reports that the node's records could not be re-verified
// or that one of them does not re-verify. An inherited record and an extension
// without a record hold nothing to re-verify.
func (admissions extensionAdmissions) reverificationError(node string) error {
	if admissions.Note != "" {
		return fmt.Errorf("extension admissions were not re-verified: %s", admissions.Note)
	}
	var failed []string
	for name, report := range admissions.Reports {
		if !report.Reverified && report.Verdict != extensionprovenance.Inherited {
			failed = append(failed, name)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	slices.Sort(failed)
	return fmt.Errorf("node %s's extension admissions do not re-verify for %s; the status report gives each reason", node, strings.Join(failed, ", "))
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

// describeMissingAdmission says why status has no admission for an extension.
// It reads the current generation's records and matches them to the bundle the
// desired generation selects.
func describeMissingAdmission(extension *agentapi.SystemExtensionStatus) string {
	current, desired := extension.GetObservedGenerationId(), extension.GetDesiredGenerationId()
	switch {
	case !extension.GetRebootRequired():
		return fmt.Sprintf("none; current generation %s has no record for this extension", current)
	case extension.GetSubmittedReference() == "":
		return fmt.Sprintf("none; staged generation %s does not select this extension", desired)
	}
	return fmt.Sprintf("none; current generation %s has no record for the staged bundle; status shows the records of generation %s once the node boots it", current, desired)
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
