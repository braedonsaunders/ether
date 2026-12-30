package problems

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/events"
)

// Hunt (saying what isn't true): an indexer whose limit is reached
// (Newznab document 500 "request limit", 501 "download limit") did
// not necessarily get "too many requests too quickly" — the allowance
// can be used slowly, or shared with another app — and neither code
// says the limit is a daily one. The words must follow the code the
// payload carries; a real too-fast refusal keeps its words.
func TestLimitReachedIsNotDescribedAsTooFast(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		document   int
		wantSpeed  bool
		wantPhrase string
	}{
		{"request limit", 200, 500, false, "used everything its plan allows for now"},
		{"download limit", 200, 501, false, "used everything its plan allows for now"},
		{"too fast", 429, 0, true, "too many arrived too quickly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, c := newTestService(t, Options{})
			payload := events.IndexerRateLimitedPayload{
				IndexerID: "idx-1", IndexerName: "Example Indexer",
				RetryAfterMS: int64(15 * time.Minute / time.Millisecond),
				StatusCode:   tc.status, DocumentCode: tc.document,
			}
			for range 3 { // throttle occurrences open only in threes
				s.HandleEvent(ctx, envelope(t, events.EventIndexerRateLimited, c.t, payload))
				c.t = c.t.Add(time.Minute)
			}
			page, _ := s.List(ctx, Query{})
			if len(page.Items) != 1 {
				t.Fatalf("problems %+v", page.Items)
			}
			p, err := s.Get(ctx, page.Items[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(p.SummaryText, tc.wantPhrase) && !tc.wantSpeed {
				t.Fatalf("summary = %q, want allowance wording", p.SummaryText)
			}
			hasSpeed := strings.Contains(p.SummaryText, "too many arrived too quickly") || strings.Contains(p.SummaryText, "slow down")
			if hasSpeed != tc.wantSpeed {
				t.Fatalf("summary = %q, speed wording = %v, want %v", p.SummaryText, hasSpeed, tc.wantSpeed)
			}
			if !tc.wantSpeed {
				if strings.Contains(p.Headline, "slow down") {
					t.Fatalf("headline = %q, want allowance wording", p.Headline)
				}
				if strings.Contains(p.SummaryText, "day") || strings.Contains(p.SummaryText, "today") {
					t.Fatalf("summary claims a daily limit the code never stated: %q", p.SummaryText)
				}
			}
			// Resolved wording follows the same code.
			s.HandleEvent(ctx, envelope(t, events.EventSourceThrottleRecovered, c.t, events.SourceThrottlePayload{
				SourceID: p.Subject.ID, SourceName: "Example Indexer", SourceKind: "indexer",
			}))
			p, err = s.Get(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantSpeed {
				if !strings.Contains(p.SummaryText, "too many arrived too quickly") && !strings.Contains(p.SummaryText, "slow down") {
					t.Fatalf("resolved summary = %q, want the too-fast wording kept", p.SummaryText)
				}
			} else if strings.Contains(p.SummaryText, "too many arrived too quickly") || strings.Contains(p.SummaryText, "slow down") {
				t.Fatalf("resolved summary describes a used-up limit as asking too quickly: %q", p.SummaryText)
			}
		})
	}
}
