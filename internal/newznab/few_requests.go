package newznab

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

// sourceRequests counts what one Keep search is charged at one source.
type sourceRequests struct {
	charged atomic.Int32
	limit   int32       // 0 for none
	known   atomic.Bool // answered from what an earlier search left
}

type sourceRequestsKey struct{}

func requestsOf(ctx context.Context) *sourceRequests {
	r, _ := ctx.Value(sourceRequestsKey{}).(*sourceRequests)
	return r
}

// RequestsSpent reports whether a search with core.WithFewRequests has been
// charged all it may at this source. A backend asks before each request and
// ends with what it has: that is its whole answer.
func RequestsSpent(ctx context.Context) bool {
	r := requestsOf(ctx)
	return r != nil && r.limit > 0 && r.charged.Load() >= r.limit
}

// Search implements core.Indexer. It counts what a Keep search is charged and
// records whether this source answered it (core.WithSourceAnswers).
func (c *Client) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	if !keepFlight(ctx) {
		return c.search(ctx, req)
	}
	asked := &sourceRequests{}
	if core.FewRequests(ctx) {
		asked.limit = 2
		if cfg := c.Config(); cfg.IsAddon() || cfg.IsStremio() {
			asked.limit = 1
		}
	}
	ctx, missed := core.WithSearchCoverage(context.WithValue(ctx, sourceRequestsKey{}, asked))
	rows, err := c.search(ctx, req)
	var never *core.KeepPolicyError
	switch {
	case errors.As(err, &never):
		core.NoteSourceAnswer(ctx, core.SourceRefused, never.Kind)
	case err != nil:
		core.NoteSourceAnswer(ctx, core.SourceFailed)
	case len(rows) > 0:
		core.NoteSourceAnswer(ctx, core.SourceAnswered)
	case missed.KeepPolicyOnly():
		core.NoteSourceAnswer(ctx, core.SourceRefused, missed.KeepCoverage()...)
	case missed.Incomplete():
		core.NoteSourceAnswer(ctx, core.SourceFailed)
	case asked.known.Load() || asked.charged.Load() > 0:
		core.NoteSourceAnswer(ctx, core.SourceAnswered)
	default:
		core.NoteSourceAnswer(ctx, core.SourceUnused)
	}
	return rows, err
}

// noteKnown records that the search was answered without a request.
func noteKnown(ctx context.Context) {
	if r := requestsOf(ctx); r != nil {
		r.known.Store(true)
	}
}

// countRequest counts a charged search request, until finish says that it was
// not sent. Capabilities are not the search's.
func countRequest(ctx context.Context, kind string, finish func(bool) error) func(bool) error {
	r := requestsOf(ctx)
	if _, _, caps := capsRequest(ctx); r == nil || caps || kind != "hit" {
		return finish
	}
	r.charged.Add(1)
	return func(sent bool) error {
		if !sent {
			r.charged.Add(-1)
		}
		return finish(sent)
	}
}

// fewKey sets what a search with few requests found apart from what a full
// one finds. It reads that first, and never leaves its own in its place.
const fewKey = "|few"

// fewAttempts are the first query by ID and the plain query by the main title,
// of attempts in their usual order.
func fewAttempts(attempts []url.Values) []url.Values {
	var out []url.Values
	first := func(is func(url.Values) bool) bool {
		i := slices.IndexFunc(attempts, is)
		if i >= 0 {
			out = append(out, attempts[i])
		}
		return i >= 0
	}
	first(func(v url.Values) bool { return v.Get("q") == "" })
	if !first(func(v url.Values) bool { return v.Get("q") != "" && v.Get("t") == "search" }) {
		first(func(v url.Values) bool { return v.Get("q") != "" })
	}
	return out
}
