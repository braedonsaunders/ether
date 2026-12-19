package plex

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// GUID lookups are exact identity requests, never a fall-through to browsing.
// The catalogue remains responsible for release eligibility; the same viewer
// policy used for metadata applies before anything is rendered or counted.
func (s *Server) libraryByGUID(w http.ResponseWriter, r *http.Request, sec *Section) {
	ctx, cancel := context.WithTimeout(frontend.WithPublishedMetadata(r.Context()), 5*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	pr := FromContext(ctx)
	q := r.URL.Query()
	mc := libraryContainer()
	if sec != nil {
		mc = s.sectionContainer(*sec)
	} else {
		mc.Mixed = model.Ptr(true)
	}
	typ := typeFromParam(q.Get("type"))
	if (q.Has("type") && !validGUIDMediaType(typ)) || (sec != nil && (!s.canSeeSection(pr.User, sec.ID) || !sectionAllowsGUIDType(sec, typ))) {
		mc.SetPage(0, 0)
		s.write(w, r, mc)
		return
	}
	var guids []string
	for _, value := range q["guid"] {
		for _, guid := range strings.Split(value, ",") {
			if len(guids) == 20 {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			guids = append(guids, strings.TrimSpace(guid))
		}
	}
	var titles []frontend.Title
	seen := map[frontend.RatingKey]bool{}
	for _, guid := range guids {
		matchType := typ
		if sec != nil && matchType == "" && !strings.HasPrefix(guid, "plex://") {
			// Legacy external IDs may name several media types. Section scope
			// disambiguates them. A native Plex GUID carries its own type.
			matchType = sec.Type
		}
		keys, err := s.guidKeys(ctx, guid, matchType)
		if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrAmbiguousLibraryGUID) {
			continue
		}
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		for _, key := range keys {
			if seen[key] {
				continue
			}
			seen[key] = true
			if key.Kind() == frontend.KindEpisode || key.Kind() == frontend.KindSeason {
				if published, ok := s.catalog().(interface {
					IsPublishedChild(context.Context, frontend.RatingKey) (bool, error)
				}); ok {
					active, err := published.IsPublishedChild(ctx, key)
					if err != nil {
						s.writeErr(w, r, err)
						return
					}
					if !active {
						continue
					}
				}
			}
			title, err := s.catalog().Get(ctx, key)
			if errors.Is(err, frontend.ErrNotFound) {
				continue
			}
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			if title == nil || (matchType != "" && title.Type != matchType) ||
				!sectionAllowsGUIDType(sec, title.Type) || !validGUIDMediaType(title.Type) || s.futurePlaybackTitle(title) || !s.visibleTitle(ctx, pr.User, title) {
				continue
			}
			titles = append(titles, *title)
		}
	}
	offset, size := pr.pageOf(0)
	total := len(titles)
	start := min(offset, total)
	titles = titles[start:min(start+size, total)]
	mc.Metadata = s.renderTitles(ctx, pr, titles, renderOpts{media: true, inSection: sec != nil, section: sec})
	mc.Size = len(mc.Metadata)
	mc.SetPage(offset, total)
	s.write(w, r, mc)
}

func validGUIDMediaType(typ frontend.MediaType) bool {
	return typ == frontend.TypeMovie || typ == frontend.TypeShow || typ == frontend.TypeSeason || typ == frontend.TypeEpisode
}

func sectionAllowsGUIDType(sec *Section, typ frontend.MediaType) bool {
	if sec == nil || typ == "" || typ == sec.Type {
		return true
	}
	return sec.Type == frontend.TypeShow && (typ == frontend.TypeSeason || typ == frontend.TypeEpisode)
}

func (s *Server) committedGUIDKey(ctx context.Context, guid string) (frontend.RatingKey, error) {
	committed, ok := s.libraryGUIDs().(interface {
		ExactKeyCommitted(context.Context, string) (frontend.RatingKey, error)
	})
	if !ok {
		return 0, frontend.ErrNotFound
	}
	return committed.ExactKeyCommitted(ctx, guid)
}

func (s *Server) guidKeys(ctx context.Context, guid string, typ frontend.MediaType) ([]frontend.RatingKey, error) {
	guid = strings.TrimSpace(guid)
	cleanGUID, _, _ := strings.Cut(guid, "?")
	scheme, id, ok := strings.Cut(cleanGUID, "://")
	if !ok {
		return nil, frontend.ErrNotFound
	}
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	id = strings.Trim(strings.TrimSpace(id), "/")
	if id == "" {
		return nil, frontend.ErrNotFound
	}
	switch scheme {
	case "plex":
		k, err := s.committedGUIDKey(ctx, cleanGUID)
		if err != nil {
			return nil, err
		}
		return []frontend.RatingKey{k}, nil
	case "tmdb", "themoviedb", "com.plexapp.agents.themoviedb":
		if !strings.Contains(id, "/") && (scheme == "tmdb" || typ == frontend.TypeEpisode || typ == frontend.TypeSeason) {
			if keys, err := s.storedGUIDKeys(ctx, "tmdb", id, typ); err != nil || len(keys) > 0 {
				return keys, err
			}
		}
		if typ == frontend.TypeEpisode {
			return s.providerEpisodeGUIDKeys(ctx, "tmdb", id)
		}
		if typ == frontend.TypeSeason {
			return s.providerSeasonGUIDKeys(ctx, "tmdb", id)
		}
		return tmdbGUIDKeys(id, typ)
	case "imdb", "com.plexapp.agents.imdb":
		if !strings.HasPrefix(id, "tt") {
			return nil, frontend.ErrNotFound
		}
		raw := strings.TrimPrefix(id, "tt")
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 || strings.ContainsAny(raw, "+- /") {
			return nil, frontend.ErrNotFound
		}
		if keys, err := s.storedGUIDKeys(ctx, "imdb", id, typ); err != nil || len(keys) > 0 {
			return keys, err
		}
		t, err := s.catalog().ByExternalID(ctx, "imdb", id)
		if err != nil {
			return nil, err
		}
		if t == nil {
			return nil, frontend.ErrNotFound
		}
		return []frontend.RatingKey{t.Key}, nil
	case "tvdb", "thetvdb", "com.plexapp.agents.thetvdb":
		return s.tvdbGUIDKeys(ctx, id, typ)
	}
	return nil, frontend.ErrNotFound
}

func (s *Server) storedGUIDKeys(ctx context.Context, provider, id string, typ frontend.MediaType) ([]frontend.RatingKey, error) {
	catalogue, ok := s.catalog().(frontend.ProviderIDKeyReader)
	if !ok {
		return nil, nil
	}
	types := []frontend.MediaType{frontend.TypeMovie, frontend.TypeShow}
	if typ != "" {
		types = []frontend.MediaType{typ}
	}
	return catalogue.KeysByProviderID(ctx, provider, id, types)
}

func parsePositiveTMDBID(raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || n >= 4_294_967_296 || strconv.FormatInt(n, 10) != raw {
		return 0, false
	}
	return n, true
}

func parseChildNumber(raw string) (int, bool) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n >= 10000 || strconv.Itoa(n) != raw {
		return 0, false
	}
	return n, true
}

func tmdbGUIDKeys(id string, typ frontend.MediaType) ([]frontend.RatingKey, error) {
	parts := strings.Split(id, "/")
	switch len(parts) {
	case 1:
		n, ok := parsePositiveTMDBID(parts[0])
		if !ok {
			return nil, frontend.ErrNotFound
		}
		var keys []frontend.RatingKey
		if typ == "" || typ == frontend.TypeMovie {
			keys = append(keys, frontend.MovieKey(n))
		}
		if typ == "" || typ == frontend.TypeShow {
			keys = append(keys, frontend.ShowKey(n))
		}
		return keys, nil
	case 2:
		showID, ok1 := parsePositiveTMDBID(parts[0])
		_, ok2 := parseChildNumber(parts[1])
		if !ok1 || !ok2 {
			return nil, frontend.ErrNotFound
		}
		switch typ {
		case "", frontend.TypeShow:
			return []frontend.RatingKey{frontend.ShowKey(showID)}, nil
		default:
			return nil, frontend.ErrNotFound
		}
	case 3:
		showID, ok1 := parsePositiveTMDBID(parts[0])
		_, ok2 := parseChildNumber(parts[1])
		_, ok3 := parseChildNumber(parts[2])
		if !ok1 || !ok2 || !ok3 {
			return nil, frontend.ErrNotFound
		}
		switch typ {
		case "", frontend.TypeShow:
			return []frontend.RatingKey{frontend.ShowKey(showID)}, nil
		default:
			return nil, frontend.ErrNotFound
		}
	default:
		return nil, frontend.ErrNotFound
	}
}

func (s *Server) tvdbGUIDKeys(ctx context.Context, id string, typ frontend.MediaType) ([]frontend.RatingKey, error) {
	if typ == frontend.TypeEpisode {
		if !strings.Contains(id, "/") {
			return s.storedGUIDKeys(ctx, "tvdb", id, typ)
		}
		return s.providerEpisodeGUIDKeys(ctx, "tvdb", id)
	}
	if typ == frontend.TypeSeason && strings.Contains(id, "/") {
		return s.providerSeasonGUIDKeys(ctx, "tvdb", id)
	}
	parts := strings.Split(id, "/")
	if len(parts) < 1 || len(parts) > 3 {
		return nil, frontend.ErrNotFound
	}
	showRaw := parts[0]
	n, err := strconv.ParseInt(showRaw, 10, 64)
	if err != nil || n <= 0 || strings.ContainsAny(showRaw, "+- /") || strconv.FormatInt(n, 10) != showRaw {
		return nil, frontend.ErrNotFound
	}
	if len(parts) >= 2 {
		if _, ok := parseChildNumber(parts[1]); !ok {
			return nil, frontend.ErrNotFound
		}
	}
	if len(parts) == 3 {
		if _, ok := parseChildNumber(parts[2]); !ok {
			return nil, frontend.ErrNotFound
		}
	}
	if len(parts) == 1 {
		if keys, err := s.storedGUIDKeys(ctx, "tvdb", showRaw, typ); err != nil || len(keys) > 0 {
			return keys, err
		}
	}
	t, err := s.catalog().ByExternalID(ctx, "tvdb", showRaw)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, frontend.ErrNotFound
	}
	if len(parts) == 1 {
		return []frontend.RatingKey{t.Key}, nil
	}
	if t.Key.Kind() != frontend.KindShow {
		return nil, frontend.ErrNotFound
	}
	switch typ {
	case "", frontend.TypeShow:
		return []frontend.RatingKey{t.Key}, nil
	default:
		return nil, frontend.ErrNotFound
	}
}

func (s *Server) providerSeasonGUIDKeys(ctx context.Context, provider core.MetadataSourceID, id string) ([]frontend.RatingKey, error) {
	parts := strings.Split(id, "/")
	if len(parts) < 2 || len(parts) > 3 {
		return nil, frontend.ErrNotFound
	}
	showID, err := strconv.ParseInt(parts[0], 10, 64)
	season, ok := parseChildNumber(parts[1])
	if err != nil || showID <= 0 || strconv.FormatInt(showID, 10) != parts[0] || !ok {
		return nil, frontend.ErrNotFound
	}
	if len(parts) == 3 {
		if _, ok := parseChildNumber(parts[2]); !ok {
			return nil, frontend.ErrNotFound
		}
	}
	resolver, ok := s.catalog().(interface {
		ResolveProviderSeason(context.Context, core.MetadataSourceID, string, int) (frontend.RatingKey, error)
	})
	if !ok {
		return nil, frontend.ErrNotFound
	}
	key, err := resolver.ResolveProviderSeason(ctx, provider, parts[0], season)
	if err != nil {
		return nil, err
	}
	return []frontend.RatingKey{key}, nil
}

func (s *Server) providerEpisodeGUIDKeys(ctx context.Context, provider core.MetadataSourceID, id string) ([]frontend.RatingKey, error) {
	parts := strings.Split(id, "/")
	if len(parts) != 3 {
		return nil, frontend.ErrNotFound
	}
	showID, err := strconv.ParseInt(parts[0], 10, 64)
	season, sn := parseChildNumber(parts[1])
	episode, ep := parseChildNumber(parts[2])
	if err != nil || showID <= 0 || strconv.FormatInt(showID, 10) != parts[0] || !sn || !ep {
		return nil, frontend.ErrNotFound
	}
	resolver, ok := s.catalog().(interface {
		ResolveProviderEpisode(context.Context, core.MetadataSourceID, string, int, int) (frontend.RatingKey, error)
	})
	if !ok {
		return nil, frontend.ErrNotFound
	}
	key, err := resolver.ResolveProviderEpisode(ctx, provider, parts[0], season, episode)
	if err != nil {
		return nil, err
	}
	return []frontend.RatingKey{key}, nil
}
