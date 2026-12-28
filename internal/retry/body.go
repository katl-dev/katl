package retry

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// ErrInterrupted marks a failure to read a response body to its end.
var ErrInterrupted = errors.New("response interrupted")

// Body marks every failure to read body as ErrInterrupted, which Transient
// accepts. The peer had already answered, so the failure is the transfer's
// whatever error type the transport reports. The end of the caller's context
// is not an interruption and stays unmarked.
func Body(body io.Reader) io.Reader { return bodyReader{body} }

type bodyReader struct{ io.Reader }

func (r bodyReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == nil || err == io.EOF || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return n, err
	}
	return n, fmt.Errorf("%w: %w", ErrInterrupted, err)
}
