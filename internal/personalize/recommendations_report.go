package personalize

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const recommendationMinSample = 20

// Wilson's 95% score interval pulls the ranking toward zero while evidence
// is scarce. The lower bound supplies the conservative ordering.
func recommendationInterval(plays, impressions int) (float64, float64) {
	const z = 1.959963984540
	n := float64(impressions)
	p := float64(plays) / n
	denom := 1 + z*z/n
	center := (p + z*z/(2*n)) / denom
	margin := (z / denom) * math.Sqrt((p*(1-p)+z*z/(4*n))/n)
	low, high := center-margin, center+margin
	if plays == 0 {
		low = 0
	}
	if plays == impressions {
		high = 1
	}
	return low, high
}

func (e *Engine) recommendationWindow(days int) (int, int) {
	today := dayOf(e.now(), e.loc)
	return shiftCalendarDay(today, 1-days), today
}

func (e *Engine) RowInsights(ctx context.Context, days int) ([]core.RowInsight, error) {
	from, to := e.recommendationWindow(recommendationDays(days))
	report, err := e.store.recommendationRows(askedFor(ctx), from, to, 0)
	if err != nil {
		return nil, err
	}
	out := make([]core.RowInsight, 0, len(report.Rows))
	for _, row := range report.Rows {
		if row.Kind == "other" {
			continue // Unclassified impressions do not describe a specific row.
		}
		out = append(out, core.RowInsight{HubID: row.Kind, Title: row.Title, Impressions7d: row.Impressions,
			Plays7d: row.Plays, PlayRate: float64(row.Plays) / float64(row.Impressions), LowSample: row.LowSample})
	}
	return out, nil
}

func recommendationDays(days int) int {
	switch days {
	case 7, 30, 90:
		return days
	default:
		return 30
	}
}

func recommendationLabel(kind, first, last string) string {
	info := infoFor(kind)
	if first != "" && !strings.Contains(first, "<") &&
		(first == last || strings.HasPrefix(kind, KindCollectionPrefix)) {
		return first
	}
	switch kind {
	case KindShowcase:
		return "Acclaimed by Genre"
	case KindEra:
		return "Best by Decade"
	case KindWorld:
		return "World Cinema for You"
	case KindTopGenre:
		return "Top-Rated by Genre"
	case KindBridge:
		return "Where Favourites Meet"
	case KindStudio:
		return "More by Studio"
	case KindNetwork:
		return "More by Network"
	}
	return info.title
}

// shownRow is a recommended row of a viewer on a day in an app, as it was first shown,
// with the play that came from it.
type shownRow struct {
	recommendationCohort
	kind, title string
	position    int   // from 1 on Home, and 0 elsewhere
	play        int64 // 0 for none, and below 0 when nothing is known of how it went
	completed   int
	watched     int64
}

// shownTitle counts how often a title was shown in the rows of a kind, and played.
type shownTitle struct{ impressions, plays int }

// shownRows returns the recommended rows of the days from to to, of one viewer or (0) of
// all, and with a kind the titles in its rows. Each Home is read once for both.
func (s *sqlStore) shownRows(ctx context.Context, from, to int, viewer int64, kind string) ([]shownRow, map[int64]shownTitle, error) {
	db := store.WorkDB(ctx, s.db)
	where, args := ` WHERE day BETWEEN ? AND ?`, []any{from, to}
	if viewer > 0 {
		where += ` AND user_id = ?`
		args = append(args, viewer)
	}
	var rows []shownRow
	// The rows that led to a play have an entry of their own.
	entered := map[recommendationCohort]string{}
	err := queryRecommendations(ctx, db, `SELECT day,user_id,hub_id,app,kind,title,position,play_id,completed,watched_ms
		FROM personalize_recommendation_days`+where, args, func(r *sql.Rows) error {
		var row shownRow
		if err := r.Scan(&row.day, &row.user, &row.hub, &row.app, &row.kind, &row.title, &row.position, &row.play, &row.completed, &row.watched); err != nil {
			return err
		}
		rows, entered[row.recommendationCohort] = append(rows, row), row.kind
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	titles := map[int64]shownTitle{}
	if kind != "" {
		err := queryRecommendations(ctx, db, `SELECT item_key,CAST(SUM(impressions) AS BIGINT),CAST(SUM(plays) AS BIGINT)
			FROM personalize_recommendation_titles`+where+` AND kind=? GROUP BY item_key`, append(args[:len(args):len(args)], kind), func(r *sql.Rows) error {
			var key int64
			var title shownTitle
			if err := r.Scan(&key, &title.impressions, &title.plays); err != nil {
				return err
			}
			titles[key] = title
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	type homeRow struct {
		Day                  int
		At                   int64
		App, Hub, Kind       string
		Title                string
		Position             int
		Home, Recommendation bool
		Keys                 []int64
	}
	type first struct {
		at       int64
		position int
		shownRow
	}
	firsts := map[recommendationCohort]first{}
	items := map[recommendationCohort]map[int64]struct{}{}
	// finish counts what one viewer has been shown.
	finish := func(viewer int64) error {
		if kind != "" && len(items) > 0 {
			// Titles counted when they were shown, by an earlier version.
			err := queryRecommendations(ctx, db, `SELECT day,hub_id,app,item_key FROM personalize_recommendation_entries
				WHERE day BETWEEN ? AND ? AND user_id=?`, []any{from, to, viewer}, func(r *sql.Rows) error {
				at := recommendationCohort{user: viewer}
				var key int64
				if err := r.Scan(&at.day, &at.hub, &at.app, &key); err != nil {
					return err
				}
				delete(items[at], key)
				return nil
			})
			if err != nil {
				return err
			}
		}
		for at, keys := range items {
			of, ok := entered[at]
			if !ok {
				if f, shown := firsts[at]; shown {
					of, ok = f.kind, true
				}
			}
			if ok && of == kind {
				for key := range keys {
					title := titles[key]
					title.impressions++
					titles[key] = title
				}
			}
		}
		for at, f := range firsts {
			if _, ok := entered[at]; !ok {
				rows = append(rows, f.shownRow)
			}
		}
		clear(firsts)
		clear(items)
		return nil
	}
	who, begun := everyViewer, false
	if viewer > 0 {
		who = viewer
	}
	last := who
	after := homeWindowsSince(dayTime(shiftCalendarDay(from, -2), time.UTC))
	err = eachHome(ctx, s.db, who, after, func(viewer, _ int64, shown []homeRow) error {
		if begun && viewer != last {
			if err := finish(last); err != nil {
				return err
			}
		}
		last, begun = viewer, true
		for _, r := range shown {
			if r.Day < from || r.Day > to {
				continue
			}
			at := recommendationCohort{day: r.Day, user: viewer, hub: r.Hub, app: r.App}
			if r.Recommendation {
				next := first{r.At, r.Position, shownRow{recommendationCohort: at, kind: r.Kind, title: r.Title}}
				if r.Home {
					next.shownRow.position = r.Position + 1
				}
				before, ok := firsts[at]
				if !ok || cmp.Or(cmp.Compare(next.at, before.at), cmp.Compare(next.position, before.position),
					cmp.Compare(next.title, before.title), cmp.Compare(next.kind, before.kind)) < 0 {
					firsts[at] = next
				}
			}
			if kind == "" {
				continue
			}
			for _, key := range r.Keys {
				if key == 0 {
					continue
				}
				if items[at] == nil {
					items[at] = map[int64]struct{}{}
				}
				items[at][key] = struct{}{}
			}
		}
		return nil
	})
	if err == nil && begun {
		err = finish(last)
	}
	return rows, titles, err
}

// countShown counts rows by of. Rows for which of says no are left out.
func countShown[K comparable](rows []shownRow, of func(shownRow) (K, bool)) map[K]*core.RecommendationCounts {
	out := map[K]*core.RecommendationCounts{}
	for _, row := range rows {
		key, ok := of(row)
		if !ok {
			continue
		}
		n := out[key]
		if n == nil {
			n = &core.RecommendationCounts{}
			out[key] = n
		}
		n.Impressions++
		if row.play != 0 {
			n.Plays++
		}
		if row.play > 0 {
			n.Measured++
		}
		n.Completed += row.completed
		n.WatchedMS += row.watched
	}
	return out
}

func (s *sqlStore) recommendationRows(ctx context.Context, from, to int, viewer int64) (core.RecommendationReport, error) {
	shown, _, err := s.shownRows(ctx, from, to, viewer, "")
	return recommendationRowsOf(shown), err
}

func recommendationRowsOf(shown []shownRow) core.RecommendationReport {
	result := core.RecommendationReport{Rows: []core.RecommendationRow{}}
	type about struct {
		first, last string
		viewers     map[int64]struct{}
	}
	kinds := map[string]*about{}
	for _, row := range shown {
		k := kinds[row.kind]
		if k == nil {
			k = &about{row.title, row.title, map[int64]struct{}{}}
			kinds[row.kind] = k
		}
		k.first, k.last = min(k.first, row.title), max(k.last, row.title)
		k.viewers[row.user] = struct{}{}
	}
	for kind, counts := range countShown(shown, func(row shownRow) (string, bool) { return row.kind, true }) {
		row := core.RecommendationRow{Kind: kind, Viewers: len(kinds[kind].viewers), RecommendationCounts: *counts}
		row.Title = recommendationLabel(row.Kind, kinds[kind].first, kinds[kind].last)
		row.LowSample = row.Impressions < recommendationMinSample
		row.Low, row.High = recommendationInterval(row.Plays, row.Impressions)
		row.RankRate = row.Low
		result.Rows = append(result.Rows, row)
		result.Impressions += row.Impressions
		result.Plays += row.Plays
		result.Measured += row.Measured
		result.Completed += row.Completed
		result.WatchedMS += row.WatchedMS
	}
	sort.Slice(result.Rows, func(i, j int) bool {
		a, b := result.Rows[i], result.Rows[j]
		if a.LowSample != b.LowSample {
			return !a.LowSample
		}
		if !a.LowSample && a.RankRate != b.RankRate {
			return a.RankRate > b.RankRate
		}
		if a.Plays != b.Plays {
			return a.Plays > b.Plays
		}
		if a.Impressions != b.Impressions {
			return a.Impressions > b.Impressions
		}
		return a.Kind < b.Kind
	})
	return result
}

func (e *Engine) RecommendationReport(ctx context.Context, days int, viewer int64) (core.RecommendationReport, error) {
	days = recommendationDays(days)
	from, to := e.recommendationWindow(days)
	shown, _, err := e.store.shownRows(askedFor(ctx), from, to, viewer, "")
	if err != nil {
		return core.RecommendationReport{}, err
	}
	result := recommendationRowsOf(shown)
	where, args := ` WHERE day BETWEEN ? AND ?`, []any{from, to}
	if viewer > 0 {
		where += ` AND user_id = ?`
		args = append(args, viewer)
	}
	if err := e.store.db.QueryRowContext(ctx, `SELECT CAST(COALESCE(SUM(starts), 0) AS BIGINT),
		CAST(COALESCE(SUM(attributed), 0) AS BIGINT) FROM personalize_recommendation_starts`+where, args...).
		Scan(&result.Starts, &result.AttributedStarts); err != nil {
		return result, err
	}
	indices := make(map[string]int, len(result.Rows))
	for i := range result.Rows {
		indices[result.Rows[i].Kind] = i
		result.Rows[i].Trend = make([]*float64, days)
	}
	daysByIndex := map[int]int{}
	end := dayTime(to, time.UTC)
	for i := range days {
		daysByIndex[dayOf(end.AddDate(0, 0, i+1-days), time.UTC)] = i
	}
	type kindDay struct {
		kind string
		day  int
	}
	for at, n := range countShown(shown, func(row shownRow) (kindDay, bool) { return kindDay{row.kind, row.day}, true }) {
		index, inWindow := daysByIndex[at.day]
		if i, ok := indices[at.kind]; ok && inWindow && index < len(result.Rows[i].Trend) {
			rate := float64(n.Plays) / float64(n.Impressions)
			result.Rows[i].Trend[index] = &rate
		}
	}
	return result, nil
}

func (e *Engine) RecommendationDetail(ctx context.Context, days int, kind string, viewer int64) (core.RecommendationDetail, error) {
	from, to := e.recommendationWindow(recommendationDays(days))
	result := core.RecommendationDetail{}
	shown, counted, err := e.store.shownRows(askedFor(ctx), from, to, viewer, kind)
	if err != nil {
		return result, err
	}
	shown = slices.DeleteFunc(shown, func(row shownRow) bool { return row.kind != kind })
	most := func(a, b core.RecommendationCounts) int {
		return cmp.Or(cmp.Compare(b.Plays, a.Plays), cmp.Compare(b.Impressions, a.Impressions))
	}
	result.Positions = recommendationGroups(shown, func(row shownRow) (int, bool) { return row.position, row.position > 0 }, nil)
	result.Viewers = recommendationGroups(shown, func(row shownRow) (int64, bool) { return row.user, true }, most)
	result.Apps = recommendationGroups(shown, func(row shownRow) (string, bool) { return row.app, true }, most)
	type titleResult struct {
		key  core.RatingKey
		item core.RecommendationTitle
	}
	var keys []core.RatingKey
	var results []titleResult
	var top, unplayed []titleResult
	for key, n := range counted {
		r := titleResult{core.RatingKey(key), core.RecommendationTitle{Impressions: n.impressions, Plays: n.plays}}
		if n.plays > 0 {
			top = append(top, r)
		} else {
			unplayed = append(unplayed, r)
		}
	}
	slices.SortFunc(top, func(a, b titleResult) int {
		return cmp.Or(cmp.Compare(b.item.Plays, a.item.Plays), cmp.Compare(a.key, b.key))
	})
	slices.SortFunc(unplayed, func(a, b titleResult) int {
		return cmp.Or(cmp.Compare(b.item.Impressions, a.item.Impressions), cmp.Compare(a.key, b.key))
	})
	results = slices.Concat(top[:min(len(top), 8)], unplayed[:min(len(unplayed), 8)])
	slices.SortStableFunc(results, func(a, b titleResult) int {
		return cmp.Or(cmp.Compare(b.item.Plays, a.item.Plays), cmp.Compare(b.item.Impressions, a.item.Impressions), cmp.Compare(a.key, b.key))
	})
	for _, r := range results {
		keys = append(keys, r.key)
	}
	result.Top, result.Unplayed = []core.RecommendationTitle{}, []core.RecommendationTitle{}
	if len(keys) == 0 {
		return result, nil
	}
	var titles map[core.RatingKey]core.Title
	if catalog, ok := e.catalog.(interface {
		CachedGetMany(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
	}); ok {
		titles, err = catalog.CachedGetMany(ctx, keys)
		if err != nil {
			return result, err
		}
	}
	for _, row := range results {
		row.item.Key = row.key.String()
		row.item.Title = titles[row.key].Title
		if row.item.Plays > 0 {
			result.Top = append(result.Top, row.item)
		} else {
			result.Unplayed = append(result.Unplayed, row.item)
		}
	}
	return result, nil
}

// recommendationGroups counts rows by of, those first that order puts first, else by of.
func recommendationGroups[K cmp.Ordered](rows []shownRow, of func(shownRow) (K, bool), order func(a, b core.RecommendationCounts) int) []core.RecommendationGroup {
	counts := countShown(rows, of)
	keys := slices.Collect(maps.Keys(counts))
	slices.SortFunc(keys, func(a, b K) int {
		by := 0
		if order != nil {
			by = order(*counts[a], *counts[b])
		}
		return cmp.Or(by, cmp.Compare(a, b))
	})
	out := []core.RecommendationGroup{}
	for _, key := range keys[:min(len(keys), 100)] {
		out = append(out, core.RecommendationGroup{RecommendationCounts: *counts[key], Key: fmt.Sprint(key)})
	}
	return out
}

func queryRecommendations(ctx context.Context, db *sql.DB, query string, args []any, consume func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := consume(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
