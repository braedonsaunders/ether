package transport

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"syscall"

	tls "github.com/refraction-networking/utls"
)

// Error carries the code Node would give the same failure.
type Error struct {
	Code string
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

var (
	errConnClosed = errors.New("connection closed before the response")
	errGoAway     = errors.New("server is closing the connection")
)

func classify(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: code(err), Err: err}
}

func code(err error) string {
	var dnsErr *net.DNSError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var certErr x509.CertificateInvalidError
	var alert tls.AlertError
	switch {
	case errors.Is(err, context.DeadlineExceeded), isTimeout(err):
		return "ETIMEDOUT"
	case errors.Is(err, context.Canceled):
		return "ABORT_ERR"
	case errors.As(err, &dnsErr):
		return "ENOTFOUND"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "ECONNREFUSED"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, errConnClosed), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "ECONNRESET"
	case errors.Is(err, syscall.EHOSTUNREACH):
		return "EHOSTUNREACH"
	case errors.Is(err, syscall.ENETUNREACH):
		return "ENETUNREACH"
	case errors.As(err, &hostErr):
		return "ERR_TLS_CERT_ALTNAME_INVALID"
	case errors.As(err, &authErr):
		return "UNABLE_TO_GET_ISSUER_CERT_LOCALLY"
	case errors.As(err, &certErr):
		if certErr.Reason == x509.Expired {
			return "CERT_HAS_EXPIRED"
		}
		return "ERR_TLS_CERT_INVALID"
	case errors.As(err, &alert):
		return "ERR_SSL_HANDSHAKE_FAILURE"
	}
	return "ERR_IMPERSONATE"
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isStale(err error) bool {
	return errors.Is(err, errConnClosed) || errors.Is(err, errGoAway) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, net.ErrClosed)
}
