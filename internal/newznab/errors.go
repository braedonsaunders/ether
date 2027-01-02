// Package newznab implements core.Indexer against Newznab-compatible
// Usenet indexers, with per-indexer daily budgets and a result cache.
package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// APIError is a typed Newznab error document (<error code=".." description=".."/>)
// or an HTTP-level failure translated into the same shape.
type APIError struct {
	Code         int
	Description  string
	HTTPStatus   int
	DocumentCode int
	Budget       bool // daily limit / rate limited; unwraps to core.ErrBudgetExhausted
}

func (e *APIError) Error() string {
	return fmt.Sprintf("newznab error %d: %s", e.Code, e.Description)
}

func (e *APIError) Unwrap() error {
	if e.Budget {
		return core.ErrBudgetExhausted
	}
	if e.Code == 100 || e.Code == 101 || e.Code == 102 || e.Code == 401 || e.Code == 403 {
		return core.ErrSourceAuth
	}
	return nil
}

// apiError builds an *APIError, classifying budget exhaustion.
func quotaDescription(desc string) bool {
	lower := strings.ToLower(desc)
	return strings.Contains(lower, "api limit") ||
		(strings.Contains(lower, "limit") && (strings.Contains(lower, "reached") ||
			strings.Contains(lower, "exceeded") || strings.Contains(lower, "exhausted")))
}

// allowanceSpent reports an API answer that says an allowance is used up,
// rather than that requests come too fast.
func allowanceSpent(e *APIError) bool {
	return quotaDescription(e.Description) || e.Code == 500 || e.Code == 501
}

func apiError(code int, desc string) error {
	budget := code == 429 || quotaDescription(desc) || strings.Contains(strings.ToLower(desc), "too many requests")
	return &APIError{Code: code, Description: desc, Budget: budget}
}

// Codes 500 and 501 mean quota exhaustion in an API error document,
// but HTTP 500/501 statuses alone are server failures, not quota signals.
func documentError(code int, desc string) error {
	e := apiError(code, desc).(*APIError)
	e.Budget = e.Budget || code == 500 || code == 501
	e.DocumentCode = code
	return e
}

// humanError renders an error for the setup wizard.
func humanError(indexer string, err error) error {
	if err == nil {
		return nil
	}
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Code == 100:
			return fmt.Errorf("indexer %q: incorrect API key", indexer)
		case ae.DocumentCode == 501:
			return fmt.Errorf("indexer %q: the service reports that its download limit was reached", indexer)
		case ae.DocumentCode == 500 || quotaDescription(ae.Description):
			return fmt.Errorf("indexer %q: the service reports that its API limit was reached", indexer)
		case ae.Budget || ae.HTTPStatus == http.StatusTooManyRequests:
			return fmt.Errorf("indexer %q: the service asked Ether to wait because it received too many requests", indexer)
		case ae.Code == 101:
			return fmt.Errorf("indexer %q: account suspended", indexer)
		case ae.Code == 102:
			return fmt.Errorf("indexer %q: account not verified", indexer)
		case ae.Code == 103:
			return fmt.Errorf("indexer %q: registration denied", indexer)
		default:
			return fmt.Errorf("indexer %q: %s (code %d)", indexer, ae.Description, ae.Code)
		}
	}
	return fmt.Errorf("indexer %q: %w", indexer, err)
}

// RateLimitError is a backend's rate-limit refusal (HTTP 429). The Client
// pauses the indexer until RetryAfter, a Retry-After header value ("" for
// the default pause), exactly as for a Newznab 429.
type RateLimitError struct {
	RetryAfter string
	Err        error
}

func (e *RateLimitError) Error() string { return e.Err.Error() }

func (e *RateLimitError) Unwrap() []error { return []error{e.Err, core.ErrBudgetExhausted} }

type partialRateLimitKey struct{}

type partialRateLimit struct {
	mu sync.Mutex
	rl *RateLimitError
}

func (p *partialRateLimit) set(rl *RateLimitError) {
	p.mu.Lock()
	if p.rl == nil {
		p.rl = rl
	}
	p.mu.Unlock()
}

func (p *partialRateLimit) get() *RateLimitError {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rl
}

// AccountRefusedError is a backend's account refusal: the site turned
// Ether's key, login or session away (Code is its HTTP status when it
// gave one, else 0). The Client rests the account exactly as for a
// Newznab refusal, so a backend never has to keep its own pause.
type AccountRefusedError struct {
	Code int
	Err  error
}

func (e *AccountRefusedError) Error() string { return e.Err.Error() }

func (e *AccountRefusedError) Unwrap() []error { return []error{e.Err, core.ErrSourceAuth} }

// refusalCode is the status or document code that turned the account
// away, from whichever refusal shape carries it, else 0.
func refusalCode(err error) int {
	var rest *accountRestError
	if errors.As(err, &rest) {
		return rest.code
	}
	var refused *AccountRefusedError
	if errors.As(err, &refused) {
		return refused.Code
	}
	var ae *APIError
	if errors.As(err, &ae) {
		// The document code says what the indexer meant; the HTTP
		// status only says how it was carried (a 403 can carry a
		// document "100 incorrect API key").
		if ae.DocumentCode != 0 {
			return ae.DocumentCode
		}
		if ae.HTTPStatus != 0 {
			return ae.HTTPStatus
		}
		return ae.Code
	}
	return 0
}

type partialRefusedKey struct{}

type partialRefused struct {
	mu sync.Mutex
	rf *AccountRefusedError
}

func (p *partialRefused) set(rf *AccountRefusedError) {
	p.mu.Lock()
	if p.rf == nil {
		p.rf = rf
	}
	p.mu.Unlock()
}

func (p *partialRefused) get() *AccountRefusedError {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rf
}

// NoteBackendAccountRefused records an account refusal observed after an
// earlier lookup in the same backend search succeeded, so the Client
// still rests the account while returning the partial results.
func NoteBackendAccountRefused(ctx context.Context, rf *AccountRefusedError) {
	if rf == nil {
		return
	}
	if p, ok := ctx.Value(partialRefusedKey{}).(*partialRefused); ok && p != nil {
		p.set(rf)
	}
}

// NoteBackendRateLimit records a rate-limit response observed after an earlier
// lookup in the same backend search succeeded, so the Client still pauses the
// indexer while returning the partial results.
func NoteBackendRateLimit(ctx context.Context, rl *RateLimitError) {
	if rl == nil {
		return
	}
	if p, ok := ctx.Value(partialRateLimitKey{}).(*partialRateLimit); ok && p != nil {
		p.set(rl)
	}
}
