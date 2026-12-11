package agent

import (
	"log"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
)

// journalRepairNextStep is the one next step for an operation whose journal
// cannot be read. The agent never repairs a journal itself: the repair runs on
// the node from boot media, with the agent stopped.
const journalRepairNextStep = "boot the node from KatlOS install media and run 'katlc operations repair-journal --plan', then follow the operation journal runbook in https://github.com/katl-dev/katl/issues/1530"

// resultJournalObstructed marks an operation that is listed without a record.
const resultJournalObstructed = "journal-obstructed"

// obstructionError is the per-operation error for an operation whose journal
// cannot be read.
func obstructionError(obstruction *operation.JournalError) error {
	return status.Errorf(codes.FailedPrecondition, "%v; %s", obstruction, journalRepairNextStep)
}

// requireNoObstruction refuses a mutation that needs exclusivity while any
// operation's journal is unreadable, because such an operation cannot be
// proven finished.
func (s *Server) requireNoObstruction() error {
	inventory, err := s.Store.Inventory()
	if err != nil {
		return status.Errorf(codes.Internal, "read operations: %v", err)
	}
	if len(inventory.Obstructed) == 0 {
		return nil
	}
	ids := make([]string, 0, len(inventory.Obstructed))
	for _, obstruction := range inventory.Obstructed {
		ids = append(ids, obstruction.OperationID)
	}
	return status.Errorf(codes.FailedPrecondition, "cannot continue while the journal of operation %s is unreadable: %v; %s", strings.Join(ids, ", "), inventory.Obstructed[0].Cause, journalRepairNextStep)
}

// obstructedOperationStatus lists an unreadable operation without a record.
func obstructedOperationStatus(obstruction *operation.JournalError) *agentapi.OperationStatus {
	return &agentapi.OperationStatus{
		OperationId:      obstruction.OperationID,
		Phase:            resultJournalObstructed,
		Terminal:         true,
		Result:           resultJournalObstructed,
		LatestJournalSeq: int32(obstruction.VerifiedSeq),
		RecoveryRequired: true,
		FailureReason:    obstruction.Error(),
		NextAction:       journalRepairNextStep,
	}
}

// logObstruction records an operation that startup skipped.
func logObstruction(obstruction *operation.JournalError) {
	log.Printf("skipping operation %s: %v; %s", obstruction.OperationID, obstruction, journalRepairNextStep)
}

// readableOperations returns the operations whose journal can be read, for
// startup recovery: one obstructed operation must not stop the agent, and
// startup never writes to it. It logs what it skips.
func readableOperations(store operation.Store) ([]operation.OperationRecord, error) {
	inventory, err := store.Inventory()
	if err != nil {
		return nil, err
	}
	for _, obstruction := range inventory.Obstructed {
		logObstruction(obstruction)
	}
	return inventory.Records, nil
}
