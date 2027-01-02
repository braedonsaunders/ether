package personalize

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// featuresKept is how long the ranker's features of what a Home showed count
// (RankerOptions.Retention).
const featuresKept = 60 * 24 * time.Hour

// rankSample is a title that a Home showed with the ranker's features, and what came of it.
type rankSample struct {
	viewer, window      int64
	observation         int
	at                  int64
	surface, app        string
	session, hub, kind  string
	row                 int
	item                homeRankItem
	label               int
	play, playStartedAt int64
}

// serve is the number of the sample's page beside those of personalize_serves.
func (r *rankSample) serve() int64 { return -r.window }

type rankLabel struct {
	label               int
	play, playStartedAt int64
}

type rankLabelKey struct{ window, observation, item int64 }

// homeRankRow is a row of a Home with its features.
type homeRankRow struct {
	At                               int64
	App, Session, Hub, Kind, Surface string
	Position                         int
	Features                         []homeRankItem
}

// homeRankLabels are what plays have made of the titles a viewer was shown.
func homeRankLabels(ctx context.Context, q homeReader, viewer, after int64) (map[rankLabelKey]rankLabel, error) {
	rows, err := q.QueryContext(ctx, `SELECT window_id,observation,item_pos,label,play_id,play_started_at
		FROM personalize_home_rank_labels WHERE user_id=? AND window_id>=?`, viewer, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[rankLabelKey]rankLabel{}
	for rows.Next() {
		var key rankLabelKey
		var label rankLabel
		if err := rows.Scan(&key.window, &key.observation, &key.item, &label.label, &label.play, &label.playStartedAt); err != nil {
			return nil, err
		}
		out[key] = label
	}
	return out, rows.Err()
}

// rankSamplesOf calls visit with the titles of one Home whose features still count. One that
// no play has labelled is negative once its time has passed, and pending before.
func rankSamplesOf(now time.Time, labels map[rankLabelKey]rankLabel, viewer, window int64, rows []homeRankRow, visit func(*rankSample) error) error {
	at := now.Truncate(time.Second)
	for i := range rows {
		r := &rows[i]
		for _, item := range r.Features {
			if item.Expires < ms(at) {
				continue
			}
			sample := rankSample{viewer: viewer, window: window, observation: i, at: r.At, surface: r.Surface, app: r.App, session: r.Session,
				hub: r.Hub, kind: r.Kind, row: r.Position, item: item, label: labelPending}
			if label, ok := labels[rankLabelKey{window, int64(i), int64(item.Position)}]; ok {
				sample.label, sample.play, sample.playStartedAt = label.label, label.play, label.playStartedAt
			} else if r.At < ms(at.Add(-attributionWindow)) {
				sample.label = labelNegative
			}
			if err := visit(&sample); err != nil {
				return err
			}
		}
	}
	return nil
}

// eachRankSample calls visit with every title that Homes since the time showed with features
// that still count, viewer by viewer and the oldest Home first. The sample is visit's only
// until it returns.
func eachRankSample(ctx context.Context, db *sql.DB, since time.Time, visit func(*rankSample) error) error {
	now := time.Now()
	if kept := now.Add(-featuresKept - 24*time.Hour); since.Before(kept) {
		since = kept
	}
	after := homeWindowsSince(since)
	var labels map[rankLabelKey]rankLabel
	of := everyViewer
	return eachHome(ctx, db, everyViewer, after, func(viewer, window int64, rows []homeRankRow) error {
		if viewer != of {
			var err error
			if labels, err = homeRankLabels(ctx, store.WorkDB(ctx, db), viewer, after); err != nil {
				return err
			}
			of = viewer
		}
		return rankSamplesOf(now, labels, viewer, window, rows, visit)
	})
}

// rankPlays reads the plays of ids.
func rankPlays(ctx context.Context, db *sql.DB, ids []int64) (map[int64]playRecord, error) {
	slices.Sort(ids)
	out := make(map[int64]playRecord, len(ids))
	for part := range slices.Chunk(slices.Compact(ids), 500) {
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := db.QueryContext(ctx, `SELECT id,completed,abandoned,max_fraction FROM personalize_plays WHERE id IN (`+placeholders(len(part))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var completed, abandoned int
			var p playRecord
			if err := rows.Scan(&id, &completed, &abandoned, &p.maxFraction); err != nil {
				rows.Close()
				return nil, err
			}
			p.id, p.completed, p.abandoned = id, completed != 0, abandoned != 0
			out[id] = p
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// featuredHome is a Home with features that still count.
type featuredHome struct {
	viewer, window, items, oldest int64
}

// featuredHomes lists them, the oldest first.
func featuredHomes(ctx context.Context, db *sql.DB) ([]featuredHome, error) {
	type row struct {
		At       int64
		Features []struct{ Expires int64 }
	}
	now := time.Now().Truncate(time.Second)
	var homes []featuredHome
	err := eachHome(ctx, db, everyViewer, homeWindowsSince(now.Add(-featuresKept-24*time.Hour)), func(viewer, window int64, rows []row) error {
		home := featuredHome{viewer: viewer, window: window}
		for _, r := range rows {
			for _, f := range r.Features {
				if f.Expires < ms(now) {
					continue
				}
				if home.items == 0 || r.At < home.oldest {
					home.oldest = r.At
				}
				home.items++
			}
		}
		if home.items > 0 {
			homes = append(homes, home)
		}
		return nil
	})
	slices.SortFunc(homes, func(a, b featuredHome) int {
		return cmp.Or(cmp.Compare(a.oldest, b.oldest), cmp.Compare(a.viewer, b.viewer), cmp.Compare(a.window, b.window))
	})
	return homes, err
}

// withoutFeatures is the text of a Home without them.
func withoutFeatures(payload string) (string, error) {
	var observations []homeObservation
	if err := json.Unmarshal([]byte(payload), &observations); err != nil {
		return "", err
	}
	for i := range observations {
		observations[i].Features = nil
	}
	text, err := json.Marshal(observations)
	return string(text), err
}
