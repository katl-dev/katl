package agent

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
)

// journalRepairNextStep is the one next step for an operation whose journal
// cannot be read. The agent never repairs a journal itself: the repair runs on
// the node from installer media, with the agent stopped. Only the media of a
// release that includes the repair command carries it.
const journalRepairNextStep = "boot the installer media of a fixed KatlOS release and run `katlc operations repair-journal --plan`; see docs/operations/recover-operation-journal.md"

// resubmitNextStep is the next step for an operation that was never accepted:
// there is no journal to repair.
const resubmitNextStep = "nothing ran for this operation and no repair is needed; run the command again"

func obstructionNextStep(obstruction *operation.JournalError) string {
	if obstruction.Unaccepted {
		return resubmitNextStep
	}
	return journalRepairNextStep
}

// unknownOperationKind is the kind listed for an obstructed operation
// whose first journal event cannot be read.
const unknownOperationKind = "unknown"

// resultJournalObstructed marks an operation that is listed without a record.
const resultJournalObstructed = "journal-obstructed"

// obstructionError is the per-operation error for an operation whose journal
// cannot be read.
func obstructionError(obstruction *operation.JournalError) error {
	return status.Errorf(codes.FailedPrecondition, "%v; %s", obstruction, obstructionNextStep(obstruction))
}

// WithRepairStep adds the repair next step to an error that reports an
// obstructed journal, so every command that fails on one names the same step.
// Other errors pass through unchanged.
func WithRepairStep(err error) error {
	var obstruction *operation.JournalError
	if errors.As(err, &obstruction) {
		return fmt.Errorf("%w; %s", err, obstructionNextStep(obstruction))
	}
	return err
}

// requireNoObstruction refuses a mutation that needs exclusivity while the
// journal of an operation that may have run is unreadable, because such an
// operation cannot be proven finished.
func (s *Server) requireNoObstruction() error {
	inventory, err := s.Store.Inventory()
	if err != nil {
		return status.Errorf(codes.Internal, "read operations: %v", err)
	}
	blocking := inventory.Blocking()
	if len(blocking) == 0 {
		return nil
	}
	ids := make([]string, 0, len(blocking))
	for _, obstruction := range blocking {
		ids = append(ids, obstruction.OperationID)
	}
	return status.Errorf(codes.FailedPrecondition, "cannot continue while the journal of operation %s is unreadable: %v; %s", strings.Join(ids, ", "), blocking[0].Cause, journalRepairNextStep)
}

// obstructedOperationStatus lists an unreadable operation without a record.
func obstructedOperationStatus(obstruction *operation.JournalError) *agentapi.OperationStatus {
	kind := obstruction.OperationKind
	if kind == "" {
		kind = unknownOperationKind
	}
	return &agentapi.OperationStatus{
		OperationId:      obstruction.OperationID,
		OperationKind:    kind,
		Phase:            resultJournalObstructed,
		Terminal:         true,
		Result:           resultJournalObstructed,
		LatestJournalSeq: int32(obstruction.VerifiedSeq),
		RecoveryRequired: !obstruction.Unaccepted,
		FailureReason:    obstruction.Error(),
		NextAction:       obstructionNextStep(obstruction),
	}
}

// obstructionWarnings warns, for each obstructed operation, about what the
// journal means for a reboot or rollback. Both stay possible, but an older
// release's agent that reads the journal may refuse to start on it, and only the
// repair from installer media recovers the node from that.
func (s *Server) obstructionWarnings() []string {
	inventory, err := s.Store.Inventory()
	if err != nil {
		return nil
	}
	warnings := make([]string, 0, len(inventory.Obstructed))
	for _, obstruction := range inventory.Obstructed {
		if obstruction.Unaccepted {
			warnings = append(warnings, fmt.Sprintf("operation %s has no journal and an older KatlOS release's agent does not start with it; if the agent does not return after a reboot or rollback, boot this generation again", obstruction.OperationID))
			continue
		}
		warnings = append(warnings, fmt.Sprintf("the journal of operation %s is obstructed and an older KatlOS release's agent may not start on it; if the node does not return after a reboot or rollback, %s", obstruction.OperationID, journalRepairNextStep))
	}
	return warnings
}

// loggedObstructions holds the operations logged since this process started,
// so that each startup pass over the store reports one only once.
var loggedObstructions sync.Map

// logObstruction records an operation that startup skipped, once per start.
func logObstruction(obstruction *operation.JournalError) {
	if _, logged := loggedObstructions.LoadOrStore(obstruction.OperationID, struct{}{}); logged {
		return
	}
	log.Printf("skipping operation %s: %v; %s", obstruction.OperationID, obstruction, obstructionNextStep(obstruction))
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
