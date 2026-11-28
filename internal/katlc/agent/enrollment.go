package agent

import (
	"github.com/katl-dev/katl/internal/bootstrap/inventory"
	"github.com/katl-dev/katl/internal/installer/bootstrapplan"
	"github.com/katl-dev/katl/internal/installer/operation"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
)

// kubernetesEnrollment derives enrollment from the installation's full
// operation history. Later generation changes do not supersede that evidence.
func kubernetesEnrollment(records []operation.OperationRecord) *agentapi.Enrollment {
	var latest *operation.OperationRecord
	for i := range records {
		record := &records[i]
		if !bootstrapOperation(record.OperationKind) {
			continue
		}
		if !record.ExternalMutationStarted && !(record.Terminal && record.Result == operation.ResultSucceeded) {
			continue
		}
		// Updating diagnostics on an older receipt does not make it a newer attempt.
		if latest == nil || record.CreatedAt.After(latest.CreatedAt) {
			latest = record
		}
	}
	if latest == nil {
		return &agentapi.Enrollment{State: "none"}
	}

	report := &agentapi.Enrollment{
		OperationId:           latest.OperationID,
		OperationKind:         latest.OperationKind,
		Role:                  string(inventory.RoleControlPlane),
		CandidateGenerationId: latest.CandidateGenerationID,
	}
	if latest.OperationKind == bootstrapplan.OperationKindJoinWorker {
		report.Role = string(inventory.RoleWorker)
	}
	switch {
	case !latest.Terminal:
		report.State = "in-progress"
	case latest.Result == operation.ResultSucceeded:
		report.State = "enrolled"
	case bootstrapContinuationEligible(*latest):
		report.State = "resumable"
	default:
		report.State = "interrupted"
	}
	return report
}
