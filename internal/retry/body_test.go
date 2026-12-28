package retry

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestBody(t *testing.T) {
	reset := errors.New("reset by a transport with its own error types")
	for name, test := range map[string]struct {
		failure     error
		interrupted bool
	}{
		"complete":         {failure: io.EOF},
		"unknown failure":  {failure: reset, interrupted: true},
		"truncated":        {failure: io.ErrUnexpectedEOF, interrupted: true},
		"caller canceled":  {failure: context.Canceled},
		"caller timed out": {failure: context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			body := Body(io.MultiReader(strings.NewReader("pay"), iotest.ErrReader(test.failure)))

			data, err := io.ReadAll(body)

			if string(data) != "pay" {
				t.Errorf("data = %q, want the bytes before the failure", data)
			}
			if test.failure == io.EOF {
				if err != nil {
					t.Errorf("complete body failed: %v", err)
				}
				return
			}
			if !errors.Is(err, test.failure) {
				t.Errorf("error = %v, want it to wrap %v", err, test.failure)
			}
			if errors.Is(err, ErrInterrupted) != test.interrupted || Transient(err) != test.interrupted {
				t.Errorf("interrupted = %t, transient = %t, want both %t", errors.Is(err, ErrInterrupted), Transient(err), test.interrupted)
			}
		})
	}
}
