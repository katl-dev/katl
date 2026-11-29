package retry

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func canceled(err error) bool { return errors.Is(err, context.Canceled) }

func TestAbortIdleAllowsSlowProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := AbortIdle(t.Context(), time.Minute, func(ctx context.Context, progress func()) error {
			for range 20 {
				time.Sleep(59 * time.Second)
				if err := ctx.Err(); err != nil {
					return err
				}
				progress()
			}
			return nil
		}, canceled)
		if err != nil {
			t.Fatalf("error after %s = %v", time.Since(start), err)
		}
	})
}

func TestAbortIdleRetriesStalledAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()

		var attempts int
		var aborted error
		var stalledFor time.Duration
		backoff := NewBackoff(time.Second, time.Second)
		err := backoff.Do(ctx, func(ctx context.Context) error {
			attempts++
			if attempts > 1 {
				return nil
			}
			aborted = AbortIdle(ctx, time.Minute, func(ctx context.Context, progress func()) error {
				time.Sleep(40 * time.Second)
				progress()
				last := time.Now()
				<-ctx.Done()
				stalledFor = time.Since(last)
				return ctx.Err()
			}, canceled)
			return aborted
		}, Transient)

		if err != nil || attempts != 2 {
			t.Fatalf("error = %v after %d attempts, want success on the second", err, attempts)
		}
		if !errors.Is(aborted, ErrIdle) || !errors.Is(aborted, context.DeadlineExceeded) {
			t.Fatalf("aborted attempt error = %v", aborted)
		}
		if stalledFor != time.Minute {
			t.Fatalf("aborted %s after the last progress, want %s", stalledFor, time.Minute)
		}
	})
}

func TestAbortIdleKeepsOtherOutcomes(t *testing.T) {
	failed := errors.New("write destination")
	for name, test := range map[string]struct {
		budget  time.Duration
		attempt func(context.Context) error
		want    error
	}{
		"success after the abort": {
			budget:  time.Hour,
			attempt: func(ctx context.Context) error { <-ctx.Done(); return nil },
		},
		"unrelated failure after the abort": {
			budget:  time.Hour,
			attempt: func(ctx context.Context) error { <-ctx.Done(); return failed },
			want:    failed,
		},
		"failure before the limit": {
			budget:  time.Hour,
			attempt: func(context.Context) error { return io.ErrUnexpectedEOF },
			want:    io.ErrUnexpectedEOF,
		},
		"caller budget ending first": {
			budget:  30 * time.Second,
			attempt: func(ctx context.Context) error { <-ctx.Done(); return io.ErrUnexpectedEOF },
			want:    io.ErrUnexpectedEOF,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), test.budget)
				defer cancel()

				err := AbortIdle(ctx, time.Minute, func(ctx context.Context, _ func()) error {
					return test.attempt(ctx)
				}, func(err error) bool { return !errors.Is(err, failed) })

				if !errors.Is(err, test.want) || errors.Is(err, ErrIdle) {
					t.Fatalf("error = %v, want %v and no idle abort", err, test.want)
				}
			})
		})
	}
}

func TestAbortIdleEndsTheAttemptContext(t *testing.T) {
	var attempt context.Context
	err := AbortIdle(t.Context(), time.Hour, func(ctx context.Context, _ func()) error {
		attempt = ctx
		return ctx.Err()
	}, canceled)

	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(attempt.Err(), context.Canceled) {
		t.Fatalf("attempt context after return = %v, want canceled", attempt.Err())
	}
}

func TestAbortIdleRejectsNonPositiveLimit(t *testing.T) {
	for _, limit := range []time.Duration{0, -time.Second} {
		t.Run(limit.String(), func(t *testing.T) {
			var ran bool
			defer func() {
				if recover() == nil || ran {
					t.Fatalf("limit %s accepted, attempt ran: %t", limit, ran)
				}
			}()
			_ = AbortIdle(t.Context(), limit, func(context.Context, func()) error {
				ran = true
				return nil
			}, canceled)
		})
	}
}
