package app

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// Native local files (0.4): the localmedia service is built lazily over
// the app database, like other late-bound services, so unit tests that
// construct a partial App simply have no local files.

var localMediaMu sync.Mutex

func (a *App) localMediaService() *localmedia.Service {
	if a == nil || a.db == nil {
		return nil
	}
	localMediaMu.Lock()
	defer localMediaMu.Unlock()
	if a.localMedia != nil {
		return a.localMedia
	}
	svc, err := localmedia.New(a.db, localmedia.Options{
		Logger:                 a.log,
		ExpandAllowedLibraries: a.expandLocalAllowedLibraries,
		OnMembershipChanged: func(id core.LibraryID) {
			if a.catalog != nil {
				a.catalog.QueueLibraryMembershipRefresh(core.LocalCatalogueSource(id))
			}
			if a.resolver != nil {
				a.resolver.InvalidateDetailVariants()
			}
		},
	})
	if err != nil {
		if a.log != nil {
			a.log.Warn("local files unavailable", "err", err)
		}
		return nil
	}
	a.localMedia = svc
	// Local sidecar subtitles are served through the subtitle
	// service's ExternalURL space, read from beside the video.
	subtitles.SetLocalSidecarOpener(func(ref string) ([]byte, string, error) {
		fileID, index, ok := localmedia.ParseSidecarRef(ref)
		if !ok {
			return nil, "", core.ErrNotFound
		}
		return svc.OpenSidecar(context.Background(), fileID, index)
	})
	return svc
}

func isUnpresented(p core.Presentations) bool {
	return !p.AdapterOnly &&
		p.Vela == nil &&
		p.Plex == nil &&
		p.MediaBrowser == nil &&
		p.Stremio == nil &&
		p.Xtream == nil &&
		p.Silo == nil
}

// expandLocalAllowedLibraries extends a restricted viewer's library access
// to unpresented local-folders backing libraries for matched movies or episodes
// when the viewer already has access to a catalogue library of that media type.
func (a *App) expandLocalAllowedLibraries(ctx context.Context, allowed []core.LibraryID, matchKind string) []core.LibraryID {
	if a == nil || a.libraries == nil || len(allowed) == 0 {
		return nil
	}
	var wantType core.MediaType
	switch matchKind {
	case "movie":
		wantType = core.TypeMovie
	case "episode":
		wantType = core.TypeShow
	default:
		return nil
	}
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return nil
	}
	hasCatalogue := false
	for _, lib := range libs {
		if lib.Hidden || !slices.Contains(allowed, lib.ID) {
			continue
		}
		switch lib.Source {
		case core.LibraryBuiltin:
			mt := lib.MediaType
			if mt == "" {
				switch lib.ID {
				case core.LibraryMovies:
					mt = core.TypeMovie
				case core.LibraryShows:
					mt = core.TypeShow
				}
			}
			if mt == wantType {
				hasCatalogue = true
			}
		case core.LibraryCatalog, core.LibraryCollection:
			if lib.MediaType == wantType {
				hasCatalogue = true
			}
		}
		if hasCatalogue {
			break
		}
	}
	if !hasCatalogue {
		return nil
	}
	var extra []core.LibraryID
	for _, lib := range libs {
		if lib.Source == core.LibraryLocalFolders && !lib.Hidden && isUnpresented(lib.Present) && !slices.Contains(allowed, lib.ID) {
			extra = append(extra, lib.ID)
		}
	}
	return extra
}

// localSidecars lists a title's local-file sidecar subtitles for
// every frontend's sidecar catalog, skipping languages the embedded
// streams already cover (a forced local track stays: forced tracks
// are a distinct offer).
func (a *App) localSidecars(ctx context.Context, t *core.Title, embedded []core.StreamInfo) []core.StreamInfo {
	svc := a.localMediaService()
	if svc == nil || t == nil {
		return nil
	}
	var (
		streams []core.StreamInfo
		err     error
	)
	if fileID, ok := t.Key.LocalFileID(); ok && a.spikeLibrary == nil {
		streams, err = svc.SidecarStreams(ctx, fileID)
	} else {
		var id localmedia.TitleIdentity
		season, episode := -1, 0
		switch t.Type {
		case core.TypeMovie:
			id = localmedia.IdentityFromIDs(t.IDs, "movie")
		case core.TypeEpisode:
			ids := t.ShowIDs
			if ids.TMDB == 0 && ids.IMDB == "" && ids.TVDB == 0 {
				ids.TMDB = t.ShowKey.TMDB()
			}
			id = localmedia.IdentityFromIDs(ids, "episode")
			season, episode = t.Season, t.Episode
		default:
			return nil
		}
		streams, err = svc.TitleSidecarStreams(ctx, id, season, episode)
	}
	if err != nil || len(streams) == 0 {
		return nil
	}
	return filterCoveredLocalSidecars(streams, embedded)
}

// attachLocalReleaseSidecars attaches sidecar subtitles stored beside an
// opened local-file release onto a playback generation's MediaInfo.
func (a *App) attachLocalReleaseSidecars(ctx context.Context, res *core.Resolution, info *core.MediaInfo) {
	if a == nil || res == nil || info == nil {
		return
	}
	fileID, ok := localmedia.ParseGUID(res.Release.GUID)
	if !ok {
		return
	}
	svc := a.localMediaService()
	if svc == nil {
		return
	}
	streams, err := svc.SidecarStreams(ctx, fileID)
	if err != nil || len(streams) == 0 {
		return
	}
	existingURLs := map[string]bool{}
	nextIndex := 0
	for _, st := range info.Streams {
		nextIndex = max(nextIndex, st.Index+1)
		if st.External && st.ExternalURL != "" {
			existingURLs[st.ExternalURL] = true
		}
	}
	for _, st := range filterCoveredLocalSidecars(streams, info.Streams) {
		if st.ExternalURL != "" && existingURLs[st.ExternalURL] {
			continue
		}
		st.Index = nextIndex
		nextIndex++
		info.Streams = append(info.Streams, st)
	}
}

func filterCoveredLocalSidecars(streams, embedded []core.StreamInfo) []core.StreamInfo {
	covered := map[string]bool{}
	nextIndex := 0
	for _, st := range embedded {
		nextIndex = max(nextIndex, st.Index+1)
		if st.Type == "subtitle" && !st.External && st.Language != "" {
			covered[strings.ToLower(st.Language)] = true
		}
	}
	out := make([]core.StreamInfo, 0, len(streams))
	for _, st := range streams {
		if !st.Forced && covered[strings.ToLower(st.Language)] {
			continue
		}
		st.Index = nextIndex
		nextIndex++
		out = append(out, st)
	}
	return out
}

// prepareLocalFile verifies the release is a granted local-file release whose
// ID matches its GUID, checks that the file still opens under the viewer's
// permissions, and returns the direct-file playback payload, the same
// ETHER-LOCAL shape Arr files use.
func (a *App) prepareLocalFile(ctx context.Context, release core.Release) ([]byte, error) {
	if !release.GrantedLocalFile() || release.ID != localmedia.ReleaseIDFor(release.GUID) {
		return nil, core.ErrNotAvailable
	}
	svc := a.localMediaService()
	if svc == nil {
		return nil, core.ErrNotAvailable
	}
	fileID, ok := localmedia.ParseGUID(release.GUID)
	if !ok {
		return nil, core.ErrSourceUnavailable
	}
	file, err := svc.GetFile(ctx, fileID)
	if err != nil {
		return nil, core.ErrSourceUnavailable
	}
	if file.Kind == localmedia.KindStrm {
		f, err := svc.OpenSTRMGUID(ctx, release.GUID)
		if err != nil {
			return nil, core.ErrSourceUnavailable
		}
		link, linkErr := readArrSTRM(f)
		_ = f.Close()
		if linkErr != nil {
			return nil, core.ErrSourceUnavailable
		}
		data, err := a.prepareArrSTRM(ctx, strmConnectionID(link), link, release)
		if err != nil {
			return nil, core.ErrSourceUnavailable
		}
		return data, nil
	}
	src, err := svc.OpenSourceGUID(ctx, release.GUID, release.ID)
	if err != nil {
		return nil, core.ErrSourceUnavailable
	}
	_ = src.Close()
	if runner := a.localRunner(); runner != nil {
		runner.NotifyPlayed(file.ID)
	}
	return (adapters.LocalPayload{LocalRef: release.GUID, ReleaseID: release.ID}).Encode(), nil
}

// warmLocalMarkers is the Runner's OnPlayed hook: the only
// analysis a played local file starts beyond the session's own
// trickplay and loudness (spec item 6). It warms intro and credits
// markers for the played title from the import probe; the Runner
// separately probes the next episode. Nothing sweeps the library.
func (a *App) warmLocalMarkers(ctx context.Context, file localmedia.File) {
	svc := a.localMediaService()
	if svc == nil || a.markers == nil || file.TitleKey == 0 {
		return
	}
	info, ok, err := svc.MediaInfoOf(ctx, file.ID)
	if err != nil || !ok {
		return
	}
	key := file.TitleKey
	if file.MatchKind == "episode" && len(file.Episodes) > 0 {
		key = core.EpisodeKey(file.TMDB, file.Episodes[0].Season, file.Episodes[0].Episode)
	}
	a.markers.Warm(key, info)
	if len(info.Chapters) > 0 {
		if _, err := a.markers.CachedMarkers(ctx, key, info); err != nil && a.log != nil {
			a.log.DebugContext(ctx, "local file markers unavailable", "err", err)
		}
	}
}

type localLibraryCreator struct{ app *App }

func (c localLibraryCreator) CreateLocalFolders(ctx context.Context, name string) (core.Library, error) {
	if c.app == nil || c.app.libraries == nil {
		return core.Library{}, core.ErrNotAvailable
	}
	return c.app.libraries.CreateLocalFolders(ctx, name, core.Presentations{})
}

// localFoldersHandler is the owner API extension for Local folders. It
// returns localmedia.Handler (*http.ServeMux) directly so route identities
// are preserved without per-request mux allocation; the service and the
// scan/match Runner are resolved lazily per call.
func (a *App) localFoldersHandler() http.Handler {
	lazy := lazyLocalRunner{app: a}
	return localmedia.Handler(localmedia.HandlerDeps{
		ServiceFunc: a.localMediaService,
		Libraries:   localLibraryCreator{app: a},
		Scanner:     lazy,
		Identifier:  lazy,
	})
}

// lazyLocalRunner forwards to the app's Runner, created on first use, so
// the owner API can be mounted before Local folders are configured.
type lazyLocalRunner struct{ app *App }

func (l lazyLocalRunner) runner() (*localmedia.Runner, error) {
	if r := l.app.localRunner(); r != nil {
		return r, nil
	}
	return nil, core.ErrNotAvailable
}

func (l lazyLocalRunner) AddRoot(ref localmedia.RootRef) {
	if r, err := l.runner(); err == nil {
		r.AddRoot(ref)
	}
}

func (l lazyLocalRunner) Kick(rootID string) {
	if r, err := l.runner(); err == nil {
		r.Kick(rootID)
	}
}

func (l lazyLocalRunner) ScanRoot(ctx context.Context, rootID string) (localmedia.ScanSummary, error) {
	r, err := l.runner()
	if err != nil {
		return localmedia.ScanSummary{}, err
	}
	return r.ScanRoot(ctx, rootID)
}

func (l lazyLocalRunner) Rescan(ctx context.Context, rootID, dirRel string) (localmedia.ScanSummary, error) {
	r, err := l.runner()
	if err != nil {
		return localmedia.ScanSummary{}, err
	}
	return r.Rescan(ctx, rootID, dirRel)
}

func (l lazyLocalRunner) PollOnce(ctx context.Context, rootID string) (localmedia.ScanSummary, error) {
	r, err := l.runner()
	if err != nil {
		return localmedia.ScanSummary{}, err
	}
	return r.PollOnce(ctx, rootID)
}

func (l lazyLocalRunner) Propose(ctx context.Context, rootPath, relDir string, entries []localmedia.Entry) ([]localmedia.Proposal, error) {
	r, err := l.runner()
	if err != nil {
		return nil, err
	}
	return r.Propose(ctx, rootPath, relDir, entries)
}
