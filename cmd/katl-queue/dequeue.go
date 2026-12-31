package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// dequeue keeps a pull request out of the merge queue: it turns off
// auto-merge, which would add an entry, and removes its entry. GitHub records
// the removal as manual, so autopilot and watch leave the head out.
func dequeue(ctx context.Context, g *gh, number int, out io.Writer) error {
	pr, err := g.pullRequest(ctx, number)
	if err != nil {
		return err
	}
	if obs := observe(pr); obs.Merged || obs.Closed {
		fmt.Fprintf(out, "refusing to dequeue #%d: it is %s\n", number, strings.ToLower(pr.State))
		return errConflict
	}
	if pr.MergeQueueEntry == nil && pr.AutoMergeRequest == nil {
		fmt.Fprintf(out, "#%d is not in the merge queue and auto-merge is off\n", number)
		return nil
	}

	// Auto-merge goes first and whatever becomes of the removal: left on, it
	// queues the pull request again. A server error can follow either change
	// having taken effect, which the readback tells.
	var autoErr error
	if pr.AutoMergeRequest != nil {
		autoErr = g.disableAutoMerge(ctx, number)
		if autoErr == nil {
			fmt.Fprintf(out, "#%d auto-merge turned off\n", number)
		}
	}
	var sent error
	var refused *ghError
	removing := false
	remove := func(ctx context.Context, id string) error {
		removing = true
		sent = ghEffects{g: g}.Dequeue(ctx, id)
		if sent != nil && !transientGH(sent) && errors.As(sent, &refused) {
			return sent
		}
		return nil
	}
	if pr.MergeQueueEntry != nil {
		err = remove(ctx, pr.ID)
	}
	if err == nil && (autoErr == nil || transientGH(autoErr)) {
		// The pull request can join between the first read and the write that
		// turns auto-merge off.
		err = g.awaitReadback(ctx, func(ctx context.Context) (bool, error) {
			read, err := g.pullRequest(ctx, number)
			if err != nil {
				return false, err
			}
			if read.MergeQueueEntry != nil && !removing {
				if err := remove(ctx, read.ID); err != nil {
					return false, err
				}
				return false, nil
			}
			return read.MergeQueueEntry == nil && read.AutoMergeRequest == nil, nil
		}, transientGH)
		autoErr = nil
	}
	switch {
	case refused != nil:
		fmt.Fprintf(out, "refusing to dequeue #%d, based on %s: GitHub refused: %s\n", number, pr.BaseRefName, refused.stderr)
		if autoErr != nil {
			return fmt.Errorf("turn off auto-merge of #%d: %w", number, autoErr)
		}
		return errConflict
	case autoErr != nil:
		return fmt.Errorf("turn off auto-merge of #%d: %w", number, errors.Join(autoErr, sent))
	case err != nil:
		return fmt.Errorf("confirm that #%d is out of the merge queue: %w", number, errors.Join(sent, err))
	}
	if !removing {
		return nil
	}

	fmt.Fprintf(out, "#%d removed from the merge queue\n", number)
	// The hint is all the stack is read for, so a failed read costs only that.
	native, stacked, err := g.stackOf(ctx, number)
	if err != nil || !stacked {
		return nil
	}
	at := slices.IndexFunc(native.PullRequests, func(m stackMember) bool { return m.Number == number })
	if at >= 0 && at < len(native.PullRequests)-1 {
		fmt.Fprintf(out, "stack #%d: the pull requests above #%d leave the queue with it; queue them again with katl-queue enqueue on the highest\n", native.Number, number)
	}
	return nil
}
