package state

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("state_completed_home_window", "state")
	store.Register("state_completed_home_window", 1, `CREATE INDEX state_history_completed_home_window
		ON state_history(user_id, viewed_at DESC, rating_key) WHERE completed=1;`)
}

// completedCountsQuery counts the distinct films and shows (an episode or
// season counts as its show) userID completed in the window, on the same
// covering index, answering one row.
var completedCountsQuery = `SELECT
 COUNT(DISTINCT CASE WHEN rating_key/1000000000000000=1 THEN rating_key END),
 COUNT(DISTINCT ` + store.CatalogShowKeySQL("rating_key", "a.show_key") + `)
 FROM state_history LEFT JOIN catalog_allocated_child a ON a.key=rating_key WHERE user_id=? AND completed=1 AND viewed_at>=? AND viewed_at<?`

// CompletedBetween lists the distinct keys of kinds (every kind when empty)
// userID completed in [from, to), most recently completed first, limit
// entries from offset (every entry when limit <= 0). Each entry carries the
// key and its latest completion in the window.
func (s *State) CompletedBetween(ctx context.Context, userID int64, from, to time.Time, kinds []core.KeyKind, offset, limit int) ([]core.HistoryEntry, error) {
	if userID <= 0 || !to.After(from) {
		return nil, nil
	}
	history := "state_history h"
	if store.DialectOf(s.db) == store.SQLite {
		history += " INDEXED BY state_history_completed_home_window"
	}
	q := `SELECT h.rating_key,h.viewed_at FROM ` + history + `
	WHERE h.user_id=? AND h.completed=1 AND h.viewed_at>=? AND h.viewed_at<=? AND (h.viewed_at<? OR h.rating_key>?)`
	if len(kinds) > 0 {
		list := make([]string, len(kinds))
		for i, k := range kinds {
			list[i] = strconv.Itoa(int(k))
		}
		q += " AND " + store.RatingKeyKindSQL("h.rating_key") + " IN (" + strings.Join(list, ",") + ")"
	}
	q += " ORDER BY h.viewed_at DESC,h.rating_key LIMIT ?"
	// The index has the plays newest first, so the first one of a key is its latest, and
	// those of a repeated key are passed over. To ask for each play whether there is a later
	// one took a read at another place of the disk for every play.
	var out []core.HistoryEntry
	seen := map[int64]bool{}
	key, at := int64(math.MinInt64), to.UnixNano()-1
	for plays := max(completedPlays, offset+limit); ; plays = min(2*plays, 32*completedPlays) {
		read := 0
		err := func() error {
			rows, err := s.db.QueryContext(ctx, q, userID, from.UnixNano(), at, at, key, plays)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				if err := rows.Scan(&key, &at); err != nil {
					return err
				}
				if read++; seen[key] {
					continue
				}
				seen[key] = true
				if len(seen) > offset {
					out = append(out, core.HistoryEntry{UserID: userID, Key: core.RatingKey(key), ViewedAt: time.Unix(0, at).UTC(), Completed: true})
				}
				if limit > 0 && len(out) == limit {
					return nil
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
		if read < plays || limit > 0 && len(out) == limit {
			return out, nil
		}
	}
}

// completedPlays is how many plays CompletedBetween reads at first. Each step reads twice
// as many: somebody may have watched the same few episodes hundreds of times.
const completedPlays = 256

// CompletedCounts reports how many distinct films and shows userID completed
// in [from, to), an episode or season counting as its show.
func (s *State) CompletedCounts(ctx context.Context, userID int64, from, to time.Time) (movies, shows int, err error) {
	if userID <= 0 || !to.After(from) {
		return 0, 0, nil
	}
	year := from.Year()
	if ready, err := store.Applied(ctx, s.db, completedYearBackfill, 1); err != nil {
		return 0, 0, err
	} else if !ready {
		err = s.db.QueryRowContext(ctx, completedCountsQuery, userID, from.UnixNano(), to.UnixNano()).Scan(&movies, &shows)
		return movies, shows, err
	}
	if from.Equal(time.Date(year, 1, 1, 0, 0, 0, 0, from.Location())) && to.Equal(from.AddDate(1, 0, 0)) {
		utc := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
		utcEnd := utc.AddDate(1, 0, 0)
		if from.Equal(utc) && to.Equal(utcEnd) {
			err = s.db.QueryRowContext(ctx, `SELECT COALESCE(c.movies,0),COALESCE(c.shows,0)
FROM (SELECT 1) AS singleton LEFT JOIN state_completed_year_count c ON c.user_id=? AND c.year=?`,
				userID, year).Scan(&movies, &shows)
			return movies, shows, err
		}
		start, end, baseStart, baseEnd := from.UnixNano(), to.UnixNano(), utc.UnixNano(), utcEnd.UnixNano()
		err = s.db.QueryRowContext(ctx, completedLocalYearQuery,
			userID, min(start, baseStart), max(start, baseStart),
			userID, min(end, baseEnd), max(end, baseEnd),
			userID, start, end, userID, baseStart, baseEnd,
			userID, year, userID, year).Scan(&movies, &shows)
		return movies, shows, err
	}
	err = s.db.QueryRowContext(ctx, completedCountsQuery, userID, from.UnixNano(), to.UnixNano()).Scan(&movies, &shows)
	return movies, shows, err
}
