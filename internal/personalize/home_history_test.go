package personalize

import (
	"testing"
	"time"
)

// What Home showed is removed after 100 days, in more than one turn, and nothing newer.
func TestHomeHistoryEnds(t *testing.T) {
	h := newHarness(t, nil)
	ctx := t.Context()
	const days = 100 + 3*homePruneBatch
	for day := range days {
		at := testNow.AddDate(0, 0, -day)
		if _, err := h.db.ExecContext(ctx, `INSERT INTO personalize_home_impressions(user_id,window_id,observed_at,payload) VALUES(7,?,?,'[]')`,
			at.UnixNano()/int64(homeImpressionWindow), ms(at)); err != nil {
			t.Fatal(err)
		}
	}
	const kept = homeKeptDays + 1
	for _, want := range []int64{days - kept, 0} {
		removed, err := pruneHomes(ctx, h.db, testNow)
		left := h.count(`SELECT COUNT(*) FROM personalize_home_impressions`)
		if err != nil || removed != want || left != kept {
			t.Fatalf("%d rows removed, want %d; %d left, want %d; %v", removed, want, left, kept, err)
		}
	}
	if oldest := h.count(`SELECT MIN(observed_at)/1000 FROM personalize_home_impressions`); int64(oldest) != testNow.AddDate(0, 0, -homeKeptDays).Unix() {
		t.Fatalf("the oldest row is of %v", time.Unix(int64(oldest), 0))
	}
}
