package retry

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestTransient(t *testing.T) {
	dialTimeout := expiredDialError(t)

	for name, test := range map[string]struct {
		err  error
		want bool
	}{
		"nil":                      {},
		"EOF":                      {err: fmt.Errorf("read: %w", io.EOF), want: true},
		"unexpected EOF":           {err: io.ErrUnexpectedEOF, want: true},
		"reset":                    {err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}, want: true},
		"refused":                  {err: fmt.Errorf("dial: %w", syscall.ECONNREFUSED), want: true},
		"unreachable":              {err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, want: true},
		"dial timeout":             {err: dialTimeout},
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

func TestTransientStatus(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusOK:                  false,
		http.StatusForbidden:           false,
		http.StatusTooManyRequests:     false,
		499:                            false,
		http.StatusInternalServerError: true,
		http.StatusServiceUnavailable:  true,
		599:                            true,
		600:                            false,
	} {
		if got := TransientStatus(status); got != want {
			t.Errorf("TransientStatus(%d) = %t, want %t", status, got, want)
		}
	}
}

// The errors are those net, net/http and crypto/tls return for loopback peers.
func TestTransientHTTPFailure(t *testing.T) {
	// httptest supplies a certificate for 127.0.0.1 and the pool that trusts it.
	issued := httptest.NewTLSServer(nil)
	t.Cleanup(issued.Close)
	certificates := issued.TLS.Certificates
	trusted := issued.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs

	closeAfterRequest := func(conn net.Conn) { _, _ = http.ReadRequest(bufio.NewReader(conn)) }
	resetAfterRequest := func(conn net.Conn) {
		closeAfterRequest(conn)
		_ = conn.(*net.TCPConn).SetLinger(0)
	}
	stayQuiet := func(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) }
	handshake := func(config *tls.Config) func(net.Conn) {
		return func(conn net.Conn) {
			_ = tls.Server(conn, config).Handshake()
			// Closing with unread input resets the connection, which can discard an alert.
			stayQuiet(conn)
		}
	}
	tls13Only := &tls.Config{Certificates: certificates, MinVersion: tls.VersionTLS13}
	requiresClientCertificate := &tls.Config{Certificates: certificates, ClientAuth: tls.RequireAnyClientCert}
	trusting := &tls.Config{RootCAs: trusted}
	upToTLS12 := &tls.Config{RootCAs: trusted, MaxVersion: tls.VersionTLS12}
	const wait = 50 * time.Millisecond
	expired := &net.Dialer{Deadline: time.Unix(1, 0)}

	for name, test := range map[string]struct {
		scheme             string
		peer               func(net.Conn)
		transport          *http.Transport
		timeout            time.Duration
		proxied, alert     bool
		transient, attempt bool
	}{
		"connection closed":             {scheme: "http", peer: closeAfterRequest, transport: &http.Transport{}, transient: true, attempt: true},
		"connection reset":              {scheme: "http", peer: resetAfterRequest, transport: &http.Transport{}, transient: true, attempt: true},
		"response header timeout":       {scheme: "http", peer: stayQuiet, transport: &http.Transport{ResponseHeaderTimeout: wait}, attempt: true},
		"client timeout":                {scheme: "http", peer: stayQuiet, transport: &http.Transport{}, timeout: wait, attempt: true},
		"dial timeout":                  {scheme: "http", peer: stayQuiet, transport: &http.Transport{DialContext: expired.DialContext}, attempt: true},
		"TLS handshake timeout":         {scheme: "https", peer: stayQuiet, transport: &http.Transport{TLSHandshakeTimeout: wait}, transient: true, attempt: true},
		"handshake alert":               {scheme: "https", peer: handshake(tls13Only), transport: &http.Transport{TLSClientConfig: upToTLS12}, alert: true},
		"client certificate alert":      {scheme: "https", peer: handshake(requiresClientCertificate), transport: &http.Transport{TLSClientConfig: trusting}, alert: true},
		"proxy handshake alert":         {scheme: "http", peer: handshake(tls13Only), transport: &http.Transport{TLSClientConfig: upToTLS12}, proxied: true, alert: true},
		"unverified server certificate": {scheme: "https", peer: handshake(tls13Only), transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}},
	} {
		t.Run(name, func(t *testing.T) {
			address := servePeer(t, test.peer)
			target := &url.URL{Scheme: test.scheme, Host: address}
			test.transport.DisableKeepAlives = true
			if test.proxied {
				test.transport.Proxy = http.ProxyURL(&url.URL{Scheme: "https", Host: address})
				target.Host = "node.invalid"
			}

			response, err := (&http.Client{Transport: test.transport, Timeout: test.timeout}).Get(target.String())
			if err == nil {
				response.Body.Close()
				t.Fatalf("Get(%s) succeeded", target)
			}

			if got := strings.Contains(err.Error(), "remote error: tls: "); got != test.alert {
				t.Fatalf("received TLS alert = %t, want %t: %v", got, test.alert, err)
			}
			if got := Transient(err); got != test.transient {
				t.Errorf("Transient(%v) = %t, want %t", err, got, test.transient)
			}
			if got := TransientAttempt(err); got != test.attempt {
				t.Errorf("TransientAttempt(%v) = %t, want %t", err, got, test.attempt)
			}
		})
	}
}

func TestTransientAttemptEndedBudget(t *testing.T) {
	for name, err := range map[string]error{
		"nil":          nil,
		"canceled":     context.Canceled,
		"inconclusive": fmt.Errorf("%w: %w", ErrInconclusive, context.DeadlineExceeded),
	} {
		if TransientAttempt(err) {
			t.Errorf("%s: TransientAttempt(%v) = true, want false", name, err)
		}
	}
}

// The retry loop, not TransientAttempt, tells the caller's deadline from the
// timeout of one attempt.
func TestTransientAttemptRetry(t *testing.T) {
	timeout := expiredDialError(t)

	for name, test := range map[string]struct {
		attempt  func(ctx context.Context, cancel context.CancelFunc, number int) error
		attempts int
		ended    error
	}{
		"attempt timeout": {
			attempt: func(_ context.Context, _ context.CancelFunc, number int) error {
				if number < 3 {
					return timeout
				}
				return nil
			},
			attempts: 3,
		},
		"caller deadline": {
			attempt: func(ctx context.Context, _ context.CancelFunc, _ int) error {
				<-ctx.Done()
				return ctx.Err()
			},
			attempts: 1,
			ended:    context.DeadlineExceeded,
		},
		"caller cancellation": {
			attempt: func(_ context.Context, cancel context.CancelFunc, _ int) error {
				cancel()
				return timeout
			},
			attempts: 1,
			ended:    context.Canceled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				attempts := 0
				backoff := NewBackoff(time.Second, time.Second)

				err := backoff.DoAttempts(ctx, 5, func(ctx context.Context) error {
					attempts++
					return test.attempt(ctx, cancel, attempts)
				}, TransientAttempt)

				if test.ended == nil {
					if err != nil {
						t.Fatalf("DoAttempts() = %v, want success", err)
					}
				} else if !errors.Is(err, ErrInconclusive) || !errors.Is(err, test.ended) {
					t.Fatalf("DoAttempts() = %v, want inconclusive %v", err, test.ended)
				}
				if attempts != test.attempts {
					t.Fatalf("attempts = %d, want %d", attempts, test.attempts)
				}
			})
		})
	}
}

// expiredDialError returns the error of a dial whose own deadline passed.
func expiredDialError(t *testing.T) error {
	t.Helper()
	conn, err := (&net.Dialer{Deadline: time.Unix(1, 0)}).Dial("tcp", "127.0.0.1:9")
	if err == nil {
		conn.Close()
	}
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("expired dial returned %v, want a timeout", err)
	}
	return err
}

// servePeer runs serve on each connection to a loopback listener, then closes
// the connection.
func servePeer(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var running sync.WaitGroup
	running.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			running.Go(func() {
				defer conn.Close()
				serve(conn)
			})
		}
	})
	t.Cleanup(func() {
		listener.Close()
		running.Wait()
	})
	return listener.Addr().String()
}
