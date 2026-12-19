package trakt

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("trakt", 9, `
CREATE TABLE trakt_season_ratings (
 user_id BIGINT NOT NULL REFERENCES trakt_tokens(user_id) ON DELETE CASCADE,
 season_key BIGINT NOT NULL,
 link_id TEXT NOT NULL,
 rating INTEGER NOT NULL,
 revision BIGINT NOT NULL DEFAULT 1,
 event_at BIGINT NOT NULL,
 eligible_at BIGINT NOT NULL DEFAULT 0,
 leased_until BIGINT NOT NULL DEFAULT 0,
 attempts INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(user_id,season_key)
);
CREATE INDEX trakt_season_ratings_ready ON trakt_season_ratings(eligible_at,event_at);
`)
}

// Trakt and TMDB can disagree about season numbers. Verify the season's own
// TMDB identity in Trakt's named show before exporting its Trakt coordinate.
func (c *Client) traktSeason(ctx context.Context, title *core.Title) (*core.Title, error) {
	if title.EpisodeOrder != (core.EpisodeOrder{Source: core.MetadataTMDB, Kind: core.OrderAired}) ||
		title.ShowIDs.TMDB <= 0 || title.IDs.TMDB <= 0 || title.ShowIDs.TMDB == title.IDs.TMDB {
		return nil, core.ErrNotFound
	}
	var hits []struct {
		Show traktTitle `json:"show"`
	}
	if err := c.seasonLookup(ctx, fmt.Sprintf("/search/tmdb/%d?type=show", title.ShowIDs.TMDB), &hits); err != nil {
		return nil, err
	}
	var show int64
	for _, hit := range hits {
		if hit.Show.IDs.TMDB == title.ShowIDs.TMDB && hit.Show.IDs.Trakt > 0 {
			if show != 0 && show != hit.Show.IDs.Trakt {
				return nil, core.ErrMetadataIdentity
			}
			show = hit.Show.IDs.Trakt
		}
	}
	if show == 0 {
		return nil, core.ErrNotFound
	}
	var seasons []struct {
		Number int      `json:"number"`
		IDs    traktIDs `json:"ids"`
	}
	if err := c.seasonLookup(ctx, fmt.Sprintf("/shows/%d/seasons?extended=full&specials=true", show), &seasons); err != nil {
		return nil, err
	}
	var found *core.Title
	for _, season := range seasons {
		if season.IDs.TMDB == title.IDs.TMDB && season.Number >= 0 {
			if found != nil {
				return nil, core.ErrMetadataIdentity
			}
			out := *title
			out.Season = season.Number
			found = &out
		}
	}
	if found == nil {
		return nil, core.ErrNotFound
	}
	return found, nil
}

func (c *Client) seasonLookup(ctx context.Context, path string, out any) error {
	status, body, err := c.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("trakt season lookup: HTTP %d", status)
	}
	return json.Unmarshal(body, out)
}

func (c *Client) recordSeasonRating(ctx context.Context, user int64, key core.RatingKey, rating float64, at time.Time) error {
	if !c.Enabled() {
		return nil
	}
	tokens, linked, err := c.Tokens(ctx, user)
	if err != nil || !linked || tokens.direction == DirectionReceive {
		return err
	}
	if at.IsZero() {
		at = c.now()
	}
	value := 0
	if rating > 0 {
		value = min(max(int(rating+0.5), 1), 10)
	}
	_, err = c.db.ExecContext(ctx, `INSERT INTO trakt_season_ratings(user_id,season_key,link_id,rating,event_at)
 VALUES(?,?,?,?,?) ON CONFLICT(user_id,season_key) DO UPDATE SET link_id=excluded.link_id,rating=excluded.rating,
 event_at=excluded.event_at,revision=trakt_season_ratings.revision+1,eligible_at=0,attempts=0
 WHERE trakt_season_ratings.link_id<>excluded.link_id OR trakt_season_ratings.event_at<=excluded.event_at`,
		user, key, tokens.linkID, value, at.UnixNano())
	if err == nil {
		select {
		case c.notify <- struct{}{}:
		default:
		}
	}
	return err
}

func (c *Client) drainSeasonRatings(ctx context.Context) error {
	for c.Enabled() && ctx.Err() == nil {
		c.evMu.Lock()
		livePending := len(c.queue) != 0
		c.evMu.Unlock()
		if livePending {
			return nil
		}
		now := time.Now()
		lease := now.Add(importClaimTimeout).UnixNano()
		var user, revision int64
		var key core.RatingKey
		var link string
		var rating, attempts int
		err := c.db.QueryRowContext(ctx, `UPDATE trakt_season_ratings SET leased_until=?
 WHERE (user_id,season_key)=(SELECT user_id,season_key FROM trakt_season_ratings
 WHERE eligible_at<=? AND leased_until<=? ORDER BY eligible_at,event_at,user_id,season_key LIMIT 1)
 AND eligible_at<=? AND leased_until<=?
 RETURNING user_id,season_key,link_id,rating,revision,attempts`,
			lease, now.UnixNano(), now.UnixNano(), now.UnixNano(), now.UnixNano()).Scan(&user, &key, &link, &rating, &revision, &attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		work, cancel := context.WithTimeout(ctx, 30*time.Second)
		tokens, linked, err := c.Tokens(work, user)
		if err == nil && linked && tokens.linkID == link && tokens.direction != DirectionReceive {
			err = c.sendSeasonRating(work, user, key, link, rating)
		}
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			_, err = c.db.ExecContext(ctx, `DELETE FROM trakt_season_ratings WHERE user_id=? AND season_key=? AND revision=? AND leased_until=?`, user, key, revision, lease)
		} else {
			c.log.Debug("Trakt season rating waiting for retry", "season", key, "err", err)
			delay := time.Minute << min(attempts, 8)
			_, err = c.db.ExecContext(ctx, `UPDATE trakt_season_ratings SET attempts=attempts+1,eligible_at=?,leased_until=0
 WHERE user_id=? AND season_key=? AND revision=? AND leased_until=?`,
				time.Now().Add(delay).UnixNano(), user, key, revision, lease)
		}
		if err != nil {
			return err
		}
		if _, err := c.db.ExecContext(ctx, `UPDATE trakt_season_ratings SET leased_until=0 WHERE user_id=? AND season_key=? AND leased_until=?`, user, key, lease); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (c *Client) sendSeasonRating(ctx context.Context, user int64, key core.RatingKey, link string, rating int) error {
	title, err := c.titleFor(ctx, key)
	if err != nil {
		return err
	}
	kind, item := payloadFor(title)
	path := "/sync/ratings/remove"
	var extra map[string]any
	if rating > 0 {
		path = "/sync/ratings"
		extra = map[string]any{"rating": rating}
	}
	status, body, err := c.authedForLink(ctx, user, &link, http.MethodPost, path, syncBody(kind, item, extra))
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return fmt.Errorf("trakt season rating: HTTP %d", status)
	}
	var result struct {
		NotFound map[string][]json.RawMessage `json:"not_found"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return err
	}
	for _, entries := range result.NotFound {
		if len(entries) != 0 {
			return core.ErrNotFound
		}
	}
	return nil
}
