package personalize

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Tables (all times are unix milliseconds; day is YYYYMMDD in server local
// time):
//
//	personalize_row_impressions   one row per user, day and hub: how often
//	                              the row was served that day and where.
//	personalize_item_impressions  one row per user, day, item and hub.
//	personalize_plays             plays observed from watch-state events,
//	                              attributed to the row they came from.
//	personalize_overrides         owner corrections to a viewer's taste.
//	personalize_home_layout       the owner's Home layout document
//	                              (homelayout.go).
//
// Impressions are compacted on write: repeated serves of the same row on
// the same day bump a counter instead of adding rows, so a client that
// polls /hubs every minute costs nothing extra. Retention removes item
// impressions and entry-level attribution evidence after Options.Retention
// (60 days), and row impressions, their reporting counters, and plays after
// 400 days.
func init() {
	store.Register("personalize", 1, `
CREATE TABLE personalize_row_impressions (
  user_id INTEGER NOT NULL,
  day INTEGER NOT NULL,
  hub_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  serves INTEGER NOT NULL DEFAULT 0,
  best_position INTEGER NOT NULL DEFAULT 0,
  first_at INTEGER NOT NULL,
  last_at INTEGER NOT NULL,
  device TEXT NOT NULL DEFAULT '',
  daypart TEXT NOT NULL DEFAULT '',
  weekend INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, day, hub_id)
);
CREATE INDEX personalize_row_impr_day ON personalize_row_impressions(day);
CREATE TABLE personalize_item_impressions (
  user_id INTEGER NOT NULL,
  day INTEGER NOT NULL,
  item_key INTEGER NOT NULL,
  hub_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  shows INTEGER NOT NULL DEFAULT 0,
  best_rank INTEGER NOT NULL DEFAULT 0,
  first_at INTEGER NOT NULL,
  last_at INTEGER NOT NULL,
  PRIMARY KEY (user_id, day, item_key, hub_id)
);
CREATE INDEX personalize_item_impr_lookup ON personalize_item_impressions(user_id, item_key, last_at);
CREATE INDEX personalize_item_impr_day ON personalize_item_impressions(day);
CREATE TABLE personalize_plays (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  item_key INTEGER NOT NULL,
  taste_key INTEGER NOT NULL,
  hub_id TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT '',
  started_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  start_fraction REAL NOT NULL DEFAULT 0,
  max_fraction REAL NOT NULL DEFAULT 0,
  completed INTEGER NOT NULL DEFAULT 0,
  abandoned INTEGER NOT NULL DEFAULT 0,
  device TEXT NOT NULL DEFAULT '',
  daypart TEXT NOT NULL DEFAULT '',
  weekend INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX personalize_plays_user ON personalize_plays(user_id, started_at);
CREATE INDEX personalize_plays_started ON personalize_plays(started_at);
CREATE TABLE personalize_overrides (
  user_id INTEGER NOT NULL,
  kind TEXT NOT NULL,
  value TEXT NOT NULL,
  weight REAL NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (user_id, kind, value)
);`)
}

type sqlStore struct {
	db  *sql.DB
	loc *time.Location
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

// dayOf is t's local calendar day as YYYYMMDD.
func dayOf(t time.Time, loc *time.Location) int {
	t = t.In(loc)
	return t.Year()*10000 + int(t.Month())*100 + t.Day()
}

// dayTime is the local midnight starting day d.
func dayTime(d int, loc *time.Location) time.Time {
	return time.Date(d/10000, time.Month(d/100%100), d%100, 0, 0, 0, 0, loc)
}

func shiftCalendarDay(day, delta int) int {
	return dayOf(dayTime(day, time.UTC).AddDate(0, 0, delta), time.UTC)
}

// calendarDayStart finds the first instant of a civil date, or the next
// representable date if the entire day was skipped.
func calendarDayStart(day int, loc *time.Location) time.Time {
	date := dayTime(day, time.UTC)
	for t := date.Add(-48 * time.Hour).In(loc); ; {
		_, offset := t.Zone()
		candidate := date.Add(-time.Duration(offset) * time.Second)
		if candidate.Before(t) {
			candidate = t
		}
		_, next := t.ZoneBounds()
		if next.IsZero() || candidate.Before(next) {
			return candidate
		}
		t = next
	}
}

// ---- impressions -----------------------------------------------------------

type rowAgg struct {
	userID       int64
	day          int
	hubID, kind  string
	title        string
	serves       int
	bestPosition int
	first, last  int64
	hc           core.HubContext
}

type itemAgg struct {
	userID      int64
	day         int
	key         core.RatingKey
	hubID, kind string
	shows       int
	bestRank    int
	first, last int64
}

// writeImpressions upserts pre-aggregated impressions in one transaction.
func (s *sqlStore) writeImpressions(ctx context.Context, rows []rowAgg, items []itemAgg, batch []impression) error {
	tx, finish, err := store.BeginJoinedTx(ctx, s.db)
	if err != nil {
		return err
	}
	defer finish()
	if err := s.writeRecommendationImpressions(ctx, tx, batch); err != nil {
		return err
	}
	if len(rows) == 0 && len(items) == 0 {
		return tx.Commit()
	}
	for batch := range store.Chunks(rows, 80) {
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?,?,?,?),", len(batch)), ",")
		args := make([]any, 0, len(batch)*12)
		for _, r := range batch {
			args = append(args, r.userID, r.day, r.hubID, r.kind, r.title, r.serves, r.bestPosition,
				r.first, r.last, r.hc.Device, r.hc.Daypart, store.BoolInt(r.hc.Weekend))
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO personalize_row_impressions
		(user_id, day, hub_id, kind, title, serves, best_position, first_at, last_at, device, daypart, weekend)
		VALUES `+values+`
		ON CONFLICT(user_id, day, hub_id) DO UPDATE SET
		  serves = personalize_row_impressions.serves + excluded.serves,
		  best_position = CASE WHEN excluded.best_position < personalize_row_impressions.best_position
		    THEN excluded.best_position ELSE personalize_row_impressions.best_position END,
		  first_at = CASE WHEN excluded.first_at < personalize_row_impressions.first_at
		    THEN excluded.first_at ELSE personalize_row_impressions.first_at END,
		  last_at = CASE WHEN excluded.last_at > personalize_row_impressions.last_at
		    THEN excluded.last_at ELSE personalize_row_impressions.last_at END,
		  kind = excluded.kind, title = excluded.title,
		  device = excluded.device, daypart = excluded.daypart, weekend = excluded.weekend`, args...); err != nil {
			return err
		}
	}
	for batch := range store.Chunks(items, 100) {
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?),", len(batch)), ",")
		args := make([]any, 0, len(batch)*9)
		for _, it := range batch {
			args = append(args, it.userID, it.day, int64(it.key), it.hubID, it.kind, it.shows, it.bestRank, it.first, it.last)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO personalize_item_impressions
		(user_id, day, item_key, hub_id, kind, shows, best_rank, first_at, last_at)
		VALUES `+values+`
		ON CONFLICT(user_id, day, item_key, hub_id) DO UPDATE SET
		  shows = personalize_item_impressions.shows + excluded.shows,
		  best_rank = CASE WHEN excluded.best_rank < personalize_item_impressions.best_rank
		    THEN excluded.best_rank ELSE personalize_item_impressions.best_rank END,
		  first_at = CASE WHEN excluded.first_at < personalize_item_impressions.first_at
		    THEN excluded.first_at ELSE personalize_item_impressions.first_at END,
		  last_at = CASE WHEN excluded.last_at > personalize_item_impressions.last_at
		    THEN excluded.last_at ELSE personalize_item_impressions.last_at END`, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func placeholders(n int) string {
	return store.Placeholders(n)
}

// shownDays returns, per item key, the number of distinct days the item was
// shown to the user since `since` in rows other than Continue Watching and
// Up Next (those list titles the viewer is already watching).
func (s *sqlStore) shownDays(ctx context.Context, userID int64, since time.Time) (map[core.RatingKey]int, error) {
	type shown struct {
		key core.RatingKey
		day int
	}
	seen := map[shown]struct{}{}
	from := ms(since)
	err := s.eachDay(ctx, s.dayBefore(since), `SELECT MIN(day) FROM personalize_item_impressions WHERE user_id=? AND day>?`, []any{userID}, func(db *sql.DB, day int) error {
		rows, err := db.QueryContext(ctx, `SELECT item_key FROM personalize_item_impressions
			WHERE user_id=? AND day=? AND last_at>=? AND kind NOT IN (?,?)`, userID, day, from, KindContinue, KindUpNext)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			it := shown{day: day}
			if err := rows.Scan(&it.key); err != nil {
				return err
			}
			seen[it] = struct{}{}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	type row struct {
		Day  int
		At   int64
		Kind string
		Keys []core.RatingKey
	}
	err = eachHome(ctx, s.db, userID, homeWindowsSince(since), func(_, _ int64, rows []row) error {
		for _, r := range rows {
			if r.At < from || r.Kind == KindContinue || r.Kind == KindUpNext {
				continue
			}
			for _, key := range r.Keys {
				if key != 0 {
					seen[shown{key, r.Day}] = struct{}{}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[core.RatingKey]int{}
	for it := range seen {
		out[it.key]++
	}
	return out, nil
}

// dayBefore is a day before every one that something shown at t or later can have, also
// if the server's time zone was another one then.
func (s *sqlStore) dayBefore(t time.Time) int {
	return shiftCalendarDay(dayOf(t, s.loc), -2)
}

// lastSeen returns each user's latest impression time.
func (s *sqlStore) lastSeen(ctx context.Context) (map[int64]time.Time, error) {
	db := store.WorkDB(ctx, s.db)
	rows, err := db.QueryContext(ctx, `SELECT user_id, MAX(last_at) FROM personalize_row_impressions GROUP BY user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]time.Time{}
	for rows.Next() {
		var id, at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = fromMS(at)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// The last Home of a viewer is among the few last ones recorded: it was shown before
	// that, and never long before.
	for viewer := everyViewer; ; {
		next, err := nextHomeViewer(ctx, s.db, viewer)
		if err != nil || next == viewer {
			return out, err
		}
		viewer = next
		var at int64
		if err := db.QueryRowContext(ctx, `SELECT observed_at FROM personalize_home_impressions WHERE user_id=? ORDER BY window_id DESC LIMIT 1`, viewer).Scan(&at); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue // Taken away since.
			}
			return nil, err
		}
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(observed_at),0) FROM personalize_home_impressions WHERE user_id=? AND window_id>=?`,
			viewer, homeWindowsSince(fromMS(at))).Scan(&at); err != nil {
			return nil, err
		}
		if last := fromMS(at); last.After(out[viewer]) {
			out[viewer] = last
		}
	}
}

// kindShows counts days each kind was shown per (user, kind) since
// `since`: several rows of one kind on a day (three Because-you-watched
// rows), or the kind on Home and in a section, are one day of exposure,
// matching how plays count (one success per row kind and day).
func (s *sqlStore) kindShows(ctx context.Context, since time.Time) (map[int64]map[string]float64, error) {
	kinds, _, err := s.shows(ctx, since)
	return kinds, err
}

// surfaceShows counts days each kind was shown per (user, surface, kind)
// since `since`, keyed surfaceKey(surface, kind). The surface is the hub
// id's screen prefix ("movie.", "tv."; anything else is Home).
func (s *sqlStore) surfaceShows(ctx context.Context, since time.Time) (map[int64]map[string]float64, error) {
	_, surfaces, err := s.shows(ctx, since)
	return surfaces, err
}

// shows is kindShows and surfaceShows from one reading.
func (s *sqlStore) shows(ctx context.Context, since time.Time) (kinds, surfaces map[int64]map[string]float64, err error) {
	type shown struct {
		user          int64
		surface, kind string
		day           int
	}
	seen := map[shown]struct{}{}
	kinds, surfaces = map[int64]map[string]float64{}, map[int64]map[string]float64{}
	count := func(to map[int64]map[string]float64, key string, it shown) {
		if _, counted := seen[it]; counted {
			return
		}
		seen[it] = struct{}{}
		if to[it.user] == nil {
			to[it.user] = map[string]float64{}
		}
		to[it.user][key]++
	}
	add := func(user int64, day int, hub, kind string) {
		surface := surfHome
		switch {
		case strings.HasPrefix(hub, "movie."):
			surface = surfMovies
		case strings.HasPrefix(hub, "tv."):
			surface = surfShows
		}
		count(kinds, kind, shown{user, "", kind, day})
		count(surfaces, surfaceKey(surface, kind), shown{user, surface, kind, day})
	}
	from := ms(since)
	err = s.eachDay(ctx, s.dayBefore(since), `SELECT MIN(day) FROM personalize_row_impressions WHERE day>?`, nil, func(db *sql.DB, day int) error {
		rows, err := db.QueryContext(ctx, `SELECT user_id,hub_id,kind FROM personalize_row_impressions WHERE day=? AND last_at>=?`, day, from)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var user int64
			var hub, kind string
			if err := rows.Scan(&user, &hub, &kind); err != nil {
				return err
			}
			add(user, day, hub, kind)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	type row struct {
		Day       int
		At        int64
		Hub, Kind string
	}
	err = eachHome(ctx, s.db, everyViewer, homeWindowsSince(since), func(viewer, _ int64, rows []row) error {
		for _, r := range rows {
			if r.At >= from {
				add(viewer, r.Day, r.Hub, r.Kind)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return kinds, surfaces, nil
}

// ---- plays -----------------------------------------------------------------

type playRecord struct {
	id             int64
	userID         int64
	key, tasteKey  core.RatingKey
	hubID, kind    string
	started        time.Time
	updated        time.Time
	duration       time.Duration
	startFraction  float64
	maxFraction    float64
	completed      bool
	abandoned      bool
	device         string
	daypart        string
	weekend        bool
	recommendation recommendationMatch
	exposure       recommendationMatch
	app            core.Protocol
}

// watched is how much of the title this play covered.
func (p playRecord) watched() time.Duration {
	f := p.maxFraction - p.startFraction
	if p.completed && f < 0.5 {
		// Resumed near the end and finished: count what remained.
		f = 1 - p.startFraction
	}
	if f < 0 {
		f = 0
	}
	return time.Duration(math.Round(float64(p.duration) * f))
}

// sessions merges plays of the same title by the same viewer on the same
// local day (a film paused overnight, resumed after a break) into one,
// keeping the first attribution and the best outcome.
func sessions(plays []playRecord, loc *time.Location) []playRecord {
	type k struct {
		user int64
		key  core.RatingKey
		day  int
	}
	idx := map[k]int{}
	out := make([]playRecord, 0, len(plays))
	for _, p := range plays {
		key := k{p.userID, p.key, dayOf(p.started, loc)}
		i, ok := idx[key]
		if !ok {
			idx[key] = len(out)
			out = append(out, p)
			continue
		}
		m := &out[i]
		if m.kind == "" {
			m.hubID, m.kind = p.hubID, p.kind
		}
		m.completed = m.completed || p.completed
		m.maxFraction = math.Max(m.maxFraction, p.maxFraction)
		m.abandoned = m.abandoned && p.abandoned && !m.completed
		if p.updated.After(m.updated) {
			m.updated = p.updated
		}
	}
	return out
}

// reward is the bandit reward of a play: an abandoned start is barely a
// success, a finished title is a full one.
func (p playRecord) reward() float64 {
	switch {
	case p.abandoned:
		return 0.1
	case p.completed:
		return 1
	case p.maxFraction >= 0.5:
		return 0.85
	}
	return 0.6
}

func (s *sqlStore) insertPlay(ctx context.Context, p *playRecord, keys []core.RatingKey, app core.Protocol) error {
	p.app = app
	// Looked up before the writer's turn: on a slow disk this reads for a second
	// or more, and nobody could save anything meanwhile.
	if len(keys) > 0 {
		match, err := s.matchRecommendation(ctx, store.WorkDB(ctx, s.db), *p, keys, app, 0, false)
		if err != nil {
			return err
		}
		p.exposure = match
		p.hubID, p.kind = match.hub, match.kind
		if match.cohortKind != "" {
			p.kind = match.cohortKind
		}
	}
	tx, err := store.WorkDB(ctx, s.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `INSERT INTO personalize_plays
		(user_id, item_key, taste_key, hub_id, kind, started_at, updated_at, duration_ms, start_fraction, max_fraction, completed, abandoned, device, daypart, weekend)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
		p.userID, int64(p.key), int64(p.tasteKey), p.hubID, p.kind, ms(p.started), ms(p.updated), p.duration.Milliseconds(),
		p.startFraction, p.maxFraction, store.BoolInt(p.completed), store.BoolInt(p.abandoned), p.device, p.daypart, store.BoolInt(p.weekend)).Scan(&p.id)
	if err != nil {
		return err
	}
	if len(keys) > 0 {
		if err := s.recordRecommendationStart(ctx, tx, p, p.exposure); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqlStore) updatePlay(ctx context.Context, p *playRecord) error {
	tx, err := store.WorkDB(ctx, s.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `UPDATE personalize_plays SET updated_at = ?, duration_ms = ?, max_fraction = ?,
		completed = ?, abandoned = ? WHERE id = ?`,
		ms(p.updated), p.duration.Milliseconds(), p.maxFraction, store.BoolInt(p.completed), store.BoolInt(p.abandoned), p.id)
	if err != nil {
		return err
	}
	if err := updateRecommendationPlay(ctx, tx, p); err != nil {
		return err
	}
	return tx.Commit()
}

// plays lists plays started at or after since, oldest first. userID 0
// means every user.
func (s *sqlStore) plays(ctx context.Context, userID int64, since time.Time) ([]playRecord, error) {
	q := `SELECT id, user_id, item_key, taste_key, hub_id, kind, started_at, updated_at, duration_ms, start_fraction,
		max_fraction, completed, abandoned, device, daypart, weekend FROM personalize_plays WHERE started_at >= ?`
	args := []any{ms(since)}
	if userID != 0 {
		q += ` AND user_id = ?`
		args = append(args, userID)
	}
	q += ` ORDER BY started_at, id`
	rows, err := store.WorkDB(ctx, s.db).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []playRecord
	for rows.Next() {
		var p playRecord
		var key, tk, started, updated, dur int64
		var completed, abandoned, weekend int
		if err := rows.Scan(&p.id, &p.userID, &key, &tk, &p.hubID, &p.kind, &started, &updated, &dur, &p.startFraction,
			&p.maxFraction, &completed, &abandoned, &p.device, &p.daypart, &weekend); err != nil {
			return nil, err
		}
		p.key, p.tasteKey = core.RatingKey(key), core.RatingKey(tk)
		p.started, p.updated = fromMS(started), fromMS(updated)
		p.duration = time.Duration(dur) * time.Millisecond
		p.completed, p.abandoned, p.weekend = completed != 0, abandoned != 0, weekend != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---- overrides ---------------------------------------------------------------

const preferredLanguageKind = "preferred-language"

func (s *sqlStore) overrides(ctx context.Context, userID int64) ([]core.TasteOverride, error) {
	rows, err := store.WorkDB(ctx, s.db).QueryContext(ctx, `SELECT kind, value, weight FROM personalize_overrides WHERE user_id = ?
		ORDER BY kind, value`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.TasteOverride{}
	for rows.Next() {
		var o core.TasteOverride
		if err := rows.Scan(&o.Kind, &o.Value, &o.Weight); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// replaceOverrides updates one class of preferences without touching the other.
func (s *sqlStore) replaceOverrides(ctx context.Context, userID int64, os []core.TasteOverride, now time.Time, languages bool) error {
	tx, err := store.WorkDB(ctx, s.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	query := `DELETE FROM personalize_overrides WHERE user_id = ? AND kind <> ?`
	if languages {
		if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "recommendation-languages:"+strconv.FormatInt(userID, 10)); err != nil {
			return err
		}
		query = `DELETE FROM personalize_overrides WHERE user_id = ? AND kind = ?`
	}
	if _, err := tx.ExecContext(ctx, query, userID, preferredLanguageKind); err != nil {
		return err
	}
	for _, o := range os {
		if _, err := tx.ExecContext(ctx, `INSERT INTO personalize_overrides (user_id, kind, value, weight, updated_at)
			VALUES (?,?,?,?,?) ON CONFLICT(user_id, kind, value) DO UPDATE SET weight = excluded.weight, updated_at = excluded.updated_at`,
			userID, o.Kind, o.Value, o.Weight, ms(now)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- retention -------------------------------------------------------------------

// purge applies retention: item impressions older than itemDays days, row
// impressions and plays older than 400 days, and what Home showed (pruneHomes).
// It returns the rows removed.
func (s *sqlStore) purge(ctx context.Context, now time.Time, itemRetention time.Duration) (int64, error) {
	total, err := pruneHomes(ctx, store.WorkDB(ctx, s.db), now)
	if err != nil {
		return total, err
	}
	cutItems := dayOf(now.Add(-itemRetention), s.loc)
	cutRows := dayOf(now.AddDate(0, 0, -400), s.loc)
	for _, st := range []struct {
		q   string
		arg any
	}{
		{`DELETE FROM personalize_item_impressions WHERE day < ?`, cutItems},
		{`DELETE FROM personalize_row_impressions WHERE day < ?`, cutRows},
		{`DELETE FROM personalize_recommendation_days WHERE day < ?`, cutRows},
		{`DELETE FROM personalize_recommendation_entries WHERE day < ?`, cutItems},
		{`DELETE FROM personalize_recommendation_observations WHERE observed_at < ?`, ms(now.Add(-min(itemRetention, 2*attributionWindow)))},
		{`DELETE FROM personalize_recommendation_titles WHERE day < ?`, cutRows},
		{`DELETE FROM personalize_recommendation_starts WHERE day < ?`, cutRows},
		{`DELETE FROM personalize_recommendation_deliveries WHERE day < ?`, cutRows},
		{`DELETE FROM personalize_plays WHERE started_at < ?`, ms(now.AddDate(0, 0, -400))},
	} {
		res, err := store.WorkDB(ctx, s.db).ExecContext(ctx, st.q, st.arg)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}
