package app

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// localTMDBSearch is the real identify.Searcher over Ether's TMDB
// client, plus the season/episode existence checker that breaks
// same-name show ties. The TMDB client is rate-limited and response-
// cached already; the maps here keep a whole library scan to one
// search per distinct title, one details read per candidate title
// (shared later with materialisation through the client's cache),
// and one season read per show and season.
//
// With no TMDB key, Search answers "no candidates" and the checker
// answers "unknown": files take the tag and NFO paths, and the rest
// go to Needs a look. Nothing fails hard and nothing is searched for
// Arr-managed files, which never reach the identifier's search.
type localTMDBSearch struct {
	client *tmdb.Client

	mu       sync.Mutex
	queries  map[string][]identify.Candidate
	enriched map[enrichKey]enrichment
	seasons  map[seasonKey]map[int]bool // a stored empty set: season known absent
}

type enrichKey struct {
	tmdb int64
	tv   bool
}

type seasonKey struct {
	tmdb   int64
	season int
}

type enrichment struct {
	altTitles []string
	imdb      string
	tvdb      int64
}

const (
	localSearchCacheMax = 4096
	localSearchEnrich   = 5  // candidates per query worth a details read
	localSearchCap      = 10 // candidates handed to the scorer
)

func newLocalTMDBSearch(client *tmdb.Client) *localTMDBSearch {
	return &localTMDBSearch{
		client:   client,
		queries:  map[string][]identify.Candidate{},
		enriched: map[enrichKey]enrichment{},
		seasons:  map[seasonKey]map[int]bool{},
	}
}

func (s *localTMDBSearch) available() bool { return s != nil && s.client != nil && s.client.HasKey() }

// Search implements identify.Searcher. A year-filtered search runs
// first; when it finds little, an unfiltered one joins in, because a
// folder year can sit a festival or a regional release away from
// TMDB's primary year.
func (s *localTMDBSearch) Search(ctx context.Context, query string, year int, kind string) ([]identify.Candidate, error) {
	if !s.available() || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	key := kind + "|" + strconv.Itoa(year) + "|" + strings.ToLower(strings.Join(strings.Fields(query), " "))
	s.mu.Lock()
	if cached, ok := s.queries[key]; ok {
		s.mu.Unlock()
		return append([]identify.Candidate(nil), cached...), nil
	}
	s.mu.Unlock()

	var out []identify.Candidate
	seen := map[int64]bool{}
	add := func(c identify.Candidate) {
		if c.IDs.TMDB > 0 && !seen[c.IDs.TMDB] {
			seen[c.IDs.TMDB] = true
			out = append(out, c)
		}
	}
	years := []int{year}
	if year > 0 {
		years = append(years, 0)
	}
	for _, y := range years {
		if len(out) >= 3 && y == 0 {
			break
		}
		cands, err := s.searchYear(ctx, query, y, kind)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			break // TMDB trouble: what we have is what scoring gets
		}
		for _, c := range cands {
			add(c)
		}
	}
	if len(out) > localSearchCap {
		out = out[:localSearchCap]
	}
	for i := range out {
		if i >= localSearchEnrich {
			break
		}
		s.enrich(ctx, &out[i])
	}

	s.mu.Lock()
	if len(s.queries) >= localSearchCacheMax {
		s.queries = map[string][]identify.Candidate{}
	}
	s.queries[key] = append([]identify.Candidate(nil), out...)
	s.mu.Unlock()
	return out, nil
}

func (s *localTMDBSearch) searchYear(ctx context.Context, query string, year int, kind string) ([]identify.Candidate, error) {
	switch kind {
	case "tv":
		page, err := s.client.SearchTVByYear(ctx, query, 1, year)
		if err != nil {
			return nil, err
		}
		out := make([]identify.Candidate, 0, len(page.Results))
		for _, show := range page.Results {
			out = append(out, identify.Candidate{
				IDs: identify.IDs{TMDB: show.ID}, Title: show.Name,
				OriginalTitle: show.OriginalName, Year: tmdbYear(show.FirstAirDate), Kind: "tv",
			})
		}
		return out, nil
	default:
		page, err := s.client.SearchMoviesByYear(ctx, query, 1, year)
		if err != nil {
			return nil, err
		}
		out := make([]identify.Candidate, 0, len(page.Results))
		for _, movie := range page.Results {
			out = append(out, identify.Candidate{
				IDs: identify.IDs{TMDB: movie.ID}, Title: movie.Title,
				OriginalTitle: movie.OriginalTitle, Year: tmdbYear(movie.ReleaseDate), Kind: "movie",
			})
		}
		return out, nil
	}
}

func tmdbYear(date string) int {
	if len(date) < 4 {
		return 0
	}
	year, err := strconv.Atoi(date[:4])
	if err != nil {
		return 0
	}
	return year
}

// enrich adds alternative titles and the other databases' ids from a
// details read. Foreign and working titles are how several hundred
// real-library files name their films, so they matter to scoring.
// Failures just leave the search result as it was.
func (s *localTMDBSearch) enrich(ctx context.Context, c *identify.Candidate) {
	key := enrichKey{tmdb: c.IDs.TMDB, tv: c.Kind == "tv"}
	s.mu.Lock()
	e, ok := s.enriched[key]
	s.mu.Unlock()
	if !ok {
		e = s.fetchEnrichment(ctx, key)
		s.mu.Lock()
		if len(s.enriched) >= localSearchCacheMax {
			s.enriched = map[enrichKey]enrichment{}
		}
		s.enriched[key] = e
		s.mu.Unlock()
	}
	c.AltTitles = append(c.AltTitles, e.altTitles...)
	if c.IDs.IMDB == "" {
		c.IDs.IMDB = e.imdb
	}
	if c.IDs.TVDB == 0 {
		c.IDs.TVDB = e.tvdb
	}
}

func (s *localTMDBSearch) fetchEnrichment(ctx context.Context, key enrichKey) enrichment {
	var out enrichment
	collect := func(titles *tmdb.AltTitles, translations *tmdb.Translations) {
		seen := map[string]bool{}
		add := func(t string) {
			t = strings.TrimSpace(t)
			if t != "" && !seen[strings.ToLower(t)] {
				seen[strings.ToLower(t)] = true
				out.altTitles = append(out.altTitles, t)
			}
		}
		if titles != nil {
			for _, t := range titles.Titles {
				add(t.Title)
			}
			for _, t := range titles.Results {
				add(t.Title)
			}
		}
		if translations != nil {
			for _, t := range translations.Translations {
				add(t.Data.Title)
				add(t.Data.Name)
			}
		}
		if len(out.altTitles) > 24 {
			out.altTitles = out.altTitles[:24]
		}
	}
	if key.tv {
		d, err := s.client.TVDetails(ctx, key.tmdb)
		if err != nil {
			return out
		}
		collect(d.AlternativeTitles, d.Translations)
		if d.ExternalIDs != nil {
			out.imdb, out.tvdb = d.ExternalIDs.IMDBID, d.ExternalIDs.TVDBID
		}
		return out
	}
	d, err := s.client.MovieDetails(ctx, key.tmdb)
	if err != nil {
		return out
	}
	collect(d.AlternativeTitles, d.Translations)
	out.imdb = d.IMDBID
	if d.ExternalIDs != nil {
		if out.imdb == "" {
			out.imdb = d.ExternalIDs.IMDBID
		}
		out.tvdb = d.ExternalIDs.TVDBID
	}
	return out
}

// EpisodeExists implements identify.EpisodeChecker over TMDB season
// data, cached per show and season. A 404 season is a known absence;
// any other failure is unknown and stays uncached.
func (s *localTMDBSearch) EpisodeExists(ctx context.Context, ids identify.IDs, season, episode int) (bool, bool) {
	if !s.available() || ids.TMDB <= 0 || season < 0 {
		return false, false
	}
	key := seasonKey{tmdb: ids.TMDB, season: season}
	s.mu.Lock()
	eps, ok := s.seasons[key]
	s.mu.Unlock()
	if !ok {
		d, err := s.client.SeasonDetails(ctx, ids.TMDB, season)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				eps = map[int]bool{}
			} else {
				return false, false
			}
		} else {
			eps = make(map[int]bool, len(d.Episodes))
			for _, ep := range d.Episodes {
				eps[ep.EpisodeNumber] = true
			}
		}
		s.mu.Lock()
		if len(s.seasons) >= localSearchCacheMax {
			s.seasons = map[seasonKey]map[int]bool{}
		}
		s.seasons[key] = eps
		s.mu.Unlock()
	}
	return eps[episode], true
}

// ExpectedRuntime reads the known runtime for an automatic folder match.
// The TMDB client caches the details also used by search and materialization.
func (s *localTMDBSearch) ExpectedRuntime(ctx context.Context, p localmedia.Proposal) time.Duration {
	id := p.Candidates[0].TMDB
	if !s.available() || id <= 0 {
		return 0
	}
	if p.Kind == "movie" {
		if d, err := s.client.MovieDetails(ctx, id); err == nil {
			return time.Duration(d.Runtime) * time.Minute
		}
		return 0
	}
	if p.Season < 0 || len(p.Episodes) == 0 {
		return 0
	}
	d, err := s.client.SeasonDetails(ctx, id, p.Season)
	if err != nil {
		return 0
	}
	var total time.Duration
	for _, number := range p.Episodes {
		var runtime time.Duration
		for _, ep := range d.Episodes {
			if ep.EpisodeNumber == number && ep.Runtime != nil {
				runtime = time.Duration(*ep.Runtime) * time.Minute
				break
			}
		}
		if runtime <= 0 {
			return 0
		}
		total += runtime
	}
	return total
}
