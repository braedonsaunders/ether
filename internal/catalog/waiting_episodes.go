package catalog

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type waitingEpisode struct {
	key    core.RatingKey
	season int
}

// waitingEpisodes are the episodes of shows whose day has come and that no real copy
// shows yet. They stand in their season and count nowhere. With a viewer, those that
// the viewer has begun or watched are left out: whoever has seen one keeps it.
func (c *Catalog) waitingEpisodes(ctx context.Context, shows []core.RatingKey, userID, asOf int64) (map[core.RatingKey][]waitingEpisode, error) {
	provider := c.consoleGateFilter.Load()
	if provider == nil || len(shows) == 0 {
		return nil, nil
	}
	gate := (*provider)()
	if gate.GatePolicy == "" || gate.EpisodeGateCutoff == 0 {
		return nil, nil
	}
	evidence, evidenceArgs := gateEvidenceSQL("e.key", gate)
	selected := "SELECT value AS key FROM json_each(?)"
	if store.DialectOf(c.db) == store.Postgres {
		selected = "SELECT CAST(value AS BIGINT) AS key FROM json_array_elements_text(CAST(? AS JSON))"
	}
	args := append([]any{ratingKeyJSON(shows), gate.EpisodeGateCutoff, asOf}, evidenceArgs...)
	seen := ""
	if userID != 0 {
		seen = " AND NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=e.key AND (w.view_count>0 OR w.view_offset_ns>0) LIMIT 1 OFFSET 0)"
		args = append(args, userID)
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT e.show_key,e.season,e.key FROM (`+selected+`) wanted
 CROSS JOIN catalog_titles e`+c.indexedBy("catalog_episode_parent_airing")+`
 WHERE e.show_key=wanted.key AND e.type='episode' AND e.adult=0 AND e.release_known=1 AND e.manual_type=''
 AND e.released_ts>? AND e.released_ts<=? AND NOT `+evidence+seen, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[core.RatingKey][]waitingEpisode{}
	for rows.Next() {
		var show core.RatingKey
		var episode waitingEpisode
		if err := rows.Scan(&show, &episode.season, &episode.key); err != nil {
			return nil, err
		}
		if !c.HasPlaybackPin(episode.key) {
			out[show] = append(out[show], episode)
		}
	}
	return out, rows.Err()
}

// showsAiredAfterGate are the shows with an episode that needed a copy to be shown.
func (c *Catalog) showsAiredAfterGate(shows []core.RatingKey, seasons map[airedSeasonID]seasonAired) []core.RatingKey {
	provider := c.consoleGateFilter.Load()
	if provider == nil {
		return nil
	}
	cutoff := (*provider)().EpisodeGateCutoff
	if cutoff == 0 {
		return nil
	}
	fresh := map[core.RatingKey]bool{}
	for id, season := range seasons {
		if season.added.Valid && season.added.Int64 > cutoff {
			fresh[id.show] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(shows), func(show core.RatingKey) bool { return !fresh[show] })
}

// leaveOutWaiting takes waiting episodes out of the counts of shows and seasons. A
// season with nothing else keeps its count, or it would vanish with its episode.
func (c *Catalog) leaveOutWaiting(ctx context.Context, items []*core.Title, shows []core.RatingKey, asOf int64) error {
	waiting, err := c.waitingEpisodes(ctx, shows, 0, asOf)
	if err != nil || len(waiting) == 0 {
		return err
	}
	for _, t := range items {
		show := t.Key
		if t.Type == core.TypeSeason {
			if show = t.ShowKey; show == 0 && !t.Key.Allocated() {
				show = core.ShowKey(t.Key.TMDB())
			}
		}
		var left []core.RatingKey
		for _, episode := range waiting[show] {
			if t.Type == core.TypeShow && episode.season > 0 || t.Type == core.TypeSeason && episode.season == t.Season {
				left = append(left, episode.key)
			}
		}
		n := len(left)
		if n == 0 || t.Type == core.TypeSeason && t.ChildCount <= n {
			continue
		}
		if t.Type == core.TypeSeason {
			t.ChildCount -= n
		}
		t.LeafCount, t.Waiting = max(t.LeafCount-n, 0), left
	}
	return nil
}
