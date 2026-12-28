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
