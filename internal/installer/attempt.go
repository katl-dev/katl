package installer

import (
	"context"
	"errors"
	"os"

	installstatus "github.com/katl-dev/katl/internal/installer/status"
)

// AttemptError is how a failed install attempt ended: the record that
// describes it and the error that stopped it.
type AttemptError struct {
	Record installstatus.Record
	Err    error
}

func (e *AttemptError) Error() string { return e.Err.Error() }

func (e *AttemptError) Unwrap() error { return e.Err }

// FailedAttempt is the result of an attempt that ended with err. A Runner
// failure carries the record the Runner published. Anything else stopped the
// attempt before the Runner started, so accepted, the record of the request,
// is marked failed. That failure changed no disk itself, but a disk an earlier
// attempt changed stays changed.
func FailedAttempt(ctx context.Context, store StateStore, accepted installstatus.Record, err error) *AttemptError {
	var failure *AttemptError
	if errors.As(err, &failure) {
		return failure
	}

	state := installstatus.StateFailedBeforeMutation
	if _, bindingErr := store.LoadDiskBinding(ctx); !errors.Is(bindingErr, os.ErrNotExist) {
		// A binding that cannot be read may hide a changed disk.
		state = installstatus.StateFailedAfterMutation
		accepted.DestructiveMutation = true
	}
	accepted.State = state
	accepted.Progress = nil
	accepted.UpdatedAt = timeNow()
	describeFailure(&accepted, err)
	return &AttemptError{Record: accepted, Err: err}
}

// describeFailure records why an attempt failed and what to do next, once its
// State and DestructiveMutation are set.
func describeFailure(record *installstatus.Record, err error) {
	record.LastError = installstatus.RedactError(err)
	record.RefusalReason = record.LastError
	if record.Phase() == installstatus.PhaseFailedUnchanged {
		record.RetryHint = "fix input or environment and rerun before disk mutation"
	} else {
		record.RetryHint = "inspect target state before rerun or repair"
		record.DestructiveMutation = true
	}
	if errors.Is(err, ErrInstalledTarget) {
		record.RetryHint = "boot the installed disk, run katlctl install apply to reinstall, or remove katl.halt-if-installed=1 from the PXE profile"
	}
}
