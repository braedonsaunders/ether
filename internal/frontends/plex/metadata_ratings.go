package plex

import (
	"context"
	"math"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const tmdbRatingImage = "themoviedb://image.rating"

func (s *Server) projectRatings(ctx context.Context, pr *Request, title *frontend.Title, m *model.Metadata, overlay []frontend.MetadataRating, detail bool) {
	var settings frontend.DiscoveryRatingsSettings
	var badges []frontend.DiscoveryRatingBadge
	d := s.discovery()
	if d != nil && d.Ratings != nil && pr.User != nil &&
		(title.Type == frontend.TypeMovie || title.Type == frontend.TypeShow) && s.titleAllowed(ctx, pr.User, title) {
		cfg, err := d.Ratings.Settings(ctx)
		if err == nil && cfg.Enabled {
			if cached, err := d.Ratings.Cached(ctx, title); err == nil {
				settings, badges = cfg, cached
				d.Ratings.Queue(*title)
			}
		}
	}

	for _, score := range overlay {
		if !validRating(score.Image, score.Value) {
			continue
		}
		switch score.Type {
		case "critic":
			if m.RatingImage == "" {
				m.Rating, m.RatingImage = score.Value, score.Image
			}
		case "audience":
			if m.AudienceRatingImage == "" || (m.AudienceRatingImage == tmdbRatingImage && score.Image != tmdbRatingImage) {
				m.AudienceRating, m.AudienceRatingImage = score.Value, score.Image
			}
		}
	}

	if settings.Enabled {
		selectPlexRating(title, badges, settings.Critic, settings.Missing, &m.Rating, &m.RatingImage)
		selectPlexRating(title, badges, settings.Audience, settings.Missing, &m.AudienceRating, &m.AudienceRatingImage)
	}

	// Keep the legacy compact form when a listing only has the catalogue score.
	if !detail && !settings.Enabled && len(overlay) == 0 && m.RatingImage == "" && (m.AudienceRatingImage == "" || m.AudienceRatingImage == tmdbRatingImage) {
		return
	}
	addPlexRating(m, "critic", m.RatingImage, m.Rating)
	addPlexRating(m, "audience", m.AudienceRatingImage, m.AudienceRating)
	for _, score := range overlay {
		if (score.Type == "critic" && settings.Critic != "none") || (score.Type == "audience" && settings.Audience != "none") {
			addPlexRating(m, score.Type, score.Image, score.Value)
		}
	}
	for _, badge := range badges {
		kind := "audience"
		if badge.Source == "tomatoes" || badge.Source == settings.Critic {
			kind = "critic"
		}
		if (kind == "critic" && settings.Critic != "none") || (kind == "audience" && settings.Audience != "none") {
			addPlexRating(m, kind, badge.Image, badge.Value)
		}
	}
	if m.AudienceRatingImage != "" && title.Rating > 0 {
		addPlexRating(m, "audience", tmdbRatingImage, math.Round(title.Rating*10)/10)
	}
}

func selectPlexRating(title *frontend.Title, badges []frontend.DiscoveryRatingBadge, source, missing string, value *float64, image *string) {
	if source == "" {
		return
	}
	for _, badge := range badges {
		if badge.Source == source && validRating(badge.Image, badge.Value) {
			*value, *image = badge.Value, badge.Image
			return
		}
	}
	switch {
	case source == "none" || missing == "none":
		*value, *image = 0, ""
	case missing == "tmdb":
		*value, *image = 0, ""
		if title.VoteCount > 0 && title.Rating > 0 && title.Rating <= 10 {
			*value, *image = math.Round(title.Rating*10)/10, tmdbRatingImage
		}
	}
}

func validRating(image string, value float64) bool {
	return image != "" && value >= 0 && value <= 10
}

func addPlexRating(m *model.Metadata, kind, image string, value float64) {
	if !validRating(image, value) {
		return
	}
	source, _, _ := strings.Cut(image, "://")
	if slices.ContainsFunc(m.Rating_, func(other model.RatingTag) bool {
		otherSource, _, _ := strings.Cut(other.Image, "://")
		return other.Type == kind && source == otherSource
	}) {
		return
	}
	m.Rating_ = append(m.Rating_, model.RatingTag{Image: image, Type: kind, Value: value})
}
