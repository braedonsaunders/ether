package admin_test

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Only a film that waits for its home release says so, with the date if known.
func TestKeptHomeRelease(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	date := time.Date(2031, 3, 4, 0, 0, 0, 0, time.UTC)
	dated, undated, ahead, looking := core.MovieKey(901), core.MovieKey(902), core.MovieKey(903), core.MovieKey(904)
	for _, key := range []core.RatingKey{dated, undated, ahead, looking} {
		k, err := f.st.Add(ctx, keep.Keep{TitleKey: key}, keep.Reason{Reason: "owner", Source: "44"})
		if err != nil {
			t.Fatal(err)
		}
		j, err := f.st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
		if err != nil {
			t.Fatal(err)
		}
		if key == looking {
			continue
		}
		j.Status, j.Outcome, j.WaitUntil = keep.JobParked, keep.JobUnreleased, time.Now().Add(72*time.Hour)
		if _, err = f.st.UpdateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	f.svc.HomeWaits = func(_ context.Context, films []core.Title) (map[core.RatingKey]keep.HomeWait, error) {
		for _, film := range films {
			if film.Key == looking {
				t.Error("asked for a film that waits for nothing")
			}
		}
		return map[core.RatingKey]keep.HomeWait{dated: {Date: date, From: date.AddDate(0, 0, 2)}, undated: {From: date}, looking: {From: date}}, nil
	}
	for key, want := range map[core.RatingKey]map[string]any{
		dated: {"date": "2031-03-04T00:00:00Z", "searchFrom": "2031-03-06T00:00:00Z"}, undated: {"searchFrom": "2031-03-04T00:00:00Z"}, ahead: nil, looking: nil,
	} {
		title := f.call("owner", "GET", "/"+key.String(), 200)["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
		got, _ := title["homeRelease"].(map[string]any)
		if len(got) != len(want) || got["date"] != want["date"] || got["searchFrom"] != want["searchFrom"] {
			t.Errorf("%s: %v, want %v", key, got, want)
		}
		if key != looking && (title["state"] != "not-held/not-released" || title["warning"] != nil) {
			t.Errorf("%s: %v", key, title)
		}
	}
}
