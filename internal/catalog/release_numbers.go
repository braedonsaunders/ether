package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

const (
	// seasonPartsKey stores the parts of a series' only season, by TMDB ID.
	seasonPartsKey = "release_season_parts:"
	// seasonPartsRest is how long a stored answer isn't asked for again.
	seasonPartsRest = 24 * time.Hour
	// seasonPartsRetry is when a question without an answer is asked again.
	seasonPartsRetry = 10 * time.Minute
	// seasonPartsRound is how many series one round asks for.
	seasonPartsRound = 10
)

// SeasonParts are the hooks for the parts of a season that copies call seasons.
type SeasonParts struct {
	// Automatic reports a series whose release numbering the owner left to Ether.
	Automatic func(ctx context.Context, show core.RatingKey) (bool, error)
	// Fetch asks the metadata source for them.
	Fetch func(ctx context.Context, tmdbID int64) ([]core.SeasonSplit, error)
}

// SetSeasonParts connects the source of the parts. Without it none are known.
func (c *Catalog) SetSeasonParts(parts SeasonParts) { c.seasonParts.Store(&parts) }

type storedSeasonParts struct {
	At    int64              `json:"at"`
	Parts []core.SeasonSplit `json:"parts,omitempty"`
}

// StoredSeasonParts are the parts as they were asked for last.
func (c *Catalog) StoredSeasonParts(ctx context.Context, tmdbID int64) (parts []core.SeasonSplit, at time.Time, err error) {
	var raw string
	err = c.db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, seasonPartsKey+strconv.FormatInt(tmdbID, 10)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	var stored storedSeasonParts
	if err == nil {
		err = json.Unmarshal([]byte(raw), &stored)
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	return stored.Parts, time.Unix(stored.At, 0), nil
}

// FetchSeasonParts asks for the parts and stores the answer, also that there are none.
func (c *Catalog) FetchSeasonParts(ctx context.Context, tmdbID int64) ([]core.SeasonSplit, error) {
	source := c.seasonParts.Load()
	if source == nil || source.Fetch == nil {
		return nil, nil
	}
	if automatic, err := c.automaticNumbers(ctx, core.ShowKey(tmdbID)); err != nil || !automatic {
		return nil, err
	}
	parts, err := source.Fetch(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(storedSeasonParts{At: c.now().Unix(), Parts: parts})
	if err != nil {
		return nil, err
	}
	return parts, c.setMeta(ctx, seasonPartsKey+strconv.FormatInt(tmdbID, 10), string(raw))
}

// KnownSeasonParts are the stored parts, unless the last answer was none and is old.
func (c *Catalog) KnownSeasonParts(ctx context.Context, tmdbID int64) ([]core.SeasonSplit, bool) {
	parts, at, err := c.StoredSeasonParts(ctx, tmdbID)
	if err != nil || at.IsZero() || len(parts) == 0 && c.now().Sub(at) >= seasonPartsRest {
		return nil, false
	}
	automatic, err := c.automaticNumbers(ctx, core.ShowKey(tmdbID))
	return parts, err == nil && automatic
}

// automaticNumbers is false for a series whose release numbering the owner has chosen:
// they get exactly that one.
func (c *Catalog) automaticNumbers(ctx context.Context, show core.RatingKey) (bool, error) {
	source := c.seasonParts.Load()
	if source == nil || source.Automatic == nil {
		return true, nil
	}
	return source.Automatic(ctx, show)
}

// EpisodeNumbers is what is stored about how a series' episodes are counted, by Ether
// and by others. It is empty when the owner has chosen the numbering of the releases.
func (c *Catalog) EpisodeNumbers(ctx context.Context, key core.RatingKey) (releasepolicy.EpisodeNumbers, error) {
	show, err := c.StoredTitle(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		return releasepolicy.EpisodeNumbers{}, nil
	}
	if err != nil {
		return releasepolicy.EpisodeNumbers{}, err
	}
	layout, _, err := c.CachedEpisodeLayout(ctx, key)
	if err != nil {
		return releasepolicy.EpisodeNumbers{}, err
	}
	return c.episodeNumbers(ctx, show, layout)
}

func (c *Catalog) episodeNumbers(ctx context.Context, show *core.Title, layout EpisodeLayout) (releasepolicy.EpisodeNumbers, error) {
	var none, out releasepolicy.EpisodeNumbers
	if automatic, err := c.automaticNumbers(ctx, show.Key); err != nil || !automatic {
		return none, err
	}
	numbered := func(layout EpisodeLayout) []releasepolicy.NumberedEpisode {
		episodes := make([]releasepolicy.NumberedEpisode, 0, len(layout.Episodes))
		for _, ep := range layout.Episodes {
			if ep.Season < 1 {
				continue
			}
			day := releasepolicy.EpisodeDayFor(&core.Title{Released: ep.AirDate, Language: show.Language}, releasepolicy.EpisodeFacts{Countries: show.Countries})
			episodes = append(episodes, releasepolicy.NumberedEpisode{Key: ep.Key, Season: ep.Season, Episode: ep.Episode, Day: day})
		}
		return episodes
	}
	out.Episodes = numbered(layout)
	for _, order := range []core.EpisodeOrder{tmdbAired, {Source: core.MetadataTVDB, Kind: core.OrderAired}, {Source: core.MetadataTVDB, Kind: core.OrderDVD}} {
		if order == layout.Order.Normalized() {
			continue
		}
		other, ok, err := c.readEpisodeLayout(ctx, show, order)
		if err != nil {
			return none, err
		}
		if ok {
			out.Others = append(out.Others, numbered(other))
		}
	}
	if show.IDs.TMDB > 0 && layout.Order.Normalized() == tmdbAired {
		parts, _, err := c.StoredSeasonParts(ctx, show.IDs.TMDB)
		if err != nil {
			return none, err
		}
		out.Splits = parts
	}
	err := c.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM catalog_release_names own JOIN catalog_release_names n ON n.name=own.name AND n.key<>own.key
 JOIN catalog_titles t ON t.key=n.key AND t.type='show' WHERE own.key=?)`, show.Key).Scan(&out.Namesake)
	return out, err
}

// otherCoordinates finds the episode of a copy that counts the seasons in another way.
// When the parts of the series aren't known, or the copy has a number they don't
// explain, they are noted to be asked for in the background.
func (c *Catalog) otherCoordinates(ctx context.Context, show *core.Title, layout EpisodeLayout, numbers *releasepolicy.EpisodeNumbers, r core.Release) ([]EpisodeCoordinate, error) {
	if _, _, single := releasepolicy.SingleNumber(r.Info); !single {
		return nil, nil
	}
	if numbers.Episodes == nil {
		read, err := c.episodeNumbers(ctx, show, layout)
		if err != nil {
			return nil, err
		}
		if *numbers = read; numbers.Episodes == nil {
			numbers.Episodes = []releasepolicy.NumberedEpisode{}
		}
	}
	found, ok := numbers.Find(r)
	if len(numbers.Splits) == 0 || !ok {
		c.wantSeasonParts(show, numbers)
	}
	if !ok {
		return nil, nil
	}
	for _, ep := range layout.Episodes {
		if ep.Key == found.Key {
			return []EpisodeCoordinate{ep}, nil
		}
	}
	return nil, nil
}

// wantSeasonParts notes a series with one season only.
func (c *Catalog) wantSeasonParts(show *core.Title, numbers *releasepolicy.EpisodeNumbers) {
	if source := c.seasonParts.Load(); source == nil || source.Fetch == nil || show.IDs.TMDB <= 0 || show.Key.Allocated() || len(numbers.Episodes) < 2 ||
		slices.ContainsFunc(numbers.Episodes, func(ep releasepolicy.NumberedEpisode) bool { return ep.Season != 1 }) {
		return
	}
	c.seasonPartsMu.Lock()
	defer c.seasonPartsMu.Unlock()
	if c.seasonPartsWanted == nil {
		c.seasonPartsWanted = map[int64]time.Time{}
	}
	if _, noted := c.seasonPartsWanted[show.IDs.TMDB]; !noted && len(c.seasonPartsWanted) < 1000 {
		c.seasonPartsWanted[show.IDs.TMDB] = time.Time{}
	}
}

// ReadSeasonParts asks for the parts that copies wanted to know and that weren't asked
// for within a day. It returns how many answers may tie copies to an episode now.
func (c *Catalog) ReadSeasonParts(ctx context.Context) (int, error) {
	now := c.now()
	c.seasonPartsMu.Lock()
	var wanted []int64
	for id, from := range c.seasonPartsWanted {
		if !now.Before(from) {
			wanted = append(wanted, id)
		}
	}
	c.seasonPartsMu.Unlock()
	slices.Sort(wanted)
	found, asked := 0, 0
	var failed error
	for _, id := range wanted {
		if asked >= seasonPartsRound || ctx.Err() != nil {
			break // the next round goes on
		}
		before, at, err := c.StoredSeasonParts(ctx, id)
		if err != nil {
			return found, err
		}
		if now.Sub(at) >= seasonPartsRest {
			asked++
			var parts []core.SeasonSplit
			if parts, err = c.FetchSeasonParts(ctx, id); err == nil && len(parts) > 0 && !sameParts(parts, before) {
				found++
			}
		}
		c.seasonPartsMu.Lock()
		if err != nil {
			failed = err
			c.seasonPartsWanted[id] = now.Add(seasonPartsRetry)
		} else {
			delete(c.seasonPartsWanted, id)
		}
		c.seasonPartsMu.Unlock()
	}
	return found, failed
}

func sameParts(a, b []core.SeasonSplit) bool {
	return slices.EqualFunc(a, b, func(a, b core.SeasonSplit) bool {
		return a.Season == b.Season && a.Offset == b.Offset && a.Length == b.Length
	})
}
