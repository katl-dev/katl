package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// dequeue keeps a pull request out of the merge queue: it removes its queue
// entry and turns off auto-merge, which would add one. GitHub records the
// removal as manual, so autopilot and watch leave the head out.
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

	if pr.MergeQueueEntry != nil {
		native, stacked, err := g.stackOf(ctx, number)
		if err != nil {
			return err
		}
		sent := ghEffects{g: g}.Dequeue(ctx, pr.ID)
		// A server error can follow a removal that took effect, which the
		// readback tells.
		var refused *ghError
		if sent != nil && !transientGH(sent) && errors.As(sent, &refused) {
			fmt.Fprintf(out, "refusing to dequeue #%d, based on %s: GitHub refused: %s\n", number, pr.BaseRefName, refused.stderr)
			return errConflict
		}
		err = g.awaitReadback(ctx, func(ctx context.Context) (bool, error) {
			read, err := g.pullRequest(ctx, number)
			if err != nil {
				return false, err
			}
			pr = read
			return read.MergeQueueEntry == nil, nil
		}, transientGH)
		if err != nil {
			return fmt.Errorf("confirm that #%d left the queue: %w", number, errors.Join(sent, err))
		}
		fmt.Fprintf(out, "#%d removed from the merge queue\n", number)
		at := slices.IndexFunc(native.PullRequests, func(m stackMember) bool { return m.Number == number })
		if stacked && at >= 0 && at < len(native.PullRequests)-1 {
			fmt.Fprintf(out, "stack #%d: the pull requests above #%d leave the queue with it; queue them again with katl-queue enqueue on the highest\n", native.Number, number)
		}
	}

	if pr.AutoMergeRequest != nil {
		if err := g.disableAutoMerge(ctx, number); err != nil {
			return err
		}
		fmt.Fprintf(out, "#%d auto-merge turned off\n", number)
	}
	return nil
}
