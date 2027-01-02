package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

type fakeSeasonSchedule struct{ TitleSchedules }

func (fakeSeasonSchedule) TitleSeasonSchedule(context.Context, core.RatingKey, int) ([]catalog.DatedEpisode, error) {
	later := time.Now().Add(30 * 24 * time.Hour)
	return []catalog.DatedEpisode{
		{Season: 1, Episode: 1, Released: later},
		{Season: 1, Episode: 2, Released: later},
	}, nil
}

func TestSeasonScheduleMarksEpisodesWithOwnFiles(t *testing.T) {
	h := &Handler{deps: Deps{
		TitleSchedules: fakeSeasonSchedule{},
		OwnEpisodeFile: func(_ context.Context, _ core.RatingKey, _, episode int) bool { return episode == 1 },
	}}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.SetPathValue("key", core.ShowKey(42).String())
	r.SetPathValue("season", "1")
	w := httptest.NewRecorder()
	h.handleCatalogTitleSeason(w, r)
	var got struct {
		Episodes []episodeCard `json:"episodes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Episodes) != 2 {
		t.Fatalf("season: %d %s", w.Code, w.Body)
	}
	if !got.Episodes[0].OwnFile || got.Episodes[1].OwnFile {
		t.Fatalf("own files = %+v", got.Episodes)
	}
}
