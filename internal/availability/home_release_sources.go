package availability

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

const homeReleaseSourcesBackfill = "availability_home_release_sources_backfill"

// homeReleaseSourceRows is the most observations one backfill chunk reads.
const homeReleaseSourceRows = 500

func init() {
	const component = "availability_home_release_sources"
	store.RegisterAfter(component, "availability", "catalog_home_release_sources")
	// Reading every observation is proportional to the library, so it runs
	// after the server listens, in chunks. A movie not reached yet is judged
	// as v0.4.1 judged it, without its observed home release.
	store.Register(component, 1, store.BackfillPending(homeReleaseSourcesBackfill))
	store.RegisterBackfill(homeReleaseSourcesBackfill, component, 1,
		homeReleaseSourcesChunk(store.SQLite), homeReleaseSourcesChunk(store.Postgres))
}

// Older observations already hold their original names, even if they were
// never checked. One that names a home release can say that its movie is out, but not
// by its name alone: a filmed screen is often called WEB. The copies of a movie that
// isn't out by its dates are made due once for the review, which judges them together
// and marks the movie when one is real.
func homeReleaseSourcesChunk(d store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		var last struct {
			ID     string `json:"id"`
			Key    int64  `json:"key"`
			Source string `json:"source"`
		}
		where := ""
		var args []any
		if cursor != "" {
			if err := json.Unmarshal([]byte(cursor), &last); err != nil {
				return "", false, err
			}
			where = "WHERE (id,rating_key,source_id)>(?,?,?) "
			args = []any{last.ID, last.Key, last.Source}
		}
		limit := store.ChunkRows(ctx, homeReleaseSourceRows)
		rows, err := tx.QueryContext(ctx, `SELECT rating_key,id,source_id,name FROM availability_releases `+where+
			`ORDER BY id,rating_key,source_id LIMIT ?`, append(args, limit)...)
		if err != nil {
			return "", false, err
		}
		var keys []int64
		count := 0
		for rows.Next() {
			var name string
			if err := rows.Scan(&last.Key, &last.ID, &last.Source, &name); err != nil {
				rows.Close()
				return "", false, err
			}
			key := core.RatingKey(last.Key)
			if key.Kind() == core.KindMovie && releasepolicy.IsHomeVideoSource(releaseparse.Parse(name).Source) {
				keys = append(keys, last.Key)
			}
			count++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", false, err
		}
		if len(keys) > 0 {
			slices.Sort(keys)
			keys = slices.Compact(keys)
			args := make([]any, len(keys))
			for i, key := range keys {
				args[i] = key
			}
			if _, err := tx.ExecContext(ctx, judgeCopiesSQL(d, len(keys)), args...); err != nil {
				return "", false, err
			}
		}
		if count < limit {
			return "", true, nil
		}
		next, err := json.Marshal(last)
		return string(next), false, err
	}
}

// judgeCopiesSQL makes the saved copies of those of n movies due that aren't out by
// their dates. The movies are named inside, too, and SQLite is told the index: every
// step would otherwise read all movies of the catalogue or all its copies.
func judgeCopiesSQL(d store.Dialect, n int) string {
	index := ""
	if d == store.SQLite {
		index = "INDEXED BY availability_title "
	}
	return `UPDATE availability_releases ` + index + `SET next_check=0 WHERE next_check>0 AND state IN ('observed','policy') AND rating_key IN (
 SELECT t.key FROM catalog_titles t LEFT JOIN catalog_home_release h ON h.key=t.key AND h.checked=1
 WHERE t.key IN (` + strings.TrimSuffix(strings.Repeat("?,", n), ",") + `) AND ` + movieNotOutSQL("("+store.ClockMillisSQL(d)+")/1000") + `)`
}

// markedMoviesSQL is the marked movies that aren't out by their dates, behind a key. The
// marks come first whatever the statistics say: there are few of them.
func markedMoviesSQL(now int64) string {
	return `SELECT t.key FROM catalog_home_release_sources marked CROSS JOIN catalog_titles t LEFT JOIN catalog_home_release h ON h.key=t.key AND h.checked=1
 WHERE marked.key>? AND t.key=marked.key AND ` + movieNotOutSQL(strconv.FormatInt(now, 10)) + ` ORDER BY marked.key LIMIT ?`
}

// movieNotOutSQL is a movie t with the dates h that neither a home date nor its age
// shows, as catalog.MovieHomeReleaseAdmitted. Only then it matters what a copy says.
func movieNotOutSQL(now string) string {
	age := strconv.FormatInt(int64(catalog.HomeReleaseAge/time.Second), 10)
	return `t.type='movie' AND t.manual_type='' AND CASE WHEN COALESCE(h.earliest_ts,0)<>0 THEN h.earliest_ts>` + now + ` ELSE t.released_ts>` + now + `-` + age + ` END`
}

const (
	// markRulePass names the pass over the marks of earlier versions, markRule its number.
	markRulePass = "availability_rule:home_sources"
	markRule     = 1
	markBatch    = 200
	// markAsks bounds the questions of one cycle to the metadata provider.
	markAsks = 20 * time.Second
)

// judgeMarksAgain judges once the marks that an earlier version set: some of them by
// the name of a copy alone. A mark goes when every saved copy of the movie was recorded
// in a cinema or posted in its first weeks there, as open films are judged, and nobody
// has played it. The dates of a movie are asked for if they haven't been read; without
// an answer it is judged an hour later.
func (s *Service) judgeMarksAgain(ctx context.Context) error {
	now := s.now()
	if s.marks.judged || !s.hasCatalogTitles || now.Before(s.marks.next) {
		return nil
	}
	if s.marks.cursor == 0 {
		if done, err := s.rulePassDone(ctx, markRulePass, markRule); err != nil || done {
			s.marks.judged = done
			return err
		}
	}
	rows, err := s.db.QueryContext(ctx, markedMoviesSQL(now.Unix()), s.marks.cursor, markBatch)
	if err != nil {
		return err
	}
	keys, err := scanKeys(rows)
	if err != nil {
		return err
	}
	if len(keys) > 0 {
		return s.judgeMarks(ctx, keys, now)
	}
	if s.marks.unread {
		s.marks = markReview{next: now.Add(time.Hour)}
		return nil
	}
	done, err := s.stepRulePass(ctx, markRulePass, markRule, func(context.Context, *sql.Tx, string) (string, bool, error) { return "", true, nil })
	s.marks.judged = done
	return err
}

type markReview struct {
	cursor         int64
	next           time.Time
	unread, judged bool
}

func (s *Service) judgeMarks(ctx context.Context, keys []core.RatingKey, now time.Time) error {
	titles, err := s.gateSeedTitles(ctx, keys, now)
	if err != nil {
		return err
	}
	online, stop := context.WithTimeout(ctx, markAsks)
	defer stop()
	var wrong []core.RatingKey
	last := s.marks.cursor
	for _, key := range keys {
		t := titles[key]
		if t == nil {
			last = int64(key)
			continue
		}
		copies, err := s.savedFilmCopies(ctx, key)
		if err != nil {
			return err
		}
		if len(copies) > 0 && !t.HomeReleaseChecked {
			if online.Err() != nil && last != s.marks.cursor {
				break // the next cycle goes on here
			}
			dated, err := s.readReleaseDates(online, t)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil || !dated.HomeReleaseChecked {
				s.marks.unread = true
				copies = nil
			}
			t = dated
		}
		last = int64(key)
		if len(copies) > 0 && !catalog.MovieHomeReleaseAdmitted(t, t.HomeReleased, now, 0) && !slices.ContainsFunc(copies, func(c savedFilmCopy) bool {
			return !releasepolicy.DefaultFilmRule.SpeaksAgainstShown(t, c.release, now)
		}) {
			wrong = append(wrong, key)
		}
	}
	if err := s.dropMarks(ctx, wrong); err != nil {
		return err
	}
	s.marks.cursor = last
	return nil
}

func (s *Service) dropMarks(ctx context.Context, wrong []core.RatingKey) error {
	if len(wrong) == 0 {
		return nil
	}
	played, err := s.playedFilms(ctx, wrong)
	if err != nil {
		return err
	}
	if wrong = slices.DeleteFunc(wrong, func(key core.RatingKey) bool { return played[key] }); len(wrong) == 0 {
		return nil
	}
	if err := store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
		source, encoded := s.discoveryKeys(wrong)
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_home_release_sources WHERE key IN (`+source+`)`, encoded); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE catalog_section_hub_revision SET generation=generation+1,visibility=visibility+1 WHERE media='movie'`)
		return err
	}); err != nil {
		return err
	}
	s.gateChanged()
	return nil
}

type homeReleaseWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertHomeReleaseSources(ctx context.Context, db homeReleaseWriter, keys []core.RatingKey) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(keys))
	for _, key := range keys {
		args = append(args, key)
	}
	values := strings.TrimSuffix(strings.Repeat("(?),", len(keys)), ",")
	res, err := db.ExecContext(ctx, "INSERT INTO catalog_home_release_sources(key) VALUES "+values+" ON CONFLICT(key) DO NOTHING", args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Service) acceptObservedHomeReleases(ctx context.Context, keys []core.RatingKey, accepted map[core.RatingKey]bool) {
	if len(keys) == 0 {
		return
	}
	source, encoded := s.discoveryKeys(keys)
	rows, err := s.db.QueryContext(ctx, "SELECT key FROM catalog_home_release_sources WHERE key IN ("+source+")", encoded)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if rows.Scan(&key) == nil {
			accepted[key] = true
		}
	}
}
