package retry

import (
	"context"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"syscall"

	"golang.org/x/net/http2"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// Transient reports whether err is a transport-level failure that a later
// identical attempt can succeed past: a dropped, reset, refused or timed-out
// connection, an HTTP/2 interruption, a gRPC Unavailable that carries one, or
// an AbortIdle abort.
// A node that is shutting down, rebooting or restarting its agent produces
// these. Credential and authority failures, and failures of a budget that
// ended, are not transient.
//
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
	var transport net.Error
	var operation *net.OpError
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.As(err, &operation) || (errors.As(err, &transport) && transport.Timeout()) ||
		isHTTP2Interruption(err) {
		return true
	}
	// gRPC reports a transport failure only as the text of an Unavailable
	// status, which also carries TLS verification and handshake failures, so
	// the text must name a transport failure and no credential failure.
	message := grpcstatus.Convert(err).Message()
	return grpcstatus.Code(err) == codes.Unavailable && transportText(message) && !credentialText(message)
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

func isHTTP2Interruption(err error) bool {
	for err != nil {
		switch err.(type) {
		case http2.StreamError, *http2.StreamError, http2.GoAwayError, *http2.GoAwayError:
			return true
		}
		// net/http exposes its bundled HTTP/2 errors as private types.
		// Match their type identities since their text includes peer input.
		kind := reflect.TypeOf(err)
		if kind.PkgPath() == "net/http" && (kind.Name() == "http2StreamError" || kind.Name() == "http2GoAwayError") {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}
