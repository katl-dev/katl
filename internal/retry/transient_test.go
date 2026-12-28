package retry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestTransient(t *testing.T) {
	for name, test := range map[string]struct {
		err  error
		want bool
	}{
		"nil":                      {},
		"EOF":                      {err: fmt.Errorf("read: %w", io.EOF), want: true},
		"unexpected EOF":           {err: io.ErrUnexpectedEOF, want: true},
		"reset":                    {err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}, want: true},
		"refused":                  {err: fmt.Errorf("dial: %w", syscall.ECONNREFUSED), want: true},
		"dial timeout":             {err: &net.OpError{Op: "dial", Err: timeoutError{}}, want: true},
		"temporary DNS":            {err: &net.DNSError{IsTemporary: true}, want: true},
		"missing host":             {err: &net.DNSError{IsNotFound: true}},
		"gRPC EOF":                 {err: grpcstatus.Error(codes.Unavailable, "error reading from server: EOF"), want: true},
		"wrapped gRPC EOF":         {err: fmt.Errorf("refresh: %w", grpcstatus.Error(codes.Unavailable, "error reading from server: EOF")), want: true},
		"gRPC dial timeout":        {err: grpcstatus.Error(codes.Unavailable, "dial tcp 10.0.0.2:9443: i/o timeout"), want: true},
		"gRPC unknown authority":   {err: grpcstatus.Error(codes.Unavailable, "x509: certificate signed by unknown authority")},
		"gRPC peer TLS alert":      {err: grpcstatus.Error(codes.Unavailable, "remote error: tls: bad certificate")},
		"gRPC plaintext at TLS":    {err: grpcstatus.Error(codes.Unavailable, "error reading server preface: EOF")},
		"gRPC other Unavailable":   {err: grpcstatus.Error(codes.Unavailable, "management address answered with a certificate for another node")},
		"gRPC permission denied":   {err: grpcstatus.Error(codes.PermissionDenied, "EOF")},
		"gRPC failed precondition": {err: grpcstatus.Error(codes.FailedPrecondition, "i/o timeout")},
		"budget ended":             {err: fmt.Errorf("%w: %w", ErrInconclusive, io.EOF)},
		"canceled":                 {err: context.Canceled},
		"deadline":                 {err: fmt.Errorf("wait: %w", context.DeadlineExceeded)},
		"plain error":              {err: errors.New("generation is not committed")},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Transient(test.err); got != test.want {
				t.Fatalf("Transient(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}

// The stream error of net/http is private and can change with the Go release,
// so this provokes it on a real connection.
func TestTransientNetHTTPStreamReset(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	response, err := server.Client().Get(server.URL)
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("request succeeded, want a stream reset")
	}
	if !Transient(err) {
		t.Fatalf("Transient(%v) = false, want true", err)
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }
