package retry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// Client returns a copy of client that marks every response body as Body does,
// including bodies that a library reads itself.
func Client(client *http.Client) *http.Client {
	marked := *client
	marked.Transport = bodyTransport{client.Transport}
	return &marked
}

type bodyTransport struct{ base http.RoundTripper }

func (t bodyTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	response, err := base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = struct {
		io.Reader
		io.Closer
	}{Body(response.Body), response.Body}
	return response, nil
}
