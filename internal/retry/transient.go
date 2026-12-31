package retry

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// Transient reports whether err is a transport-level failure that a later
// identical attempt can succeed past: a dropped, reset, refused or timed-out
// connection, an HTTP request that got no response, an interrupted Body, a gRPC
// Unavailable that carries a transport failure, or an AbortIdle abort.
// A node that is shutting down, rebooting or restarting its agent produces
// these. Credential and authority failures, a TLS alert received from the peer,
// and failures of a budget that ended are not transient. A network timeout that
// matches context.DeadlineExceeded counts as an ended budget here;
// TransientAttempt accepts it.
//
// A caller that receives an HTTP status classifies it with TransientStatus.
// Callers add only what is specific to their protocol, such as a registry 429.
func Transient(err error) bool {
	if err == nil || errors.Is(err, ErrInconclusive) || errors.Is(err, context.Canceled) {
		return false
	}
	// An idle abort ends one attempt, not the caller's budget.
	if errors.Is(err, ErrIdle) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return dns.IsTemporary || dns.IsTimeout
	}
	// An alert has the type of a transport failure, so exclude it first.
	if receivedTLSAlert(err) {
		return false
	}
	var transport net.Error
	var operation *net.OpError
	if errors.Is(err, ErrInterrupted) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.As(err, &operation) || (errors.As(err, &transport) && transport.Timeout()) ||
		unanswered(err) {
		return true
	}
	// gRPC reports a transport failure only as the text of an Unavailable
	// status, which also carries TLS verification and handshake failures, so
	// the text must name a transport failure and no credential failure.
	message := grpcstatus.Convert(err).Message()
	return grpcstatus.Code(err) == codes.Unavailable && transportText(message) && !credentialText(message)
}

// unanswered reports whether err is an HTTP request that got no response for a
// reason other than its URL or the server's TLS identity. The transport reports
// some interruptions, such as an HTTP/2 GOAWAY, only as private types, so this
// excludes the lasting failures instead of listing the passing ones.
func unanswered(err error) bool {
	var request *url.Error
	if !errors.As(err, &request) || request.Op == "parse" {
		return false
	}
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	return !errors.As(err, &certificate) && !errors.As(err, &record) && !errors.Is(err, http.ErrSchemeMismatch)
}

// TransientAttempt is Transient plus network timeouts, for the failure of an
// attempt that can carry its own timeout, such as an http.Client.Timeout or a
// net.Dialer deadline. The error alone cannot tell such a timeout from the end
// of the caller's budget, so TransientAttempt is valid only as the classifier of
// Backoff.Do, Backoff.DoAttempts or Await, which check the caller's context
// first, or as an AbortIdle interrupted predicate inside one of them. Any other
// caller checks ContextError before calling it.
func TransientAttempt(err error) bool {
	if errors.Is(err, ErrInconclusive) || errors.Is(err, context.Canceled) {
		return false
	}
	var timeout net.Error
	return Transient(err) || errors.As(err, &timeout) && timeout.Timeout()
}

// TransientStatus reports whether an HTTP response status is a server failure
// that a later identical request can succeed past.
func TransientStatus(status int) bool {
	return status >= 500 && status <= 599
}

// receivedTLSAlert reports whether the peer sent a TLS alert. crypto/tls
// returns one as a *net.OpError, which net/http wraps in a second one when the
// peer is a proxy.
func receivedTLSAlert(err error) bool {
	var operation *net.OpError
	for errors.As(err, &operation) {
		if operation.Op == "remote error" {
			return true
		}
		err = operation.Err
	}
	return false
}

// transportText recognises the text of a dropped, reset, refused or timed-out
// connection.
func transportText(message string) bool {
	for _, failure := range []string{"EOF", "i/o timeout", "connection refused", "connection reset", "connection closed", "broken pipe", "transport is closing", "no route to host", "network is unreachable"} {
		if strings.Contains(message, failure) {
			return true
		}
	}
	return false
}

// credentialText recognises the text of a failed TLS verification, a peer's
// TLS alert, or a plaintext client at a TLS listener. Retrying them changes
// nothing until the operator selects other credentials.
func credentialText(message string) bool {
	return strings.Contains(message, "x509:") || strings.Contains(message, "tls:") || strings.Contains(message, "server preface")
}
