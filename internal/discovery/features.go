// Package discovery owns shared discovery enrichment and its bounded worker.
package discovery

import (
	"context"
	"sync"
	"time"
	"unsafe"

	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/llm"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/ratings"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

// Features is optional. Viewers use these features through ordinary
// Plex metadata, Home, search and continue-watching endpoints.
type Features struct {
	Watchlist *watchlist.Service
	Ratings   *ratings.Service
	Overlays  *overlays.Service
	Personal  *personalize.Discovery
	LLM       *llm.Service
	Localize  func(context.Context, *core.Title, string) (*core.Title, error)
	// OverviewTranslate is optional. detail is true only when a viewer opened
	// the item. A library row passes false and must not call a model.
	OverviewTranslate func(ctx context.Context, t *core.Title, lang string, detail bool) (summary, tagline string, ok bool)
	// CanLocalize skips titles with no configured localization provider.
	CanLocalize  func(*core.Title) bool
	once         sync.Once
	mu           sync.Mutex
	queue        chan discoveryJob
	cache        *lru.Cache[discoveryKey, discoveryEntry]
	pending      map[discoveryKey]bool
	cacheBudget  int64
	pendingBytes int64
}

type discoveryJob struct {
	key   discoveryKey
	recap *discoveryRecap
}

type discoveryRecap struct {
	user  core.User
	state core.State
}

type discoveryEntry struct {
	text  *localizedFields
	recap string
	at    time.Time
}

// Cache only presentation fields. Identity and other catalogue fields always
// come from the current title.
type localizedFields struct {
	title, summary, tagline, poster, backdrop, logo      string
	summaryLang, taglineLang, titledBackdrop, titledLang string
}

func localizationFields(t *core.Title) localizedFields {
	return localizedFields{
		t.Title, t.Summary, t.Tagline, t.PosterPath, t.BackdropPath, t.LogoPath,
		t.SummaryLanguage, t.TaglineLanguage, t.TitledBackdropPath, t.TitledBackdropLanguage,
	}
}

type discoveryKey struct {
	item, show       core.RatingKey
	ids, showIDs     core.IDs
	mediaType        core.MediaType
	order            core.EpisodeOrder
	updated          time.Time
	locale, original string
	season, episode  int
	fields           localizedFields
	recap            bool
	user, hour       int64
}

// A large Home may request more than a thousand localized titles at once.
// Keep a small baseline on low-memory hosts and let free memory expand it.
const (
	discoveryQueueJobs = 2048
	discoveryMinBytes  = 4 << 20
	discoveryMaxBytes  = 64 << 20
	discoveryRefresh   = 6 * time.Hour
)

func (d *Features) init() {
	d.once.Do(func() {
		d.queue = make(chan discoveryJob, discoveryQueueJobs)
		d.cache = lru.New(lru.Options[discoveryKey, discoveryEntry]{Cost: discoveryEntryBytes})
		d.pending = map[discoveryKey]bool{}
		d.cacheBudget = discoveryMinBytes
	})
}

func (d *Features) cached(job discoveryJob, enqueue bool) (discoveryEntry, bool) {
	d.init()
	d.mu.Lock()
	defer d.mu.Unlock()
	v, known := d.cache.Get(job.key)
	if !enqueue || known && time.Since(v.at) < discoveryRefresh {
		return v, false
	}
	size := job.bytes()
	enqueued := d.pending[job.key]
	if !enqueued && size > d.cacheBudget/2 {
		return v, false
	}
	if !enqueued && d.pendingBytes+size <= d.cacheBudget/2 {
		select {
		case d.queue <- job:
			d.pending[job.key] = true
			d.pendingBytes += size
		default:
		}
	}
	// Retry a full queue on a later page without publishing a different image.
	return v, v.text == nil
}

// Run is the sole metadata background worker, bounded and stopped with the app.
func (d *Features) Run(ctx context.Context) {
	if d == nil {
		return
	}
	d.init()
	memory := hoststat.NewCacheMemory()
	refreshBudget := func() {
		_, headroom := memory.Budget()
		d.mu.Lock()
		defer d.mu.Unlock()
		d.cacheBudget = min(discoveryMaxBytes, max(discoveryMinBytes, headroom/64))
		d.trim()
		for d.pendingBytes > d.cacheBudget/2 && len(d.queue) > 0 {
			job := <-d.queue
			delete(d.pending, job.key)
			d.pendingBytes -= job.bytes()
		}
	}
	refreshBudget()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refreshBudget()
		case job := <-d.queue:
			d.localizeJob(ctx, job)
		}
	}
}

func (d *Features) localizeJob(ctx context.Context, job discoveryJob) {
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var v discoveryEntry
	var err error
	if job.recap != nil {
		v.recap, err = d.LLM.SeasonRecap(bounded, &job.recap.user, job.key.item, job.recap.state)
	} else {
		base := job.key.title()
		var t *core.Title
		t, err = d.Localize(bounded, &base, job.key.locale)
		if t != nil {
			fields := localizationFields(t)
			v.text = &fields
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.pending, job.key)
	d.pendingBytes -= job.bytes()
	v.at = time.Now()
	if err != nil || discoveryEntryBytes(job.key, v) > d.cacheBudget {
		// Keep the last localized picture if its refresh fails.
		v, _ = d.cache.Peek(job.key)
		v.at = time.Now().Add(-discoveryRefresh + 5*time.Minute)
	}
	d.store(job.key, v)
}

// store and trim run under d.mu. Count the input strings as well as the result.
func (d *Features) store(key discoveryKey, v discoveryEntry) {
	if discoveryEntryBytes(key, v) <= d.cacheBudget {
		d.cache.Add(key, v)
		d.trim()
	}
}

func (d *Features) trim() {
	for d.cache.Cost() > d.cacheBudget {
		oldest, _, _ := d.cache.Oldest()
		d.cache.Remove(oldest)
	}
}

// CachedLocalized queues localization without delaying catalogue enumeration.
func (d *Features) CachedLocalized(t *core.Title, lang string) *core.Title {
	localized, _ := d.cachedLocalized(t, lang, true)
	return localized
}

func (d *Features) cachedLocalized(t *core.Title, lang string, enqueue bool) (*core.Title, bool) {
	lang = selection.Locale(lang)
	if t == nil || lang == "" || d.Localize == nil || (d.CanLocalize != nil && !d.CanLocalize(t)) {
		return nil, false
	}
	key := discoveryKey{
		item: t.Key, show: t.ShowKey, ids: t.IDs, showIDs: t.ShowIDs,
		mediaType: t.Type, order: t.EpisodeOrder, updated: t.UpdatedAt.UTC(),
		locale: lang, original: t.Language, season: t.Season, episode: t.Episode,
		fields: localizationFields(t),
	}
	entry, pending := d.cached(discoveryJob{key: key}, enqueue)
	if entry.text == nil {
		return nil, pending
	}
	fields := entry.text
	out := *t
	out.Title, out.Summary, out.Tagline = fields.title, fields.summary, fields.tagline
	out.PosterPath, out.BackdropPath, out.LogoPath = fields.poster, fields.backdrop, fields.logo
	out.SummaryLanguage, out.TaglineLanguage = fields.summaryLang, fields.taglineLang
	out.TitledBackdropPath, out.TitledBackdropLanguage = fields.titledBackdrop, fields.titledLang
	return &out, false
}

func (d *Features) CachedRecap(user *core.User, t *core.Title, state core.State, now time.Time) string {
	key := discoveryKey{recap: true, user: user.ID, item: t.Key, hour: now.Unix() / 3600}
	entry, _ := d.cached(discoveryJob{key: key, recap: &discoveryRecap{user: core.User{ID: user.ID, MaxContentRating: user.MaxContentRating}, state: state}}, true)
	return entry.recap
}

func (k discoveryKey) title() core.Title {
	f := k.fields
	return core.Title{
		Key: k.item, ShowKey: k.show, IDs: k.ids, ShowIDs: k.showIDs, Type: k.mediaType,
		EpisodeOrder: k.order, UpdatedAt: k.updated, Language: k.original, Season: k.season, Episode: k.episode,
		Title: f.title, Summary: f.summary, Tagline: f.tagline, PosterPath: f.poster, BackdropPath: f.backdrop, LogoPath: f.logo,
		SummaryLanguage: f.summaryLang, TaglineLanguage: f.taglineLang,
		TitledBackdropPath: f.titledBackdrop, TitledBackdropLanguage: f.titledLang,
	}
}

func (f localizedFields) bytes() int64 {
	return int64(len(f.title) + len(f.summary) + len(f.tagline) + len(f.poster) + len(f.backdrop) + len(f.logo) +
		len(f.summaryLang) + len(f.taglineLang) + len(f.titledBackdrop) + len(f.titledLang))
}

func (k discoveryKey) bytes() int64 {
	// Allow for the map and LRU entry as well as the retained strings.
	return int64(unsafe.Sizeof(k)) + 256 + k.fields.bytes() + int64(len(k.locale)+len(k.original)+
		len(k.ids.IMDB)+len(k.showIDs.IMDB)+len(k.mediaType)+len(k.order.Source)+len(k.order.Kind))
}

func (j discoveryJob) bytes() int64 {
	size := j.key.bytes()
	if j.recap != nil {
		size += int64(unsafe.Sizeof(*j.recap)) + int64(len(j.recap.user.MaxContentRating))
	}
	return size
}

func discoveryEntryBytes(key discoveryKey, v discoveryEntry) int64 {
	size := key.bytes() + int64(unsafe.Sizeof(v)) + int64(len(v.recap))
	if v.text != nil {
		size += int64(unsafe.Sizeof(*v.text)) + v.text.bytes()
	}
	return size
}
