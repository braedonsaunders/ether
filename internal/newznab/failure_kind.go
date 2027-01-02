package newznab

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// unreadableError marks an answer that arrived and could not be read.
type unreadableError struct{ error }

func (e unreadableError) Unwrap() error { return e.error }

// Unreadable marks err as an answer that arrived and could not be read.
func Unreadable(err error) error { return unreadableError{err} }

type statusError struct {
	error
	status int
}

func (e statusError) Unwrap() error { return e.error }

// StatusError marks err as an answer with this HTTP status.
func StatusError(status int, err error) error { return statusError{err, status} }

// FailureKind names, for the log, why a source's request failed. It is told
// from the error's types alone: its text can name the indexer, its address or
// its key.
func FailureKind(err error) string {
	var api *APIError
	var refused *AccountRefusedError
	var answered statusError
	var unread unreadableError
	var network net.Error
	var certificate *tls.CertificateVerificationError
	status, document := 0, 0
	switch {
	case errors.As(err, &api):
		status, document = api.HTTPStatus, api.DocumentCode
	case errors.As(err, &refused):
		status = refused.Code
	case errors.As(err, &answered):
		status = answered.status
	}
	code := ""
	if status >= 300 {
		code = fmt.Sprintf(" (HTTP %d)", status)
	} else if document != 0 {
		code = fmt.Sprintf(" (indexer error %d)", document)
	}
	switch {
	case errors.Is(err, core.ErrSourceAuth):
		return "sign-in refused" + code
	case errors.Is(err, core.ErrBudgetExhausted):
		return "request limit reached" + code
	case logredact.ErrorKind(err) == "timeout":
		return "timed out"
	case code != "":
		return "error answer" + code
	case errors.As(err, &unread):
		return "answer not readable"
	case errors.As(err, &network), errors.As(err, &certificate), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection failed"
	}
	return "other"
}
