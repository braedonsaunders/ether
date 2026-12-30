package debrid

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type previewTestCache struct {
	busy atomic.Bool
	*memCache
	core.HeldSegments
	core.SegmentPreviewCache
}

// This in-memory cache has no pieces from an earlier server run.
func (*previewTestCache) CheckPreviewSegment(string, int, [8]byte, int64) error { return nil }

func (c *previewTestCache) PreviewRoom(string, [8]byte, int64) error {
	if c.busy.Load() {
		return core.ErrPreviewBusy
	}
	return nil
}
func (c *previewTestCache) HasIndexedSegment(id string, seg int) bool { return c.Has(id, seg) }

// Each handoff to the writer needs its own allowance for the rounded run.
// A failed dial costs nothing, even on a later hop.
func TestPreviewHopCharge(t *testing.T) {
	for _, tc := range []struct {
		name            string
		limit, requests int
		fail, cut       bool
	}{
		{"no credit", 0, 0, false, false},
		{"one hop", 1, 1, false, false},
		{"two hops", 2, 2, false, false},
		{"connection failed", 2, 1, true, false},
		{"cut off", 2, 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const run = 2 * testBlock
				var spent int64
				n := 0
				s := previewTestFile(t, config.DebridRealDebrid, EngineOptions{Cache: &previewTestCache{memCache: newMemCache()}})
				s.f.e.previewClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					n++
					if spent != int64(n*run) {
						t.Errorf("hop %d: charged %d before dispatch", n, spent)
					}
					if n == 2 && tc.fail {
						return nil, io.ErrUnexpectedEOF
					}
					trace := httptrace.ContextClientTrace(req.Context())
					trace.GotConn(httptrace.GotConnInfo{})
					if n == 1 {
						return &http.Response{Request: req, StatusCode: 302, Header: http.Header{"Location": {"https://other.example/"}}, Body: http.NoBody}, nil
					}
					if tc.cut {
						if trace.WroteRequest != nil {
							trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrClosedPipe})
						}
						s.f.e.previewGivesWay()
						return nil, context.Canceled
					}
					return &http.Response{Request: req, StatusCode: 500, Body: http.NoBody}, nil
				})}
				ctx := core.WithQuotaBudget(t.Context(), func(_ context.Context, resource, key string, amount int64) error {
					if resource != "bytes" || key != config.DebridRealDebrid {
						t.Errorf("charge for %q %q", resource, key)
					}
					if spent+amount > int64(tc.limit*run) {
						return core.ErrBudgetExhausted
					}
					spent += amount
					return nil
				})
				cost, err := s.FillPreview(ctx, 40*testBlock+1, testBlock)
				if cost.Requests != tc.requests || spent != cost.Asked || spent != int64(tc.requests*run) || errors.Is(err, core.ErrBudgetExhausted) != (tc.limit < 2) {
					t.Errorf("cost %+v, charged %d: %v", cost, spent, err)
				}
			})
		})
	}
}

func TestPreviewLocalRefusal(t *testing.T) {
	for _, want := range []error{core.ErrBudgetExhausted, core.ErrNotAvailable, core.ErrPreviewBusy} {
		t.Run(want.Error(), func(t *testing.T) {
			cache := &previewTestCache{memCache: newMemCache()}
			s := previewTestFile(t, config.DebridRealDebrid, EngineOptions{Cache: cache})
			ctx := core.WithQuotaBudget(t.Context(), func(context.Context, string, string, int64) error { return want })
			if _, err := s.FillPreview(ctx, 0, testBlock); err != want {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}
