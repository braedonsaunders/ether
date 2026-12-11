package plex

import (
	"bytes"
	"image"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitcaps "github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Carry the row's rank presentation when Plex refreshes a hub by its item links.
const rankedShelfParam = "etherRanked"

func shelfRanked(query url.Values, sourceRanked bool) bool {
	switch query.Get(rankedShelfParam) {
	case "0":
		return false
	case "1":
		return true
	default:
		return sourceRanked
	}
}

func markRankedShelf(h *model.Hub, wide bool) {
	h.Key = shelfPresentationURL(h.Key, rankedShelfParam)
	h.HubKey = shelfPresentationURL(h.HubKey, rankedShelfParam)
	if wide {
		markWideShelf(h)
	}
}

// Ranked shelves need a portrait fallback for clients that draw a native movie
// or show poster regardless of the requested Home look. Only clients with
// established coverArt support get the numbered landscape variant on the wire.
func rankedLandscapeCards(pr *Request) bool {
	if pr == nil {
		return true
	}
	if !supportsCoverArtDisplayImage(pr) {
		return false
	}
	switch strings.ToLower(pr.Platform) {
	case "ios", "ipados", "tvos":
		return true
	}
	switch strings.ToLower(pr.Product) {
	case "plex for ios", "plex for apple tv":
		return true
	}
	return kitcaps.AndroidMobile(frontend.ClientCaps{
		Product: pr.Product, Platform: pr.Platform, Device: pr.Device,
		Model: pr.Model, Version: pr.Version,
	})
}

func rankedMetadataOffset(pr *Request, items []model.Metadata, offset int, wide bool) bool {
	if offset < 0 || offset >= frontend.RankedRowSize || len(items) == 0 || len(items) > frontend.RankedRowSize-offset {
		return false
	}
	for _, m := range items {
		if (m.Type != "movie" && m.Type != "show") || m.RatingKey == "" {
			return false
		}
	}

	landscapeCards := rankedLandscapeCards(pr)
	for n := range items {
		m := &items[n]
		q := url.Values{"ranked": {strconv.Itoa(offset + n + 1)}, "rv": {heroPosterURL(*m)}}
		portrait := "/library/metadata/" + m.RatingKey + "/thumb?" + q.Encode()
		m.Thumb = portrait
		images := make([]model.Image, 0, len(m.Image)+2)
		for _, img := range m.Image {
			if img.Type != "coverPoster" && (!landscapeCards || img.Type != "coverArt") {
				images = append(images, img)
			}
		}
		m.Image = append(images, model.Image{Type: "coverPoster", URL: portrait})
		if landscapeCards {
			q.Set("rankshape", "wide")
			landscape := "/library/metadata/" + m.RatingKey + "/art?" + q.Encode()
			m.Image = append(m.Image, model.Image{Type: "coverArt", URL: landscape})
			if wide {
				paintRankedLandscape(m, landscape)
			}
		}
	}
	return true
}

// paintRankedLandscape fills both the legacy fields and the typed images.
func paintRankedLandscape(m *model.Metadata, landscape string) {
	m.Thumb, m.Art, m.Composite = landscape, landscape, landscape
	m.Image = setCardImage(m.Image, model.Image{Type: "background", URL: landscape, Alt: m.Title})
	m.Image = setCardImage(m.Image, model.Image{Type: "coverPoster", URL: landscape, Alt: m.Title})
}

func plainRankedArtwork(pr *Request) bool {
	return pr != nil && frontend.InfuseJellyfin(pr.Product)
}

func (s *Server) serveRankedArtwork(w http.ResponseWriter, r *http.Request, key frontend.RatingKey) {
	rank, err := strconv.Atoi(r.URL.Query().Get("ranked"))
	shape := r.URL.Query().Get("rankshape")
	wide := shape == "wide"
	if err != nil || rank < 1 || rank > frontend.RankedRowSize || (shape != "" && !wide) || (key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindShow) {
		writeHTTPError(w, 404)
		return
	}
	requestedWidth, requestedHeight := photoDimensions(r)
	if requestedWidth > 4000 {
		writeHTTPError(w, 404)
		return
	}
	// The image box is a direct signal of the requested shape. Honor it even
	// for a previously issued URL, before minSize can center-crop the rank.
	if requestedWidth > 0 && requestedHeight > 0 && requestedWidth != requestedHeight {
		wide = requestedWidth > requestedHeight
	}
	width := min(4000, photoCanvasWidth(r, wide))
	if width == 0 && !wide {
		width = unsizedImageWidth(r, "poster", 500)
	}
	art := s.getHost().Artwork
	if art == nil {
		writeHTTPError(w, 404)
		return
	}
	r = r.WithContext(kitimages.TrackCachePolicy(r.Context()))
	pr := FromContext(r.Context())
	req := frontend.ArtworkRequest{Viewer: pr.User, Item: key, Device: frontend.Device{Language: pr.Language, Product: pr.Product, Platform: pr.Platform}}
	images, complete, err := art.List(r.Context(), req)
	if err != nil || !complete {
		// Upcoming titles use collection authorization instead of the
		// released-title artwork list, including canonical Home image URLs.
		if s.serveRankedPlaceholder(w, r, key, rank, wide, width) {
			return
		}
		writeHTTPError(w, 404)
		return
	}
	// Wide cards use the authorized backdrop, never a stretched poster. A
	// missing or unavailable backdrop uses the shared poster-based wide composite.
	if wide {
		if discovery := s.discovery(); discovery != nil && discovery.Overlays != nil {
			for _, img := range images {
				if img.Kind != frontend.ImageBackdrop {
					continue
				}
				data, _, err := art.Read(r.Context(), req, img, frontend.ArtworkTransform{Width: kitimages.PosterWidthBucket(max(960, width))})
				if err != nil || !rankedBackdrop(data) {
					continue
				}
				data, ct, err := discovery.Overlays.Ranked(r.Context(), data, rank, true, width)
				if err == nil && s.writeRankedImage(w, r, data, ct) {
					return
				}
			}
		}
	}
	for _, img := range images {
		if img.Kind != frontend.ImagePoster {
			continue
		}
		data, ct, err := art.Read(r.Context(), req, frontend.RankedArtwork(img, rank, wide), frontend.ArtworkTransform{Width: width})
		if err == nil && len(data) > 0 && s.writeRankedImage(w, r, data, ct) {
			return
		}
	}

	writeHTTPError(w, 404)
}

const rankedNoCoverArtDisplayImageQuirk = "plex-no-coverart-display-image"

func supportsCoverArtDisplayImage(pr *Request) bool {
	return pr == nil || !frontend.HasQuirk(pr.Product, pr.Platform, pr.Device, pr.Model, pr.Version, rankedNoCoverArtDisplayImageQuirk)
}

// rankedDisplayImageMeta returns Meta.DisplayImage requesting wide "coverArt"
// cards for clients that read server-supplied Image[type="coverArt"] entries
// (such as Plex for iOS and Apple TV). Plex Web and desktop/HTML clients built
// on Plex's web-client bundle overwrite server Image arrays during metadata
// normalization and leave only coverPoster, so requesting coverArt causes them
// to draw blank 16:9 cards. Without Meta.DisplayImage they can use the
// row's ranked thumb.
func rankedDisplayImageMeta(pr *Request, items []model.Metadata) *model.Meta {
	if !rankedLandscapeCards(pr) {
		return nil
	}
	meta := &model.Meta{}
	seen := map[string]bool{}
	for _, item := range items {
		if !seen[item.Type] {
			seen[item.Type] = true
			meta.DisplayImage = append(meta.DisplayImage, model.DisplayImage{Type: item.Type, ImageType: "coverArt"})
		}
	}
	return meta
}

func paintRankedCollection(pr *Request, mc *model.MediaContainer, offset int, wide bool) {
	if offset >= frontend.RankedRowSize {
		mc.Metadata = nil
	} else {
		mc.Metadata = mc.Metadata[:min(len(mc.Metadata), frontend.RankedRowSize-offset)]
	}
	if !plainRankedArtwork(pr) && rankedMetadataOffset(pr, mc.Metadata, offset, wide) {
		mc.Meta = rankedDisplayImageMeta(pr, mc.Metadata)
	}
	total := frontend.RankedRowSize
	if mc.TotalSize != nil {
		total = min(total, *mc.TotalSize)
	}
	mc.Size = len(mc.Metadata)
	mc.SetPage(min(offset, total), total)
}

// serveRankedPlaceholder preserves the existing upcoming-collection artwork
// flow. rv contributes only an optional collection proof, never a fetch URL.
// Home uses canonical URLs: resolve those through the same bounded, viewer-
// authorized membership lookup as ordinary artwork.
func (s *Server) serveRankedPlaceholder(w http.ResponseWriter, r *http.Request, key frontend.RatingKey, rank int, wide bool, width int) bool {
	original, err := url.Parse(r.URL.Query().Get("rv"))
	if err != nil {
		return false
	}
	proof := original.Query().Get("collection")
	title, _, err := s.lookupPlaceholder(r.Context(), FromContext(r.Context()), key, proof)
	if err != nil || title == nil {
		return false
	}
	discovery := s.discovery()
	if discovery == nil || discovery.Overlays == nil {
		return false
	}
	if wide && title.BackdropPath != "" && s.svc().images != nil {
		img, err := s.svc().images.Get(r.Context(), s.svc().imageURL(title.BackdropPath, tmdbSize(max(1280, width))), s.now())
		if err == nil && rankedBackdrop(img.Data) {
			data, ct, err := discovery.Overlays.Ranked(r.Context(), img.Data, rank, true, width)
			if err == nil && s.writeRankedImage(w, r, data, ct) {
				return true
			}
		}
	}
	var data []byte
	if title.PosterPath != "" && s.svc().images != nil {
		image, err := s.svc().images.Get(r.Context(), s.svc().imageURL(title.PosterPath, tmdbSize(kitimages.PosterWidthBucket(width))), s.now())
		if err != nil {
			return false
		}
		data = image.Data
	} else {
		generated, _, ok, err := frontend.RenderTitlePoster(r.Context(), s.svc().generatedPosters, title, kitimages.PosterWidthBucket(width))
		if err != nil || !ok {
			return false
		}
		data = generated
	}
	data, ct, err := discovery.Overlays.Ranked(r.Context(), data, rank, wide, width)
	if err != nil {
		return false
	}
	return s.writeRankedImage(w, r, data, ct)
}

func rankedBackdrop(data []byte) bool {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && cfg.Width > cfg.Height && cfg.Height > 0
}

func (s *Server) writeRankedImage(w http.ResponseWriter, r *http.Request, data []byte, ct string) bool {
	data, ct, err := s.transformPhoto(r, data, ct)
	if err != nil {
		return false
	}
	w.Header().Add("Vary", "X-Plex-Token")
	w.Header().Add("Vary", "X-Plex-Product")
	writeArtworkBytes(w, r, data, ct, kitimages.Revalidate)
	return true
}
