package vmtest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/katl-dev/katl/internal/retry"
)

// AwaitState polls observe until it reports a match, for at most timeout, or
// until ctx ends when timeout is zero. It
// owns every wait of the tests for state that converges after a boot, reboot,
// apply or power cut: an observation error means the state is not reachable
// yet, so it is retried, and the deadline alone ends the wait.
//
// On failure it returns the last value observed without error, and an error
// that carries the last observation error, so the failure names what the
// state was and why the probe failed. poll is the first delay between
// observations; delays grow to twice that.
func AwaitState[T any](ctx context.Context, timeout, poll time.Duration, observe func(context.Context) (T, bool, error)) (T, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var lastErr error
	backoff := retry.NewBackoff(poll, 2*poll)
	last, err := retry.Await(ctx, &backoff, func(ctx context.Context) (T, bool, error) {
		value, matched, err := observe(ctx)
		lastErr = err
		return value, matched, err
	}, func(error) bool { return true })
	if err != nil && lastErr != nil && !errors.Is(err, lastErr) {
		err = fmt.Errorf("%w (last observation error: %w)", err, lastErr)
	}
	return last, err
}
