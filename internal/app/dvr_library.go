package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/state"
)

// Finished Live TV recordings appear as two Ether libraries, Recorded TV
// (show, season, episode) and Recorded Movies, in every app. They are host
// kinds: Ether pushes the items and opens the files itself.
const (
	dvrLibraryPlugin = "ether.dvr"
	dvrTVKind        = "recorded-tv"
	dvrMoviesKind    = "recorded-movies"
)

func dvrKinds() []plugins.MediaKindMeta {
	tv := plugins.MediaKindMeta{
		Key:     dvrTVKind,
		Label:   "Recorded TV",
		Media:   "video",
		Library: plugins.KindLibraryDecl{Name: "Recorded TV", DateDisplay: "date"},
		Fields:  dvrFields(),
		Levels: []plugins.KindLevel{
			{Key: "show", Label: "Show", Role: "show"},
			{Key: "season", Label: "Season"},
			{Key: "episode", Label: "Episode", Role: "episode", Playable: true},
		},
		Present: core.Presentations{
			Plex:         &core.PlexPresentation{Base: "show"},
			MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "tvshows", ItemTypes: map[string]string{"show": "Series", "season": "Season", "episode": "Episode"}},
		},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title", "added", "released", "index"}, Search: true},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	movies := plugins.MediaKindMeta{
		Key:     dvrMoviesKind,
		Label:   "Recorded Movies",
		Media:   "video",
		Library: plugins.KindLibraryDecl{Name: "Recorded Movies"},
		Fields:  dvrFields(),
		Levels:  []plugins.KindLevel{{Key: "movie", Label: "Movie", Role: "item", Playable: true}},
		Present: core.Presentations{
			Plex:         &core.PlexPresentation{Base: "movie"},
			MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "movies", ItemTypes: map[string]string{"movie": "Movie"}},
		},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title", "added", "released", "year"}, Search: true},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	return []plugins.MediaKindMeta{tv, movies}
}

// dvrFields declares each recording's length in seconds, which becomes the
// item's runtime in every app.
func dvrFields() []plugins.KindField {
	return []plugins.KindField{{Key: "duration", Type: "duration", Label: "Duration"}}
}

// dvrDurationFields carries a recording's length; nil when it is unknown.
func dvrDurationFields(ms int64) map[string]json.RawMessage {
	if ms < 1000 {
		return nil
	}
	return map[string]json.RawMessage{"duration": json.RawMessage(strconv.FormatInt(ms/1000, 10))}
}

// dvrHints is what an item carries to find its file again.
type dvrHints struct {
	Path        string  `json:"path"`
	DurationSec float64 `json:"durationSec,omitempty"`
}

// dvrLibrary keeps the recordings libraries in step with the DVR store.
type dvrLibrary struct {
	a     *App
	store *dvr.Store
	// items is taken once at build: the sync runs in the background and
	// must not read App fields that tests or shutdown may clear.
	items *pluginitems.Service

	// register creates the libraries; registered records that it ran.
	register   func(context.Context)
	registered bool

	mu      sync.Mutex
	running bool
	again   bool
}

// buildDVRLibrary keeps the recordings libraries in step with the DVR store.
// The libraries are created with the first recording, not at startup: an
// empty Recorded TV row helps no one, and creating libraries while the
// frontends mount delays them. A server that already has the libraries
// registers them again at startup so their items still resolve.
func (a *App) buildDVRLibrary(ctx context.Context) {
	if a.livetv == nil || a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil || a.pluginsRT.pluginitems == nil {
		return
	}
	kinds := a.pluginsRT.kindCatalog
	root := func() string { return a.liveTVDVRSettings().Dir }
	l := &dvrLibrary{a: a, store: dvr.NewStore(a.db, nil), items: a.pluginsRT.pluginitems}
	l.register = func(ctx context.Context) {
		for _, k := range dvrKinds() {
			_, err := kinds.RegisterHostKind(ctx, adapters.HostKind{PluginID: dvrLibraryPlugin, Kind: k, Root: root, Resolve: dvrResolve})
			if err != nil {
				a.log.Warn("recordings library unavailable", "kind", k.Key, "error", err)
			}
		}
	}
	if a.libraries != nil {
		for _, k := range dvrKinds() {
			if _, err := a.libraries.ByPluginKind(ctx, dvrLibraryPlugin, k.Key); err == nil {
				l.registerOnce(ctx)
				break
			}
		}
	}
	a.livetv.SetDVRWatched(l.watched(a.state))
	a.livetv.SetDVRRecordingsChanged(l.changed)
	l.changed()
}

// registerOnce creates (or re-registers) the recordings libraries.
func (l *dvrLibrary) registerOnce(ctx context.Context) {
	l.mu.Lock()
	done := l.registered
	l.registered = true
	l.mu.Unlock()
	if !done && l.register != nil {
		l.register(ctx)
	}
}

// changed resyncs in the background; changes during a sync run it again.
func (l *dvrLibrary) changed() {
	l.mu.Lock()
	if l.running {
		l.again = true
		l.mu.Unlock()
		return
	}
	l.running = true
	l.mu.Unlock()
	accepted := l.a.background.start(func(parent context.Context) {
		for {
			ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
			more, err := l.sync(ctx)
			cancel()
			if err != nil && parent.Err() == nil {
				l.a.log.Warn("recordings library sync failed", "error", err)
			}
			l.mu.Lock()
			if parent.Err() != nil || !l.again && !more {
				l.running = false
				l.mu.Unlock()
				return
			}
			l.again = false
			l.mu.Unlock()
		}
	})
	if !accepted {
		l.mu.Lock()
		l.running = false
		l.mu.Unlock()
	}
}

func (l *dvrLibrary) sync(ctx context.Context) (bool, error) {
	pending, err := l.store.PendingProjection(ctx)
	if err != nil {
		return false, err
	}
	for _, change := range pending {
		if err := l.project(ctx, change); err != nil {
			return false, err
		}
		if err := l.store.AckProjection(ctx, change); err != nil {
			return false, err
		}
	}
	return len(pending) == dvr.ProjectionBatchSize, nil
}

func (l *dvrLibrary) project(ctx context.Context, change dvr.Projection) error {
	r := change.Recording
	kind := dvrTVKind
	if r.Programme.IsMovie() {
		kind = dvrMoviesKind
	}
	if !change.Deleted {
		l.registerOnce(ctx)
	}
	if _, err := l.items.GetKind(ctx, dvrLibraryPlugin, kind); err != nil {
		return nil // the owner deleted this library
	}
	tv, movies := dvrLibraryItems([]dvr.Recording{r})
	items := tv
	if kind == dvrMoviesKind {
		items = movies
	}
	if !change.Deleted {
		_, err := l.items.UpsertItems(ctx, dvrLibraryPlugin, kind, items)
		return err
	}
	if err := l.items.DeleteItems(ctx, dvrLibraryPlugin, kind, []string{"rec-" + r.ID}); err != nil {
		return err
	}
	// Clean up empty seasons and shows, checking for a sibling with an
	// indexed one-child read before deleting each parent.
	for i := len(tv) - 2; i >= 0; i-- {
		id := tv[i].ID
		ref := core.NewItemRef(dvrLibraryPlugin, kind, id)
		if _, _, err := l.items.GetByRef(ctx, ref); err != nil {
			continue
		}
		children, err := l.items.Children(ctx, ref, "", 1)
		if err != nil {
			return err
		}
		if len(children.Items) != 0 {
			break
		}
		if err := l.items.DeleteItems(ctx, dvrLibraryPlugin, kind, []string{id}); err != nil {
			return err
		}
	}
	return nil
}

func dvrHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func dvrArt(role, url string) []core.KindArtRef {
	if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
		return []core.KindArtRef{{Role: role, URL: url}}
	}
	return nil
}

// dvrLibraryItems maps finished recordings to library items: parents first,
// then their children, as the item store requires.
func dvrLibraryItems(recs []dvr.Recording) (tv, movies []core.KindItem) {
	var shows, seasons, episodes []core.KindItem
	seenShow, seenSeason := map[string]bool{}, map[string]bool{}
	for _, r := range recs {
		if r.Status != dvr.JobCompleted && r.Status != dvr.JobPartial {
			continue
		}
		p := r.Programme
		hints, _ := json.Marshal(dvrHints{Path: r.Path, DurationSec: float64(r.DurationMS) / 1000})
		released := p.Start.Unix()
		if p.IsMovie() {
			title := p.Title
			if title == "" {
				title = "Recording"
			}
			movies = append(movies, core.KindItem{ID: "rec-" + r.ID, Level: "movie", Title: title, Summary: p.Summary, Year: p.Year(), Released: released, Playable: true, Art: dvrArt("poster", p.Thumb), Fields: dvrDurationFields(r.DurationMS), Hints: hints})
			continue
		}
		show := p.Show()
		if show == "" {
			show = "Recording"
		}
		showID := "show-" + dvrHash(dvr.NormTitle(show))
		if !seenShow[showID] {
			seenShow[showID] = true
			shows = append(shows, core.KindItem{ID: showID, Level: "show", Title: show, Art: dvrArt("poster", p.Thumb)})
		}
		season := p.Season
		if season <= 0 {
			// Unnumbered airings (news, sport) are grouped by year.
			season = p.Start.Local().Year()
		}
		seasonID := fmt.Sprintf("%s-s%d", showID, season)
		if !seenSeason[seasonID] {
			seenSeason[seasonID] = true
			seasons = append(seasons, core.KindItem{ID: seasonID, Level: "season", ParentID: showID, Index: season, Title: fmt.Sprintf("Season %d", season)})
		}
		title := p.EpisodeTitle
		if title == "" {
			title = show + " " + p.Start.Local().Format("2006-01-02 15:04")
		}
		episodes = append(episodes, core.KindItem{ID: "rec-" + r.ID, Level: "episode", ParentID: seasonID, Index: p.Episode, Title: title, Summary: p.Summary, Year: p.Start.Local().Year(), Released: released, Playable: true, Art: dvrArt("thumb", p.Thumb), Fields: dvrDurationFields(r.DurationMS), Hints: hints})
	}
	tv = append(append(shows, seasons...), episodes...)
	return tv, movies
}

// dvrResolve opens a recording's file. The host kind confines it to the
// recordings folder.
func dvrResolve(_ context.Context, item core.KindItem) ([]core.PlayableSource, error) {
	var h dvrHints
	if err := json.Unmarshal(item.Hints, &h); err != nil || h.Path == "" {
		return nil, core.ErrSourceUnavailable
	}
	info, err := os.Stat(h.Path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, core.ErrSourceUnavailable
	}
	return []core.PlayableSource{{ID: "recording", Label: "Recording", Pattern: "file", Path: h.Path, MIME: "video/mp2t", Size: info.Size(), DurationSec: h.DurationSec}}, nil
}

func (l *dvrLibrary) watched(state *state.State) func(dvr.Recording) (bool, time.Time) {
	return func(r dvr.Recording) (bool, time.Time) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		kind := dvrTVKind
		if r.Programme.IsMovie() {
			kind = dvrMoviesKind
		}
		item, _, err := l.items.GetByExternal(ctx, dvrLibraryPlugin, kind, "rec-"+r.ID)
		if err != nil || state == nil {
			return false, time.Time{}
		}
		watch, err := state.Get(ctx, r.UserID, item.Key)
		return err == nil && watch.ViewCount > 0, watch.LastViewedAt
	}
}
