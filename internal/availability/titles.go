package availability

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// NewRelease is one movie inside the evidence window, for the owner list.
type NewRelease struct {
	Key        string `json:"key"`
	Title      string `json:"title"`
	Year       int    `json:"year,omitempty"`
	Poster     string `json:"poster,omitempty"`
	Theatrical int64  `json:"theatrical,omitempty"`
	Digital    int64  `json:"digital,omitempty"`
	Code       string `json:"code"`
	Source     string `json:"source,omitempty"`
	NextCheck  int64  `json:"nextCheck,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

func (s *Service) NewReleases(ctx context.Context) ([]NewRelease, error) {
	ctx = WithDiscoveryMemo(ctx)
	input := s.snapshotFor(ctx)
	cfg := input.availability
	movies, _, err := s.recent(ctx, hiddenMovies, input)
	if err != nil || len(movies) == 0 {
		if err != nil {
			return nil, err
		}
		return []NewRelease{}, nil
	}
	homes := map[core.RatingKey]time.Time{}
	if h, ok := s.d.Catalog.(interface {
		HomeReleases(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error)
	}); ok {
		keys := make([]core.RatingKey, len(movies))
		for i := range movies {
			keys[i] = movies[i].Key
		}
		if got, e := h.HomeReleases(ctx, keys); e == nil {
			homes = got
		}
	}
	visible := map[core.RatingKey]bool{}
	for _, t := range s.FilterDiscovery(ctx, movies) {
		visible[t.Key] = true
	}
	var theatrical map[core.RatingKey]bool
	if cfg.ModeFor(hiddenMovies) == config.ModeDigital {
		var hidden []core.RatingKey
		for _, t := range movies {
			if !visible[t.Key] && homes[t.Key].IsZero() {
				hidden = append(hidden, t.Key)
			}
		}
		theatrical = s.theatricalOnlyMovies(ctx, hidden)
	}
	evidence := s.evidenceSources(ctx, movies)
	var keys []core.RatingKey
	for _, t := range movies {
		if evidenceWindow(t, input.now, cfg) && t.IsReleased(input.now) {
			keys = append(keys, t.Key)
		}
	}
	checks, _ := s.consoleTitleChecks(ctx, input.gatePolicy, keys)
	out := make([]NewRelease, 0, len(movies))
	for _, t := range movies {
		if !evidenceWindow(t, input.now, cfg) || !t.IsReleased(input.now) {
			continue
		}
		row := NewRelease{Key: t.Key.String(), Title: t.Title, Year: t.Year, Poster: posterURL(t.PosterPath), Theatrical: t.Released.Unix()}
		if at, known := homes[t.Key]; known && !at.IsZero() {
			row.Digital = at.Unix()
		}
		check := checks[t.Key]
		state := check.state
		row.Reason = check.reason
		src := evidence[t.Key]
		switch {
		case visible[t.Key] && src == searchEvidenceSource:
			row.Code = "search"
		case visible[t.Key] && src != "":
			row.Code = "playable"
			row.Source = src
		case visible[t.Key] && input.usesReleaseDate(t.Type):
			row.Code = "release_date"
		case visible[t.Key]:
			row.Code = "playable"
			row.Source = "date"
		case state == "quality":
			row.Code = "quality"
		case theatrical[t.Key]:
			row.Code = "theatrical"
		default:
			row.Code = "waiting"
		}
		out = append(out, row)
	}
	return out, nil
}

func (s *Service) consoleTitleChecks(ctx context.Context, policy string, keys []core.RatingKey) (map[core.RatingKey]titleCheck, error) {
	out := make(map[core.RatingKey]titleCheck, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key,state,reason FROM availability_title_checks
		WHERE gate_policy=? AND rating_key IN (`+ratingKeyJSONSet(store.DialectOf(s.db))+`)`, policy, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var check titleCheck
		if err := rows.Scan(&key, &check.state, &check.reason); err != nil {
			return nil, err
		}
		out[key] = check
	}
	return out, rows.Err()
}

func (s *Service) evidenceSources(ctx context.Context, movies []core.Title) map[core.RatingKey]string {
	out := map[core.RatingKey]string{}
	if len(movies) == 0 {
		return out
	}
	names := map[string]string{}
	if s.d.Feeds != nil {
		for _, f := range s.d.Feeds.FeedSources() {
			names[f.ID] = f.Name
		}
	}
	keys := make([]int64, 0, len(movies))
	for _, movie := range movies {
		keys = append(keys, int64(movie.Key))
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return out
	}
	memberSet := ratingKeyJSONSet(store.DialectOf(s.db))
	read := func(query string, ignoreEmpty bool, args ...any) {
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var key core.RatingKey
			var source string
			if rows.Scan(&key, &source) == nil && (!ignoreEmpty || source != "") {
				name := names[source]
				if name == "" {
					name = source
				}
				out[key] = name
			}
		}
	}
	if policy := s.currentGatePolicy(); s.hasGateTable && policy != "" {
		read(`SELECT rating_key,source_id FROM availability_gate
			WHERE policy=? AND closed=0 AND rating_key IN (`+memberSet+`)`, true, policy, string(raw))
	}
	read(`SELECT rating_key,source_id FROM availability_releases
		WHERE state='verified' AND rating_key IN (`+memberSet+`)`, false, string(raw))
	return out
}

func posterURL(path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return "/ether/api/image?path=" + url.QueryEscape(path) + "&w=" + strconv.Itoa(185)
}
