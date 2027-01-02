package agentapi

import "fmt"

// UnrecoveredError is an interrupted operation that recovery could not end. It
// stays active, so a wait for a terminal status would only run out of time.
type UnrecoveredError struct {
	OperationID string
	Reason      string
	NextAction  string
}

func (e *UnrecoveredError) Error() string {
	message := "operation " + e.OperationID + " was interrupted and recovery could not end it"
	if e.Reason != "" {
		message += ": " + e.Reason
	}
	next := e.NextAction
	if next == "" {
		next = "inspect operation status and diagnostics"
	}
	return fmt.Sprintf("%s; next action: %s", message, next)
}

// Unrecovered returns an *UnrecoveredError when status reports an interrupted
// operation that recovery could not end, and nil otherwise. Every loop that
// waits for an operation to end calls it.
func Unrecovered(status *OperationStatus) error {
	if status.GetTerminal() || !status.GetRecoveryRequired() {
		return nil
	}
	return &UnrecoveredError{
		OperationID: status.GetOperationId(),
		Reason:      status.GetFailureReason(),
		NextAction:  status.GetNextAction(),
	}
}
