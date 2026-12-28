package core

import (
	"errors"
	"time"
)

// PlayerRefusalWait is a refusal that a player's buffer usually covers. A film
// may begin when the source serves again within it.
const PlayerRefusalWait = 25 * time.Second

// SourceCooldownError carries a safe internal deadline and the account label.
type SourceCooldownError struct {
	Account string
	Until   time.Time
	Cause   error
	Assumed bool // see DebridThrottleError
}

func (e *SourceCooldownError) RetryAt() time.Time { return e.Until }
func (e *SourceCooldownError) RetryAssumed() bool { return e.Assumed }
func (e *SourceCooldownError) Unwrap() error      { return e.Cause }
func (e *SourceCooldownError) Error() string {
	return e.Account + " asked Ether to slow down until " + e.Until.Local().Format("15:04")
}

// SourceRetryAt returns the earliest cooldown deadline in an error chain.
func SourceRetryAt(err error) time.Time {
	switch e := err.(type) {
	case interface{ RetryAt() time.Time }:
		return e.RetryAt()
	case interface{ Unwrap() error }:
		return SourceRetryAt(e.Unwrap())
	case interface{ Unwrap() []error }:
		var first time.Time
		for _, cause := range e.Unwrap() {
			if at := SourceRetryAt(cause); !at.IsZero() && (first.IsZero() || at.Before(first)) {
				first = at
			}
		}
		return first
	default:
		return time.Time{}
	}
}

// SourcePausedUntil returns when Ether itself asks a source again that failed for
// now, or a zero time for any other error. Nobody named that time, unlike
// SourceRetryAt's: the source may be back sooner or later, and no viewer is told.
func SourcePausedUntil(err error) time.Time {
	var pause interface{ PausedUntil() time.Time }
	if errors.As(err, &pause) {
		return pause.PausedUntil()
	}
	return time.Time{}
}

// SourceRetryAssumed reports that SourceRetryAt is only when Ether asks again,
// because the source refused without a time. A viewer is told no time then.
func SourceRetryAssumed(err error) bool {
	var wait interface{ RetryAssumed() bool }
	return errors.As(err, &wait) && wait.RetryAssumed()
}

// PlaybackCooldownError means source selection exhausted the usable choices
// and at least one will become eligible when its account cooldown expires.
type PlaybackCooldownError struct {
	*SourceCooldownError
}

// EarliestSourceCooldown retains only one deadline and a safe account label.
// It does not keep the failed release, transport or response attached.
type EarliestSourceCooldown struct {
	first *SourceCooldownError
}

func (c *EarliestSourceCooldown) Add(err error) {
	switch e := err.(type) {
	case *PlaybackCooldownError:
		c.Add(e.SourceCooldownError)
	case *SourceCooldownError:
		c.add(e.Account, e.Until, e.Assumed)
	case *DebridThrottleError:
		c.add(e.Provider, e.Until, e.Assumed)
	case interface{ Unwrap() error }:
		c.Add(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, err := range e.Unwrap() {
			c.Add(err)
		}
	}
}

func (c *EarliestSourceCooldown) add(account string, until time.Time, assumed bool) {
	if !until.IsZero() && (c.first == nil || until.Before(c.first.Until)) {
		c.first = &SourceCooldownError{Account: account, Until: until, Cause: ErrSourceUnavailable, Assumed: assumed}
	}
}

func (c *EarliestSourceCooldown) Failure() *PlaybackCooldownError {
	if c.first == nil {
		return nil
	}
	return &PlaybackCooldownError{c.first}
}
