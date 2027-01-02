package trakt

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// A long "wait" from Trakt (a 429 whose Retry-After no single call may
// block for) rests whoever was refused: that viewer's token, or the
// client itself for calls made without one, so one viewer's limit
// never stops another's. Reads during a rest are answered 429 at
// once, without a request. Writes that meet the rest are not lost:
// watched and rated events wait in the durable import queue (see the
// worker in Start), and a pending scrobble stop defers to the rest's
// end without spending its attempts. A new token or new app keys
// start clean because the rest is keyed by them.

const restMax = 24 * time.Hour

type restState struct {
	until time.Time
	body  []byte
}

var errRested = errors.New("trakt: resting after a rate limit")

// restError reports a call answered from a rest instead of the wire.
// It still reads as Trakt's 429 to anyone classifying statuses.
type restError struct{ until time.Time }

func (e *restError) Error() string {
	return fmt.Sprintf("trakt: rate limited until %s", e.until.Format(time.RFC3339))
}

func (e *restError) Unwrap() []error {
	return []error{errRested, traktStatus(http.StatusTooManyRequests)}
}

type restHitKey struct{}

type restHit struct{ until time.Time }

// Sign-in calls (/oauth/...) rest on a key of their own, so a long
// wait on a public list can never stop a viewer's token being renewed.
func (c *Client) restKey(token string, oauth bool) [sha256.Size]byte {
	h := sha256.New()
	if oauth {
		h.Write([]byte("oauth:"))
	}
	if token != "" {
		h.Write([]byte(token))
	} else {
		id, secret := c.creds()
		h.Write([]byte("client:"))
		h.Write([]byte(id))
		h.Write([]byte{0})
		h.Write([]byte(secret))
	}
	var fp [sha256.Size]byte
	copy(fp[:], h.Sum(nil))
	return fp
}

func (c *Client) restUntil(token string, oauth bool) (time.Time, []byte, bool) {
	c.restMu.Lock()
	defer c.restMu.Unlock()
	s, ok := c.rests[c.restKey(token, oauth)]
	if !ok || !c.now().Before(s.until) {
		return time.Time{}, nil, false
	}
	return s.until, s.body, true
}

func (c *Client) noteRest(token string, oauth bool, wait time.Duration, body []byte) {
	if wait <= 0 {
		wait = c.maxWait
	}
	wait = min(wait, restMax)
	c.restMu.Lock()
	defer c.restMu.Unlock()
	if c.rests == nil {
		c.rests = make(map[[sha256.Size]byte]restState)
	}
	now := c.now()
	for fp, s := range c.rests {
		if !now.Before(s.until) {
			delete(c.rests, fp) // an expired rest forgets itself
		}
	}
	fp := c.restKey(token, oauth)
	if until := c.now().Add(wait); until.After(c.rests[fp].until) {
		c.rests[fp] = restState{until: until, body: body}
	}
}

func (c *Client) clearRests() {
	c.restMu.Lock()
	defer c.restMu.Unlock()
	clear(c.rests)
}
