package plex

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/go-chi/chi/v5"
)

const discoveryArtworkTokenPrefix = "dp-"

func discoveryArtworkElement(kind string) (element, code string) {
	switch kind {
	case "backdrop":
		return "art", "b"
	case "logo":
		return "clearLogo", "l"
	default:
		return "thumb", "p"
	}
}

func discoveryElementMatchesKind(element, kind string) bool {
	switch kind {
	case "backdrop":
		return element == "art" || element == "background"
	case "logo":
		return element == "clearLogo" || element == "logo"
	case "", "poster":
		return element == "thumb" || element == "poster"
	default:
		return false
	}
}

// encodeDiscoveryArtworkToken packs version, kind, and language into an opaque
// URL-safe token so Plex artwork URLs keep the PMS /library/metadata/{id}/{element}/{token}
// shape with no query string.
func encodeDiscoveryArtworkToken(version, kind, lang string) string {
	_, code := discoveryArtworkElement(kind)
	version = strings.ReplaceAll(version, "\x00", "")
	lang = strings.ReplaceAll(lang, "\x00", "")
	payload := "v1\x00" + code + "\x00" + version + "\x00" + lang
	return discoveryArtworkTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(payload))
}

func decodeDiscoveryArtworkToken(token string) (version, kind, lang string, ok bool) {
	encoded, hasPrefix := strings.CutPrefix(token, discoveryArtworkTokenPrefix)
	if !hasPrefix || encoded == "" {
		return "", "", "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != encoded {
		return "", "", "", false
	}
	parts := strings.Split(string(raw), "\x00")
	if len(parts) != 4 || parts[0] != "v1" || parts[2] == "" {
		return "", "", "", false
	}
	switch parts[1] {
	case "p":
		kind = "poster"
	case "b":
		kind = "backdrop"
	case "l":
		kind = "logo"
	default:
		return "", "", "", false
	}
	return parts[2], kind, parts[3], true
}

func discoveryArtworkURL(key frontend.RatingKey, kind, version, lang string) string {
	element, _ := discoveryArtworkElement(kind)
	return "/library/metadata/" + key.String() + "/" + element + "/" + encodeDiscoveryArtworkToken(version, kind, lang)
}

// DiscoveryFeatures is the shared discovery contract adapted by Plex.
type DiscoveryFeatures = frontend.DiscoveryFeatures

func (s *Server) discoveryHubs(ctx context.Context, pr *Request, limit int) []hubSpec {
	return s.discoveryHubsFor(ctx, pr, limit, false, s.visibilityCtx(ctx))
}

func (s *Server) discoveryHubsFor(ctx context.Context, pr *Request, limit int, section bool, vis frontend.Visibility) []hubSpec {
	d := s.discovery()
	if d == nil || pr.User == nil {
		return nil
	}
	var out []hubSpec
	add := func(purpose frontend.RowPurpose, load func(context.Context, *frontend.User, int) ([]frontend.Hub, error)) {
		var hubs []frontend.Hub
		selector := s.exp().NewDiscoverySelection(frontend.DiscoverySelectionOptions{Visibility: vis, Unrestricted: func(u *frontend.User) bool { return !s.viewerRestricted(u) }})
		rows := selector.Load(ctx, pr.User, limit, func(ctx context.Context, fetch int) []frontend.DiscoveryCandidate {
			hubs, _ = load(ctx, pr.User, fetch)
			candidates := make([]frontend.DiscoveryCandidate, len(hubs))
			for i, hub := range hubs {
				candidates[i] = frontend.DiscoveryCandidate{Index: i, Purpose: purpose, Items: hub.Items}
			}
			return candidates
		})
		for _, row := range rows {
			h := hubs[row.Index]
			h.Items = row.Items
			out = append(out, hubSpec{Hub: h})
		}
	}
	if !section && d.HomeAvailability != nil {
		add(frontend.RowRecommendation, d.HomeAvailability)
	}
	if d.Watchlist != nil {
		add(frontend.RowWatchlist, func(ctx context.Context, viewer *frontend.User, limit int) ([]frontend.Hub, error) {
			return d.Watchlist.Hubs(ctx, viewer, limit, pr.Language)
		})
	}
	if d.Personal != nil {
		load := d.Personal.Hubs
		if section {
			// Year in Review is a Home-only row. The section never renders it.
			load = func(ctx context.Context, viewer *frontend.User, limit int) ([]frontend.Hub, error) {
				hub, err := d.Personal.Rediscover(ctx, viewer, limit)
				if err != nil || len(hub.Items) == 0 {
					return nil, err
				}
				return []frontend.Hub{hub}, nil
			}
		}
		add(frontend.RowPurpose("recommendation"), load)
	}
	return out
}
func (s *Server) discoveryRemoveContinue(ctx context.Context, pr *Request, key frontend.RatingKey) error {
	if s.discovery() == nil || s.discovery().Personal == nil || pr.User == nil {
		return nil
	}
	t, e := s.catalog().Get(ctx, key)
	if e != nil {
		return e
	}
	if !s.visibleOrWatchlistTitle(ctx, pr, t) {
		return frontend.ErrNotFound
	}
	return s.discovery().Personal.RemoveContinue(ctx, pr.User.ID, key)
}

func (s *Server) decorateDiscoveryMetadata(ctx context.Context, pr *Request, t, show *frontend.Title, m *model.Metadata, allowTranslation bool) {
	d := s.discovery()
	if d == nil || t == nil || pr.User == nil || !s.titleAllowed(ctx, pr.User, t) {
		return
	}
	selected := d.SelectArtwork(ctx, pr.User, t, pr.Language)
	localized := selected.Title
	if localized != nil && localized != t {
		m.Title = localized.Title
		m.Summary = localized.Summary
		m.Tagline = localized.Tagline
	}
	if d.OverviewTranslate != nil && pr.Language != "" {
		if summary, tagline, ok := d.OverviewTranslate(ctx, t, pr.Language, allowTranslation); ok {
			if summary != "" {
				m.Summary = summary
			}
			if tagline != "" {
				m.Tagline = tagline
			}
		}
	}
	if selected.PosterVersion != "" {
		m.Thumb = discoveryArtworkURL(t.Key, "poster", selected.PosterVersion, pr.Language)
		if t.Type != frontend.TypeEpisode {
			hasPoster := false
			for i := range m.Image {
				if m.Image[i].Type == "coverPoster" {
					m.Image[i].URL = m.Thumb
					hasPoster = true
				}
			}
			if !hasPoster {
				m.Image = append(m.Image, model.Image{Alt: m.Title, Type: "coverPoster", URL: m.Thumb})
			}
		}
	}
	if selected.BackdropVersion != "" {
		m.Art = discoveryArtworkURL(t.Key, "backdrop", selected.BackdropVersion, pr.Language)
		for i := range m.Image {
			if m.Image[i].Type == "background" {
				m.Image[i].URL = m.Art
			}
		}
	}
	if (t.Type == frontend.TypeEpisode || t.Type == frontend.TypeSeason) && !selected.Enabled && d.Overlays != nil && d.Overlays.CustomPostersEnabled() {
		showKey := t.ShowKey
		if showKey == 0 {
			showKey = t.Key.Parent()
			if t.Type == frontend.TypeEpisode {
				showKey = showKey.Parent()
			}
		}
		if showKey.Kind() == frontend.KindShow && (show == nil || s.titleAllowed(ctx, pr.User, show)) {
			target := show
			if target == nil {
				target = &frontend.Title{Key: showKey, Type: frontend.TypeShow}
			}
			showSelected := d.SelectArtwork(ctx, pr.User, target, pr.Language)
			if showSelected.PosterVersion != "" {
				showThumb := discoveryArtworkURL(showKey, "poster", showSelected.PosterVersion, pr.Language)
				if t.Type == frontend.TypeEpisode {
					m.GrandparentThumb = showThumb
					for i := range m.Image {
						if m.Image[i].Type == "coverPoster" {
							m.Image[i].URL = showThumb
						}
					}
				} else {
					oldParent := m.ParentThumb
					m.ParentThumb = showThumb
					if m.Thumb == oldParent {
						m.Thumb = showThumb
					}
					for i := range m.Image {
						if m.Image[i].Type == "coverPoster" && m.Image[i].URL == oldParent {
							m.Image[i].URL = showThumb
						}
					}
				}
			}
		}
	}
	if selected.Enabled {
		hasLogo := false
		for i := range m.Image {
			m.Image[i].Alt = m.Title
			switch m.Image[i].Type {
			case "coverPoster":
				if t.Type != frontend.TypeEpisode && m.Thumb != "" {
					m.Image[i].URL = m.Thumb
				}
			case "background":
				if m.Art != "" {
					m.Image[i].URL = m.Art
				}
			case "clearLogo":
				hasLogo = true
				if selected.LogoVersion != "" {
					m.Image[i].URL = discoveryArtworkURL(t.Key, "logo", selected.LogoVersion, pr.Language)
				}
			}
		}
		if !hasLogo && selected.LogoVersion != "" {
			m.Image = append(m.Image, model.Image{Alt: m.Title, Type: "clearLogo", URL: discoveryArtworkURL(t.Key, "logo", selected.LogoVersion, pr.Language)})
		}
	}
	if d.LLM != nil && d.Watchlist != nil && (t.Type == frontend.TypeSeason || t.Type == frontend.TypeEpisode) {
		if d.Watchlist.RecapsEnabled(ctx) {
			entry := d.CachedRecap(pr.User, t, s.state(), s.now())
			if entry != "" {
				m.Summary = "Previously watched: " + entry + "\n\n" + m.Summary
			}

		}
	}
}
func (s *Server) handleDiscoveryPoster(w http.ResponseWriter, r *http.Request) {
	k, e := frontend.ParseRatingKey(chi.URLParam(r, "id"))
	if e != nil {
		writeHTTPError(w, 400)
		return
	}
	q := r.URL.Query()
	s.serveDiscoveryPoster(w, r, k, q.Get("kind"), q.Get("lang"))
}

// watchlistAllowedTitle reports whether t is on pr.User's watchlist and allowed
// by viewer policy. Watchlist shelves already exempt saved titles from
// availability gating on Home, so their posters, detail pages, children, and
// playback queues must remain reachable under the same viewer policy.
func (s *Server) watchlistAllowedTitle(ctx context.Context, pr *Request, t *frontend.Title) bool {
	if t == nil || pr == nil || pr.User == nil || pr.User.ID <= 0 || t.Adult {
		return false
	}
	d := s.discovery()
	if d == nil || d.Watchlist == nil {
		return false
	}
	checkKey := titleShow(t)
	if checkKey == 0 {
		checkKey = t.Key
	}
	ok, err := d.Watchlist.Contains(ctx, pr.User.ID, checkKey)
	if err != nil || !ok {
		return false
	}
	vis := s.visibilityCtx(ctx)
	return vis.Playable(ctx, pr.User, t) && s.plexMetaRatingAllowed(ctx, pr.User, t)
}

func (s *Server) visibleOrWatchlistTitle(ctx context.Context, pr *Request, t *frontend.Title) bool {
	if t == nil {
		return false
	}
	if s.visibleTitle(ctx, pr.User, t) {
		return true
	}
	return s.admittedTitle(t) && s.watchlistAllowedTitle(ctx, pr, t)
}

func (s *Server) visibleOrWatchlistTitles(ctx context.Context, pr *Request, ts []frontend.Title) ([]frontend.Title, bool) {
	if len(ts) == 0 {
		return nil, false
	}
	visible := s.visibleTitles(ctx, pr.User, ts)
	if len(visible) == len(ts) || pr == nil || pr.User == nil || pr.User.ID <= 0 {
		return visible, false
	}
	d := s.discovery()
	if d == nil || d.Watchlist == nil {
		return visible, false
	}
	seen := make(map[frontend.RatingKey]bool, len(visible))
	for _, t := range visible {
		seen[t.Key] = true
	}
	vis := s.visibilityCtx(ctx)
	wlCache := map[frontend.RatingKey]bool{}
	out := make([]frontend.Title, 0, len(ts))
	usedWatchlist := false
	for i := range ts {
		t := &ts[i]
		if seen[t.Key] {
			out = append(out, *t)
			continue
		}
		if t.Adult || !s.admittedTitle(t) {
			continue
		}
		checkKey := titleShow(t)
		if checkKey == 0 {
			checkKey = t.Key
		}
		inWL, cached := wlCache[checkKey]
		if !cached {
			ok, err := d.Watchlist.Contains(ctx, pr.User.ID, checkKey)
			inWL = err == nil && ok
			wlCache[checkKey] = inWL
		}
		if inWL && vis.Playable(ctx, pr.User, t) && s.plexMetaRatingAllowed(ctx, pr.User, t) {
			out = append(out, *t)
			usedWatchlist = true
		}
	}
	return out, usedWatchlist
}

// serveDiscoveryPoster also serves Plex's photo transcode wrapper. Keep the
// authenticated outer request: credentials inside an artwork URL grant nothing.
func (s *Server) serveDiscoveryPoster(w http.ResponseWriter, r *http.Request, k frontend.RatingKey, kind, lang string) {
	d := s.discovery()
	if d == nil || d.Overlays == nil {
		writeHTTPError(w, 404)
		return
	}
	ctx := kitimages.TrackCachePolicy(r.Context())
	r = r.WithContext(ctx)
	pr := FromContext(ctx)
	t, e := s.artworkTitle(ctx, k)
	if e != nil || pr.User == nil || (!s.visibleTitle(ctx, pr.User, t) && !s.watchlistAllowedTitle(ctx, pr, t)) {
		writeHTTPError(w, 404)
		return
	}
	if lang == "" {
		lang = pr.Language
	}
	t, _, e = d.PrepareArtwork(ctx, pr.User, t, lang)
	if e != nil {
		writeHTTPError(w, 404)
		return
	}
	width, height := photoDimensions(r)
	var data []byte
	var ct string
	if kind == "backdrop" && (width > 1280 || width == 0 && height > 0) {
		_, path := d.Overlays.Paths(ctx, pr.User, t, lang)
		if path == "" {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
		if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
			data, ct, e = d.RenderArtwork(ctx, pr.User, t, kind, lang)
		} else {
			svc := s.svc()
			img, err := svc.images.Get(ctx, svc.imageURL(path, tmdbSize(width)), s.now())
			e = err
			if err == nil {
				data, ct = img.Data, img.ContentType
			}
		}
	} else {
		sourceWidth := photoSourceWidth(r, t.Type == frontend.TypeEpisode || kind == "backdrop")
		if sourceWidth == 0 && height == 0 {
			sourceWidth = unsizedImageWidth(r, "poster", 500)
		} else if sourceWidth == 0 {
			sourceWidth = min(height*2, 4000)
		}
		data, ct, e = d.RenderArtworkSized(ctx, pr.User, t, kind, lang, kitimages.PosterWidthBucket(sourceWidth))
	}
	if e != nil {
		writeHTTPError(w, 404)
		return
	}
	data, ct, e = s.transformPhoto(r, data, ct)
	if e != nil {
		writeHTTPError(w, http.StatusBadGateway)
		return
	}
	w.Header().Set("Vary", "X-Plex-Token, X-Plex-Language, X-Plex-Product")
	writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
}
