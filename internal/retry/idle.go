package retry

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrIdle means an attempt was canceled because it stopped making progress.
// Such an error also matches context.DeadlineExceeded, and Transient accepts it.
var ErrIdle = errors.New("timed out without progress")

// IdleLimit is how long a network transfer may make no progress before it is
// aborted.
const IdleLimit = time.Minute

// AbortIdle runs one attempt of a transfer and cancels its context once limit
// passes without a call to progress, counting from the start of the attempt.
// It bounds only the time between progress, never the attempt's duration.
// limit must be positive.
//
// interrupted reports whether a failure can be the effect of that cancellation.
// AbortIdle returns an ErrIdle error in place of such a failure. It returns
// success and every other failure unchanged.
func AbortIdle(ctx context.Context, limit time.Duration, attempt func(ctx context.Context, progress func()) error, interrupted func(error) bool) error {
	if limit <= 0 {
		panic("retry idle limit must be positive")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	var mu sync.Mutex
	last := time.Now()
	var timer *time.Timer

	// Expiry, progress and teardown share mu. A callback already in flight
	// rearms itself if progress arrived since it was scheduled, and cannot
	// rearm the timer after teardown.
	mu.Lock()
	timer = time.AfterFunc(limit, func() {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if remaining := limit - time.Since(last); remaining > 0 {
			timer.Reset(remaining)
			return
		}
		cancel(fmt.Errorf("%w for %s: %w", ErrIdle, limit, context.DeadlineExceeded))
	})
	mu.Unlock()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		cancel(nil)
		timer.Stop()
	}()

	err := attempt(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		last = time.Now()
	})
	if cause := context.Cause(ctx); err != nil && errors.Is(cause, ErrIdle) && interrupted(err) {
		return cause
	}
	return err
}
