package newznab

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// ErrNotNZB marks an answer that is no whole NZB: empty, a page, or cut off. It
// says nothing of the post: the indexer, or something before it, had a bad moment.
var ErrNotNZB = errors.New("not an NZB")

const (
	oddAnswerRest    = 2 * time.Minute // after the first; doubles with each one that follows
	oddAnswerRestMax = 6 * time.Hour
)

// oddAnswers counts the odd answers for a release since its last whole NZB.
type oddAnswers struct {
	count int
	last  time.Time
}

// wholeNZB refuses a download that lost its end or lists no parts. Other files
// are read by whoever plays them, once.
func wholeNZB(body []byte) error {
	tail := bytes.ToLower(body[max(0, len(body)-4096):])
	if bytes.Contains(tail, []byte("</nzb")) && bytes.Contains(body, []byte("<segment ")) {
		return nil
	}
	_, err := nzb.Parse(body)
	if errors.Is(err, nzb.ErrInvalid) && !errors.Is(err, nzb.ErrTooManyMissingPieces) {
		return fmt.Errorf("%w: %v", ErrNotNZB, err)
	}
	return nil
}

// restAfterOddAnswer is how long r rests when err is an odd answer, else nil.
func (c *Client) restAfterOddAnswer(r core.Release, err error, now time.Time) *GrabRefusal {
	id := nzbFlightKey(r)
	c.nzbFlightMu.Lock()
	defer c.nzbFlightMu.Unlock()
	if err == nil {
		delete(c.nzbOddAnswers, id)
	}
	if !errors.Is(err, ErrNotNZB) {
		return nil
	}
	if c.nzbOddAnswers == nil {
		c.nzbOddAnswers = make(map[string]oddAnswers)
	}
	if len(c.nzbOddAnswers) >= 4096 {
		maps.DeleteFunc(c.nzbOddAnswers, func(_ string, o oddAnswers) bool { return now.Sub(o.last) > 2*oddAnswerRestMax })
	}
	o := c.nzbOddAnswers[id]
	if now.Sub(o.last) > 2*oddAnswerRestMax {
		o.count = 0
	}
	rest := min(oddAnswerRest<<min(o.count, 10), oddAnswerRestMax)
	if _, known := c.nzbOddAnswers[id]; known || len(c.nzbOddAnswers) < 4096 {
		c.nzbOddAnswers[id] = oddAnswers{count: o.count + 1, last: now}
	}
	return &GrabRefusal{RetryAt: now.Add(rest), Answer: err}
}
