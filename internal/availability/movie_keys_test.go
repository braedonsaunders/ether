package availability

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Every film's key lies in the range that is walked, also that of one put in by hand or
// from an own folder, which has no TMDB number, and nothing else's does.
func TestFilmsKeysLieTogether(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first, _ := core.AllocatedKey(core.KindMovie, 1)
	last, _ := core.AllocatedKey(core.KindMovie, core.AllocatedKeyMaxSeq-1)
	series, _ := core.AllocatedKey(core.KindShow, 1)
	for key, want := range map[core.RatingKey]bool{core.MovieKey(1): true, core.MovieKey(1 << 31): true, first: true, last: true,
		core.ShowKey(1): false, series: false, core.SeasonKey(1, 1): false, core.EpisodeKey(1, 1, 1): false} {
		var in bool
		if err := db.QueryRowContext(t.Context(), `SELECT `+movieKeys("key")+` FROM (SELECT CAST(? AS BIGINT) AS key) k`, int64(key)).Scan(&in); err != nil || in != want {
			t.Errorf("key %d is in the range: %v, want %v, %v", key, in, want, err)
		}
	}
}
