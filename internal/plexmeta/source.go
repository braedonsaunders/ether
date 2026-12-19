package plexmeta

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plexprovider"
)

// Source uses the connected account for explicit catalogue lookups. Unlike
// the display overlay it has no queue, no startup work, and no store of its own.
type Source struct{ client *Service }

var (
	_ core.NamedMetadataSource     = (*Source)(nil)
	_ core.MetadataSeasonRefSource = (*Source)(nil)
)

func NewSource(o Options) *Source {
	o.Background = false
	return &Source{client: New(nil, o)}
}

func (s *Source) Close()                  { s.client.Close() }
func (*Source) ID() core.MetadataSourceID { return core.MetadataPlex }
func (*Source) Name() string              { return "Plex" }
func (s *Source) Configured() bool {
	_, token := s.claim()
	return token != ""
}

func (s *Source) claim() (string, string) {
	if s.client.o.Claim != nil {
		scope, token := s.client.o.Claim()
		return scope, strings.TrimSpace(token)
	}
	if s.client.o.Token != nil {
		token := strings.TrimSpace(s.client.o.Token())
		if token != "" {
			digest := sha256.Sum256([]byte(token))
			return hex.EncodeToString(digest[:]), token
		}
	}
	return "", ""
}

func (s *Source) MetadataScope() string {
	scope, token := s.claim()
	if token == "" {
		return ""
	}
	return scope
}

func (*Source) Capabilities() core.MetadataCaps {
	return core.MetadataCaps{Shows: true, EpisodeOrders: []string{core.OrderAired}}
}

func (*Source) Search(context.Context, core.MetadataSearch) ([]core.MetadataHit, error) {
	return nil, core.ErrUnsupported
}

func (*Source) Images(context.Context, core.ProviderRef) (core.Artwork, error) {
	return core.Artwork{}, core.ErrUnsupported
}

func (*Source) Person(context.Context, core.ProviderRef) (*core.Person, error) {
	return nil, core.ErrUnsupported
}

func (*Source) Lists(context.Context, core.ListKind, core.MediaType, int) ([]core.MetadataHit, error) {
	return nil, core.ErrUnsupported
}

func plexRef(guid string, typ core.MediaType) core.ProviderRef {
	return core.ProviderRef{Source: core.MetadataPlex, ID: guid, Type: typ}
}

func refPath(ref core.ProviderRef, typ core.MediaType) string {
	id, kind := guidHex(ref.ID)
	if ref.Source != core.MetadataPlex || ref.Type != typ || id == "" || kind != string(typ) {
		return ""
	}
	if _, err := hex.DecodeString(id); err != nil {
		return ""
	}
	return "/library/metadata/" + id
}

func plexExternalIDs(item providerItem) (core.IDs, error) {
	var ids core.IDs
	if len(item.GUIDs) == 0 {
		return ids, nil
	}
	var guids []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(item.GUIDs, &guids); err != nil {
		return ids, plexprovider.ErrInvalidPage
	}
	for _, entry := range guids {
		source, value, ok := strings.Cut(entry.ID, "://")
		if !ok {
			continue
		}
		switch source {
		case "tmdb", "tvdb":
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n <= 0 {
				continue
			}
			dst := &ids.TMDB
			if source == "tvdb" {
				dst = &ids.TVDB
			}
			if *dst != 0 && *dst != n {
				return ids, core.ErrMetadataIdentity
			}
			*dst = n
		case "imdb":
			if !strings.HasPrefix(value, "tt") {
				continue
			}
			if ids.IMDB != "" && ids.IMDB != value {
				return ids, core.ErrMetadataIdentity
			}
			ids.IMDB = value
		}
	}
	return ids, nil
}

func positiveID(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func (s *Source) FindByExternal(ctx context.Context, ids core.IDs, typ core.MediaType) ([]core.ProviderRef, error) {
	if typ != core.TypeShow {
		return nil, core.ErrUnsupported
	}
	for _, id := range []struct{ scheme, value string }{
		{"tmdb", positiveID(ids.TMDB)}, {"tvdb", positiveID(ids.TVDB)}, {"imdb", ids.IMDB},
	} {
		if id.value == "" {
			continue
		}
		q := url.Values{"type": {"2"}, "guid": {id.scheme + "://" + id.value}, "includeGuids": {"1"}}
		items, err := s.pages(ctx, "/library/metadata/matches", q)
		if err != nil {
			return nil, err
		}
		var found []core.ProviderRef
		for _, item := range items {
			ref := plexRef(item.GUID, typ)
			if item.Type != string(typ) || refPath(ref, typ) == "" {
				continue
			}
			got, err := plexExternalIDs(item)
			if err != nil {
				return nil, err
			}
			if ids.TMDB > 0 && got.TMDB > 0 && ids.TMDB != got.TMDB ||
				ids.TVDB > 0 && got.TVDB > 0 && ids.TVDB != got.TVDB ||
				ids.IMDB != "" && got.IMDB != "" && ids.IMDB != got.IMDB {
				continue
			}
			if id.scheme == "tmdb" && ids.TMDB == got.TMDB ||
				id.scheme == "tvdb" && ids.TVDB == got.TVDB ||
				id.scheme == "imdb" && ids.IMDB == got.IMDB {
				found = append(found, ref)
			}
		}
		if len(found) > 0 {
			return found, nil
		}
	}
	return nil, nil
}

func (s *Source) Lookup(ctx context.Context, ref core.ProviderRef) (*core.Title, error) {
	path := refPath(ref, core.TypeShow)
	if path == "" {
		return nil, core.ErrNotFound
	}
	items, err := s.pages(ctx, path, url.Values{"includeGuids": {"1"}})
	if err != nil {
		return nil, err
	}
	if len(items) != 1 || items[0].GUID != ref.ID || items[0].Type != string(core.TypeShow) || items[0].Title == "" {
		return nil, core.ErrNotFound
	}
	item := items[0]
	ids, err := plexExternalIDs(item)
	if err != nil {
		return nil, err
	}
	return &core.Title{Type: core.TypeShow, IDs: ids, Title: item.Title, Summary: item.Summary, Tagline: item.Tagline,
		PosterPath:   allowedPlexImage(absURL(s.client.o.BaseURL, item.Thumb)),
		BackdropPath: allowedPlexImage(absURL(s.client.o.BaseURL, item.Art))}, nil
}

func (s *Source) Seasons(ctx context.Context, ref core.ProviderRef, order core.EpisodeOrder) ([]core.SeasonSummary, error) {
	path := refPath(ref, core.TypeShow)
	if order.Source != core.MetadataPlex || order.Kind != core.OrderAired || path == "" {
		return nil, core.ErrUnsupported
	}
	items, err := s.pages(ctx, path+"/children", url.Values{"includeGuids": {"1"}})
	if err != nil {
		return nil, err
	}
	out := make([]core.SeasonSummary, 0, len(items))
	seen := map[int]bool{}
	for _, item := range items {
		season := plexRef(item.GUID, core.TypeSeason)
		if item.Type != string(core.TypeSeason) || refPath(season, core.TypeSeason) == "" ||
			item.Index == nil || *item.Index < 0 || seen[*item.Index] ||
			item.ParentGUID != "" && item.ParentGUID != ref.ID {
			return nil, plexprovider.ErrInvalidPage
		}
		seen[*item.Index] = true
		count := max(item.LeafCount, item.ChildCount)
		if count == 0 {
			// A children response can omit counts. Do not hide a listed
			// season until its episode page actually proves it empty.
			count = -1
		}
		out = append(out, core.SeasonSummary{Ref: season, Season: *item.Index, Title: item.Title,
			Summary: item.Summary, PosterPath: allowedPlexImage(absURL(s.client.o.BaseURL, item.Thumb)),
			AirDate: item.OriginallyAvailableAt, EpisodeCount: count})
	}
	return out, nil
}

func (s *Source) Episodes(ctx context.Context, ref core.ProviderRef, order core.EpisodeOrder, number int) ([]core.EpisodeDetail, error) {
	seasons, err := s.Seasons(ctx, ref, order)
	if err != nil {
		return nil, err
	}
	for _, season := range seasons {
		if season.Season == number {
			return s.EpisodesForSeason(ctx, ref, order, season)
		}
	}
	return nil, core.ErrNotFound
}

func (s *Source) EpisodesForSeason(ctx context.Context, show core.ProviderRef, order core.EpisodeOrder, season core.SeasonSummary) ([]core.EpisodeDetail, error) {
	path := refPath(season.Ref, core.TypeSeason)
	if order.Source != core.MetadataPlex || order.Kind != core.OrderAired || path == "" || refPath(show, core.TypeShow) == "" {
		return nil, core.ErrUnsupported
	}
	items, err := s.pages(ctx, path+"/children", url.Values{"includeGuids": {"1"}})
	if err != nil {
		return nil, err
	}
	out := make([]core.EpisodeDetail, 0, len(items))
	seen := map[int]bool{}
	for _, item := range items {
		ref := plexRef(item.GUID, core.TypeEpisode)
		if item.Type != string(core.TypeEpisode) || refPath(ref, core.TypeEpisode) == "" ||
			item.Index == nil || *item.Index < 0 || seen[*item.Index] ||
			item.ParentIndex != nil && *item.ParentIndex != season.Season ||
			item.ParentGUID != "" && item.ParentGUID != season.Ref.ID ||
			item.GrandparentGUID != "" && item.GrandparentGUID != show.ID {
			return nil, plexprovider.ErrInvalidPage
		}
		ids, err := plexExternalIDs(item)
		if err != nil {
			return nil, err
		}
		seen[*item.Index] = true
		out = append(out, core.EpisodeDetail{Ref: ref, IDs: ids, Season: season.Season, Episode: *item.Index,
			AirDate: item.OriginallyAvailableAt, Title: item.Title, Summary: item.Summary,
			StillPath: allowedPlexImage(absURL(s.client.o.BaseURL, item.Thumb)), RuntimeMinutes: item.Duration / 60000})
	}
	return out, nil
}

func (s *Source) pages(ctx context.Context, path string, q url.Values) ([]providerItem, error) {
	const maxItems = 10000
	scope, token := s.claim()
	if scope == "" || token == "" {
		return nil, core.ErrNotAvailable
	}
	var all []providerItem
	total := 0
	seen := map[string]bool{}
	for len(all) < maxItems {
		if s.MetadataScope() != scope || s.client.brk.Open() {
			return nil, core.ErrNotAvailable
		}
		q.Set("X-Plex-Container-Start", strconv.Itoa(len(all)))
		q.Set("X-Plex-Container-Size", strconv.Itoa(pageSize))
		page, size, err := s.client.getPageWithToken(ctx, path, q, len(all), token)
		if err != nil {
			return nil, err
		}
		if size > 0 {
			if total != 0 && total != size {
				return nil, plexprovider.ErrInvalidPage
			}
			total = size
		}
		end := len(all) + len(page)
		if end > maxItems || total > maxItems || total > 0 && (end > total || end < total && len(page) == 0) {
			return nil, plexprovider.ErrInvalidPage
		}
		for _, item := range page {
			if item.GUID == "" || seen[item.GUID] {
				return nil, plexprovider.ErrInvalidPage
			}
			seen[item.GUID] = true
		}
		all = append(all, page...)
		if total > 0 && end == total || total == 0 && len(page) < pageSize {
			if s.MetadataScope() != scope {
				return nil, core.ErrNotAvailable
			}
			return all, nil
		}
	}
	return nil, plexprovider.ErrInvalidPage
}
