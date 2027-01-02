package app

import (
	"context"
	"errors"
	"hash/fnv"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	wideArtTitles  = 4096
	wideArtThumbs  = 32 // languages per title
	wideArtFresh   = 30 * time.Minute
	wideArtRefused = 10 * time.Minute
)

// wideArt is what Fanart.tv answered about its wide pictures with the title on
// them, for films and shows whose wide card or hero somebody's app has asked
// for. Nothing is read ahead and no list waits: the first picture asks, a few
// workers fetch, and the card's address changes when the answer is in. An old
// answer stays in use while a new one is fetched, so the address holds still.
type wideArt struct {
	app   *App
	queue atomic.Pointer[artworkservice.VariantsQueue]

	mu     sync.Mutex
	titles *lru.Cache[core.RatingKey, wideArtAnswer]
}

type wideArtAnswer struct {
	thumbs []core.ArtworkImageFile
	until  time.Time
}

func newWideArt(a *App) *wideArt {
	return &wideArt{app: a, titles: lru.New(lru.Options[core.RatingKey, wideArtAnswer]{MaxEntries: wideArtTitles})}
}

// start runs the workers until ctx ends; wait joins them.
func (w *wideArt) start(ctx context.Context) (wait func()) {
	queue := artworkservice.NewVariantsQueue(ctx, func(t *core.Title, _ string) (*frontend.ArtworkImages, bool) {
		answer, ok := w.answer(t.Key)
		return nil, ok && time.Now().Before(answer.until)
	}, func(ctx context.Context, t *core.Title, _ string) (*frontend.ArtworkImages, error) {
		w.fetch(ctx, t)
		return nil, nil
	})
	w.queue.Store(queue)
	return queue.Wait
}

// source is Fanart.tv when it has a key and t is a film or a show.
func (w *wideArt) source(t *core.Title) core.MetadataSource {
	if w == nil || t == nil || t.Type != core.TypeMovie && t.Type != core.TypeShow ||
		w.app.catalog == nil || w.app.catalog.MetadataSources() == nil {
		return nil
	}
	source := w.app.catalog.MetadataSources().Get(core.MetadataFanart)
	if source == nil || !source.Configured() {
		return nil
	}
	return source
}

func (w *wideArt) answer(key core.RatingKey) (wideArtAnswer, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.titles.Get(key)
}

func (w *wideArt) fetch(ctx context.Context, t *core.Title) {
	source := w.source(t)
	if source == nil {
		return
	}
	ref, err := w.app.catalog.TitleSourceRef(ctx, t, source)
	var images core.Artwork
	if err == nil {
		images, err = source.Images(ctx, ref)
	}
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return // shutting down
	}
	old, _ := w.answer(t.Key)
	next := wideArtAnswer{thumbs: titledThumbs(images.Thumbs), until: time.Now().Add(wideArtFresh)}
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		// Refused, too many requests or unreachable: keep what there was
		// and ask again later.
		next = wideArtAnswer{thumbs: old.thumbs, until: time.Now().Add(wideArtRefused)}
	}
	w.mu.Lock()
	w.titles.Add(t.Key, next)
	w.mu.Unlock()
}

// titledThumbs keeps what a card can pick: only a picture with a language has
// the title on it, and the source puts the most liked of each language first.
func titledThumbs(thumbs []core.ArtworkImageFile) []core.ArtworkImageFile {
	var out []core.ArtworkImageFile
	for _, thumb := range thumbs {
		if thumb.ISO639 != "" && len(out) < wideArtThumbs &&
			!slices.ContainsFunc(out, func(kept core.ArtworkImageFile) bool { return kept.ISO639 == thumb.ISO639 }) {
			out = append(out, thumb)
		}
	}
	return out
}

// read gives the pictures answered for t, for a card that is being drawn now.
// pending means an answer is still to come. Work nobody is waiting on asks
// nothing.
func (w *wideArt) read(ctx context.Context, t *core.Title) (thumbs []core.ArtworkImageFile, pending bool) {
	if w.source(t) == nil {
		return nil, false
	}
	answer, answered := w.answer(t.Key)
	if queue := w.queue.Load(); queue != nil && !artwork.IsCachedArtworkOnly(ctx) {
		queue.Get(t, "")
		pending = !answered
	}
	return answer.thumbs, pending
}

// version names the answer in the address of a wide card, so that an app does
// not keep a card drawn before it. It is empty without Fanart.tv.
func (w *wideArt) version(t *core.Title) string {
	if w.source(t) == nil {
		return ""
	}
	answer, _ := w.answer(t.Key)
	if len(answer.thumbs) == 0 {
		return "0"
	}
	h := fnv.New32a()
	for _, thumb := range answer.thumbs {
		_, _ = h.Write([]byte(thumb.FilePath + "\x00" + thumb.ISO639 + "\x00"))
	}
	return strconv.FormatUint(uint64(h.Sum32()), 16)
}
