package plex

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type posterRatingQueue interface {
	NeedsPosterRating(context.Context, *frontend.Title) bool
	QueuePosterRating(frontend.Title) bool
}

type posterAwardQueue interface {
	NeedsPosterAward(context.Context, *frontend.Title, bool) bool
	QueuePosterAward(frontend.Title) bool
}

type posterRatingPageKey struct{}

const posterRatingsPerPage = 4

// Home can paint more cards than it sends. Collect candidates during artwork
// selection, then submit only posters in the final response.
type posterRatingPage struct {
	queue      posterRatingQueue
	candidates map[string]*frontend.Title
	remaining  int
	awardQueue posterAwardQueue
	awards     map[posterAwardRef]posterAwardCandidate
}

func (s *Server) withPosterRatingPage(ctx context.Context) (context.Context, *posterRatingPage) {
	if d := s.discovery(); d != nil && d.Ratings != nil {
		if queue, ok := d.Overlays.(posterRatingQueue); ok {
			page := &posterRatingPage{queue: queue, remaining: posterRatingsPerPage}
			page.awardQueue, _ = d.Overlays.(posterAwardQueue)
			return context.WithValue(ctx, posterRatingPageKey{}, page), page
		}
	}
	return ctx, nil
}

type posterAwardTitle struct {
	key frontend.RatingKey
	typ frontend.MediaType
	ids frontend.IDs
}

type posterAwardCandidate struct {
	title  posterAwardTitle
	needed bool
}

type posterAwardRef struct {
	key, design string
	wide        bool
}

func notePosterAwards(ctx context.Context, title *frontend.Title, key, poster, wide string) {
	page, _ := ctx.Value(posterRatingPageKey{}).(*posterRatingPage)
	if page == nil || page.awardQueue == nil || (poster == "" && wide == "") {
		return
	}
	if page.awards == nil {
		page.awards = make(map[posterAwardRef]posterAwardCandidate)
	}
	for _, ref := range [...]posterAwardRef{{key: key, design: poster}, {key: key, design: wide, wide: true}} {
		if _, checked := page.awards[ref]; checked || ref.design == "" {
			continue
		}
		page.awards[ref] = posterAwardCandidate{
			title:  posterAwardTitle{key: title.Key, typ: title.Type, ids: title.IDs},
			needed: page.awardQueue.NeedsPosterAward(ctx, title, ref.wide),
		}
	}
}

// Keep only titles whose designed artwork made it onto the screen.
func (p *posterRatingPage) awardBatch(rows []model.Hub) *posterAwardBatch {
	if p == nil || len(p.awards) == 0 {
		return nil
	}
	b := &posterAwardBatch{queue: p.awardQueue}
	seen := make(map[frontend.RatingKey]bool)
	for _, row := range rows {
		for _, item := range row.Metadata {
			var a posterAwardCandidate
			poster, query, _ := strings.Cut(item.Thumb, "?")
			if !strings.Contains(query, wideCardImageParam+"=") {
				a = p.awards[posterAwardRef{key: item.RatingKey, design: poster}]
			}
			if !a.needed && (strings.Contains(query, wideDesignParam+"=") || strings.Contains(item.Art, wideDesignParam+"=")) {
				a = p.awards[posterAwardRef{key: item.RatingKey, design: item.WideCardVersion, wide: true}]
			}
			if a.needed && !seen[a.title.key] {
				b.pending = append(b.pending, a.title)
				seen[a.title.key] = true
			}
		}
	}
	if len(b.pending) == 0 {
		return nil
	}
	b.bytes = 80 * int64(cap(b.pending))
	return b
}

type posterAwardBatch struct {
	queue   posterAwardQueue
	bytes   int64
	mu      sync.Mutex
	pending []posterAwardTitle
}

func (b *posterAwardBatch) submit() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = slices.DeleteFunc(b.pending, func(title posterAwardTitle) bool {
		return b.queue.QueuePosterAward(frontend.Title{Key: title.key, Type: title.typ, IDs: title.ids})
	})
}

func notePosterRating(ctx context.Context, title *frontend.Title, key string) {
	page, _ := ctx.Value(posterRatingPageKey{}).(*posterRatingPage)
	if page == nil || page.candidates[key] != nil || !page.queue.NeedsPosterRating(ctx, title) {
		return
	}
	if page.candidates == nil {
		page.candidates = make(map[string]*frontend.Title)
	}
	page.candidates[key] = title
}

func (p *posterRatingPage) submit(items []model.Metadata) {
	if p == nil || len(p.candidates) == 0 {
		return
	}
	for _, item := range items {
		if p.remaining == 0 {
			return
		}
		if title := p.candidates[item.RatingKey]; title != nil && item.Thumb != "" {
			delete(p.candidates, item.RatingKey)
			if p.queue.QueuePosterRating(*title) {
				p.remaining--
			}
		}
	}
}
