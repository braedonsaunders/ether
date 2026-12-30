package usenet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/sockerr"
)

// Errors reported by the NNTP client and the fetcher. They are wrapped with
// context; test with errors.Is.
var (
	// ErrNoSuchArticle is a 430 (or 423) reply: this provider does not have
	// the article. The fetcher turns "every provider said 430" into
	// core.ErrArticleMissing.
	ErrNoSuchArticle = errors.New("nntp: no such article")
	// ErrAuthFailed means the provider refused a login, and not for its capacity as far as
	// its words tell. Whether the password is wrong is for the breaker (loginRefused).
	ErrAuthFailed = errors.New("nntp: authentication failed")
	// ErrAuthRequired is a 480 reply to a command.
	ErrAuthRequired = errors.New("nntp: authentication required")
	// ErrServiceUnavailable is a 400/502 greeting or reply: the server is
	// refusing service, usually because of too many connections.
	ErrServiceUnavailable = errors.New("nntp: service unavailable")
	// ErrConnectionLimit is a temporary account/session capacity refusal.
	ErrConnectionLimit = fmt.Errorf("nntp: connection limit: %w", ErrServiceUnavailable)
	// ErrNoSuchGroup is a 411 reply to GROUP.
	ErrNoSuchGroup = errors.New("nntp: no such group")
	// ErrCorrupt means an article was received but did not decode as valid
	// yEnc (bad CRC, wrong size, missing headers).
	ErrCorrupt = core.ErrArticleCorrupt
	// ErrInvalidMessageID rejects message-ids that would break the protocol.
	ErrInvalidMessageID = errors.New("usenet: invalid message-id")
	// ErrNoProviders means no provider is configured and enabled.
	ErrNoProviders = fmt.Errorf("usenet: no usable providers: %w", core.ErrSourceUnavailable)
	// ErrProviderBackoff means a provider is temporarily skipped after
	// repeated connection failures.
	ErrProviderBackoff = fmt.Errorf("usenet: provider backing off after connection failures: %w", core.ErrSourceResting)
	// ErrProviderDisabled means a provider is disabled after an
	// authentication failure, until a background login probe succeeds or
	// its settings change.
	ErrProviderDisabled = fmt.Errorf("usenet: provider disabled after authentication failure: %w", core.ErrSourceUnavailable)
	// ErrPoolClosed means the provider was removed or the fetcher closed.
	ErrPoolClosed = errors.New("usenet: connection pool closed")
	// ErrConnBroken means a connection was used after an I/O failure.
	ErrConnBroken = errors.New("nntp: connection broken")
)

// connectError is a connection that could not be made because the network or
// the provider did not answer. No article was asked for.
type connectError struct{ error }

func (e connectError) Unwrap() error { return e.error }

// errStaleReuse is a network failure on a socket the pool had already used.
// The server dropped it while it sat idle. It is not a provider fault: the
// command is retried once on a fresh dial and the breaker is left alone.
var errStaleReuse = errors.New("usenet: stale connection")

// ProtocolError is an unexpected NNTP status reply.
type ProtocolError struct {
	Cmd  string // command verb, e.g. "BODY"
	Code int
	Msg  string
}

func (e *ProtocolError) Error() string {
	return fmt.Sprintf("nntp: %s: unexpected reply %d %s", e.Cmd, e.Code, e.Msg)
}

// Unwrap maps well-known codes to sentinel errors.
func (e *ProtocolError) Unwrap() error {
	switch e.Code {
	case 400, 481, 482, 502:
		switch msg := strings.ToLower(e.Msg); {
		case isConnLimitMsg(msg):
			return ErrConnectionLimit
		case isRateLimitReply(msg), strings.Contains(msg, "maintenance"), strings.Contains(msg, "temporarily unavailable"):
			return ErrServiceUnavailable
		case isAuthRejection(msg):
			return ErrAuthFailed
		}
	}
	switch e.Code {
	// 451 is how some providers refuse an article that was taken
	// down: unavailable here, so another provider may still have it.
	case 430, 423, 451:
		return ErrNoSuchArticle
	case 480:
		return ErrAuthRequired
	case 481, 482:
		return ErrAuthFailed
	case 400, 502:
		return ErrServiceUnavailable
	case 411:
		return ErrNoSuchGroup
	}
	return nil
}

func isRateLimitReply(msg string) bool {
	return strings.Contains(msg, "rate limit") || strings.Contains(msg, "throttl") ||
		strings.Contains(msg, "too many login attempts") || strings.Contains(msg, "too many connection attempts") ||
		retryDelayPattern.MatchString(msg)
}

func isAuthRejection(msg string) bool {
	for _, hint := range []string{
		"authentication failed", "authentication failure", "authentication denied", "authentication rejected",
		"failed to authenticate", "invalid password", "wrong password", "bad password", "incorrect password",
		"password rejected", "invalid credential", "bad credential", "incorrect credential",
		"invalid user", "unknown user", "login failed", "failed sign-in", "too many failed login attempts",
	} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

var (
	accountCapacity = regexp.MustCompile(`\b(?:too many (?:active |open |user |simultaneous |concurrent )?|no (?:more |free |available )?|(?:max(?:imum)?|limit of) (?:[0-9]+ |number of |allowed |active |user |simultaneous |concurrent )*)(?:connections|sessions|logins|users|clients)\b` +
		`|\ball slots (?:are )?in use\b` +
		`|\b(?:connections?|sessions?) (?:limits?|quota|(?:slots? )?(?:are )?(?:full|in use)|exceeded)\b`)
	ipCapacity = regexp.MustCompile(`\b(?:simultaneous|another|multiple|too many|max(?:imum)?|different) ip address(?:es)?\b|\bip address(?:es)? limits?\b`)
)

// isConnLimitMsg recognizes explicit account capacity wording across refusal codes.
func isConnLimitMsg(msg string) bool {
	if parseConnLimit(msg) > 0 || accountCapacity.MatchString(msg) || ipCapacity.MatchString(msg) {
		return true
	}
	for _, hint := range []string{
		"already logged in", "account in use", "account already in use",
		"user already in use", "login in use", "no free connection",
	} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

// isNetworkError reports I/O-level failures: the connection is unusable.
func isNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		sockerr.IsConnReset(err) || errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, ErrConnBroken) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// isPeerClosed reports that the other side has closed the connection. A read then ends at
// once after what had arrived; on a network that is down it would wait for its deadline.
func isPeerClosed(err error) bool {
	return sockerr.IsConnReset(err) || sockerr.IsConnAborted(err) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed)
}

// isUnreachable reports a connection that was refused, or that nobody answered.
func isUnreachable(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial" || isTimeoutError(err)
}

// isTimeoutError reports a deadline or inactivity timeout: the connection
// it happened on is unusable, but it says nothing about its idle siblings.
func isTimeoutError(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// ctxErr is ctx.Err(), but also reports DeadlineExceeded as soon as the
// deadline has passed: network deadlines derived from ctx can fire a moment
// before the context's own timer, and such failures are the caller's, not
// the provider's.
func ctxErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok && !time.Now().Before(d) {
		return context.DeadlineExceeded
	}
	return nil
}

// backoffError is ErrProviderBackoff with the time it ends.
type backoffError struct {
	now, until time.Time
	cause      error
}

func (e *backoffError) Error() string {
	return fmt.Sprintf("%v for %s: %v", ErrProviderBackoff, e.until.Sub(e.now).Round(time.Millisecond), e.cause)
}
func (e *backoffError) Unwrap() error          { return ErrProviderBackoff }
func (e *backoffError) PausedUntil() time.Time { return e.until }
