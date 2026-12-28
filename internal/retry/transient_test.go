package retry

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/net/http2"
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

// net/http reports HTTP/2 interruptions as private types that can change with
// the Go release, so this provokes them on a real connection.
func TestTransientUnansweredRequest(t *testing.T) {
	for name, interrupt := range map[string]func(*http2.Framer) error{
		"stream reset": func(framer *http2.Framer) error {
			return framer.WriteRSTStream(1, http2.ErrCodeInternal)
		},
		"GOAWAY": func(framer *http2.Framer) error {
			return framer.WriteGoAway(1, http2.ErrCodeNo, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(nil)
			server.EnableHTTP2 = true
			server.TLS = &tls.Config{NextProtos: []string{"h2"}}
			server.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
				"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
					if err := interruptRequest(conn, interrupt); err != nil {
						t.Errorf("interrupt request: %v", err)
					}
				},
			}
			server.StartTLS()
			t.Cleanup(server.Close)

			response, err := server.Client().Get(server.URL)
			if err == nil {
				_ = response.Body.Close()
				t.Fatal("request succeeded, want an interruption")
			}
			if !Transient(err) {
				t.Fatalf("Transient(%v) = false, want true", err)
			}
		})
	}
}

// interruptRequest interrupts the first request on conn before its response
// and closes the connection.
func interruptRequest(conn net.Conn, interrupt func(*http2.Framer) error) error {
	defer func() { _ = conn.Close() }()
	if _, err := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); err != nil {
		return err
	}
	framer := http2.NewFramer(conn, conn)
	if err := framer.WriteSettings(); err != nil {
		return err
	}
	for {
		frame, err := framer.ReadFrame()
		if err != nil {
			return err
		}
		if frame.Header().Type == http2.FrameHeaders {
			return interrupt(framer)
		}
	}
}

func TestTransientRefusesLastingRequestFailure(t *testing.T) {
	secure := httptest.NewTLSServer(nil)
	t.Cleanup(secure.Close)
	secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	plain := httptest.NewServer(nil)
	t.Cleanup(plain.Close)

	for name, address := range map[string]string{
		"untrusted certificate": secure.URL,
		"plaintext server":      strings.Replace(plain.URL, "http:", "https:", 1),
		"malformed URL":         "http://[::1",
	} {
		t.Run(name, func(t *testing.T) {
			response, err := new(http.Client).Get(address)
			if err == nil {
				_ = response.Body.Close()
				t.Fatal("request succeeded, want a failure")
			}
			if Transient(err) {
				t.Fatalf("Transient(%v) = true, want false", err)
			}
		})
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }
