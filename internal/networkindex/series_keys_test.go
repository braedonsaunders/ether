package networkindex

import (
	"database/sql"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	_ "modernc.org/sqlite"
)

// Every series' key lies in the range that is walked, also that of one put in by hand or
// from an own folder, which has no TMDB number, and nothing else's does.
func TestSeriesKeysLieTogether(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first, _ := core.AllocatedKey(core.KindShow, 1)
	last, _ := core.AllocatedKey(core.KindShow, core.AllocatedKeyMaxSeq-1)
	film, _ := core.AllocatedKey(core.KindMovie, core.AllocatedKeyMaxSeq-1)
	season, _ := core.AllocatedKey(core.KindSeason, 1)
	for key, want := range map[core.RatingKey]bool{core.ShowKey(1): true, core.ShowKey(1 << 31): true, first: true, last: true,
		film: false, season: false, core.SeasonKey(1, 0): false, core.EpisodeKey(1, 1, 1): false} {
		var in bool
		if err := db.QueryRowContext(t.Context(), `SELECT `+seriesKeys("key")+` FROM (SELECT CAST(? AS INTEGER) AS key)`, int64(key)).Scan(&in); err != nil || in != want {
			t.Errorf("key %d is in the range: %v, want %v, %v", key, in, want, err)
		}
	}
}
