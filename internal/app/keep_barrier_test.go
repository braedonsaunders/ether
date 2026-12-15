package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/cardigann"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/stremio"
)

// Keep the production search stack. Replace external transports, the
// installed plugin runtime and metadata callbacks with controllable answers.
type searchBarrier struct {
	site     string
	gate     chan struct{}
	mu       sync.Mutex
	reached  bool
	requests map[string]bool
}

func (b *searchBarrier) ask(ctx context.Context, site string) error {
	b.mu.Lock()
	if !core.KeepWork(ctx) {
		if site == b.site || (site != "caps" && site != "manifest") {
			b.requests[site] = true
		}
		b.mu.Unlock()
		return nil
	}
	block := site == b.site
	b.reached = b.reached || block
	b.mu.Unlock()
	if block {
		<-b.gate
		return core.ErrSourceUnavailable
	}
	return nil
}

func (b *searchBarrier) LookupCour(ctx context.Context, _ core.SearchRequest) (core.CourMapping, bool, error) {
	return core.CourMapping{}, false, b.ask(ctx, "cour")
}

type barrierBackend struct {
	t       *testing.T
	barrier *searchBarrier
	label   string
}

func (b barrierBackend) FetchNZB(ctx context.Context, r core.Release, reserve func(context.Context, string) error) ([]byte, error) {
	if core.KeepWork(ctx) {
		b.t.Error("unexpected Keep grab")
		return nil, core.ErrSourceUnavailable
	}
	if err := reserve(ctx, "grab"); err != nil {
		return nil, err
	}
	_ = b.barrier.ask(ctx, "playback payload")
	return fmt.Appendf(nil, `<nzb><file subject="%s.mkv" poster="test"><groups><group>test</group></groups><segments><segment bytes="512" number="1">test@example.invalid</segment></segments></file></nzb>`, r.Name), nil
}
func (b barrierBackend) ResolveTorrent(context.Context, core.Release, func(context.Context, string) error) (core.Release, error) {
	b.t.Error("unexpected torrent grab")
	return core.Release{}, core.ErrSourceUnavailable
}

func (b barrierBackend) SearchDependsOnPurpose(context.Context) bool { return b.label == "hosted" }
func (b barrierBackend) Search(ctx context.Context, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	if err := reserve(ctx, "hit"); err != nil {
		return nil, err
	}
	if err := b.barrier.ask(ctx, b.label); err != nil {
		return nil, err
	}
	name := "The.Signal.1999"
	if req.Type == core.TypeEpisode {
		name = fmt.Sprintf("Boundary.Bay.S%02dE03", req.Season)
		if b.barrier.site == "year" {
			name = "Boundary.Bay.1995.S01E03"
		}
	}
	r := core.Release{ID: "match", GUID: "match", Name: name + ".1080p.WEB-DL.H264-GRP", Size: 2 << 30, Protocol: core.ProtocolTorrent, InfoHash: "1234567890123456789012345678901234567890"}
	if !core.KeepWork(ctx) {
		r.Protocol = core.ProtocolUsenet
		r.InfoHash = ""
	}
	if b.barrier.site == "ids" {
		r.TitleIDs.TVDB = 99999
	}
	return []core.Release{r}, nil
}

type barrierRanking struct{ b *searchBarrier }
type barrierSession struct {
	resolver.RankingSession
	ctx context.Context
	b   *searchBarrier
}

func (r barrierRanking) NewResolve(ctx context.Context, _ core.ClientCaps) resolver.RankingSession {
	return barrierSession{ctx: ctx, b: r.b}
}
func (s barrierSession) Close() {}
func (s barrierSession) Rank(_ string, _ json.RawMessage, rs []core.Release, _ []bool) []int64 {
	if s.b.ask(s.ctx, "ranking") != nil {
		core.NoteKeepEvidenceGap(s.ctx)
		return nil
	}
	return make([]int64, len(rs))
}

func (b *searchBarrier) stack(t *testing.T) (*resolver.Service, *core.Title, func()) {
	t.Helper()
	cfg := config.Defaults(t.TempDir())
	cfg.Quality.Default, cfg.Quality.DefaultAway = "1080p", "1080p"
	title := &core.Title{Type: core.TypeMovie, Key: core.MovieKey(603), Title: "The Signal", Year: 1999, Runtime: 120 * time.Minute, IDs: core.IDs{TMDB: 603, IMDB: "tt0133093"}}
	ix := config.Indexer{ID: "test", Name: "Source", Enabled: true, Kind: "addon", Plugin: "test.source", URL: "https://index.invalid", Protocol: "torrent", APIKey: "test"}
	switch b.site {
	case "episode", "special", "year", "namesake", "ids", "cour":
		season := 1
		if b.site == "special" {
			season = 0
		}
		title = &core.Title{Type: core.TypeEpisode, Key: core.EpisodeKey(1396, season, 3), ShowKey: core.ShowKey(1396), ShowTitle: "Boundary Bay", Season: season, Episode: 3, ShowYear: 2005, ShowIDs: core.IDs{TMDB: 1396, TVDB: 81189}, Runtime: 49 * time.Minute}
		if b.site == "cour" {
			title.Keywords = []string{"anime"}
			title.Language = "ja"
			title.Genres = []string{"Animation"}
		}
	case "ranking":
		for i := range cfg.Quality.Profiles {
			cfg.Quality.Profiles[i].PluginScores = map[string]json.RawMessage{"plugin:test.rank/step": json.RawMessage("{}")}
		}
	case "torznab", "prowlarr", "caps":
		ix.Kind = "newznab"
	case "cardigann":
		ix.Kind = "cardigann"
		ix.Definition = "fakerss"
		ix.Settings = map[string]string{"sort": "added"}
	case "manifest", "stremio":
		ix.Kind = "stremio"
	case "zilean":
		ix.Kind = "zilean"
	}
	transport := keepTransport(func(r *http.Request) (*http.Response, error) {
		label, body := b.site, "<rss><channel/></rss>"
		switch {
		case r.URL.Query().Get("t") == "caps":
			label = "caps"
			body = `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`
		case ix.IsBuiltin():
			body = "<rss><channel/></rss>"
		case strings.HasSuffix(r.URL.Path, "manifest.json"):
			label = "manifest"
			body = `{"id":"example","name":"Example","version":"1.0.0","types":["movie"],"resources":["stream"],"catalogs":[]}`
		case ix.IsStremio():
			label = "stremio"
			body = `{"streams":[]}`
		}
		if err := b.ask(r.Context(), label); err != nil {
			return nil, err
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	opts := newznab.Options{UnguardedTransportForTests: transport}
	client := &http.Client{Transport: transport}
	if b.site == "prowlarr" {
		opts.ProwlarrURL = ix.URL
	}
	label := "plugin"
	if slices.Contains([]string{"film", "episode", "special", "hosted"}, b.site) {
		label = b.site
	}
	opts.Backend = func(ix config.Indexer) (newznab.Backend, error) {
		return barrierBackend{t: t, barrier: b, label: label}, nil
	}
	if ix.IsStremio() {
		opts.Backend = stremio.NewService(client).Backend
	}
	if ix.IsBuiltin() {
		sites := cardigann.New(cardigann.Options{HTTPClient: client})
		data, err := os.ReadFile("../cardigann/testdata/rss.yml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = sites.Install(t.Context(), []byte(strings.ReplaceAll(string(data), "TV/HD", "Movies/HD")), "", ""); err != nil {
			t.Fatal(err)
		}
		opts.Backend = sites.Backend
	}
	fleet := newznab.NewManager(nil, []config.Indexer{ix}, opts)
	d := debrid.NewService(cfg.Debrid, debrid.Options{})
	streams := adapters.NewStreamSources(fleet)
	sources := debrid.NewIndexer(&livetv.VODIndexer{Inner: streams, Service: func() *livetv.Service { return nil }}, d)
	svc := resolver.New(sources, nil, nil, cfg, resolver.Options{
		AnimeCour: b,
		SeriesNamesake: func(ctx context.Context, _ core.RatingKey, _ string, _ int) (bool, error) {
			return false, b.ask(ctx, "namesake")
		},
		SeriesYearConflict: func(ctx context.Context, _ core.RatingKey, _ string, _ int) (bool, error) {
			return false, b.ask(ctx, "year")
		},
		VerifyTitleIDs: func(ctx context.Context, _ core.MediaType, _, _ core.IDs) (resolver.TitleIDVerdict, error) {
			return resolver.TitleIDVerified, b.ask(ctx, "ids")
		},
		SpecialTitles: func(context.Context, int64) []string { return []string{"Extra"} },
	})
	svc.SetRankingHooks(barrierRanking{b})
	return svc, title, func() { svc.Close(); d.Close(); fleet.Close() }
}

func TestKeepSearchBarriers(t *testing.T) {
	// Play alone on beta, with these same transports and release facts.
	const film = "The.Signal.1999.1080p.WEB-DL.H264-GRP"
	const episode = "Boundary.Bay.S01E03.1080p.WEB-DL.H264-GRP"
	for _, tc := range []struct{ site, want string }{
		{"film", film}, {"episode", episode}, {"special", "Boundary.Bay.S00E03.1080p.WEB-DL.H264-GRP"},
		{"cour", episode}, {"namesake", episode}, {"year", "Boundary.Bay.1995.S01E03.1080p.WEB-DL.H264-GRP"},
		{"ids", episode}, {"ranking", film}, {"caps", ""}, {"torznab", ""}, {"prowlarr", ""}, {"zilean", ""},
		{"cardigann", ""}, {"manifest", ""}, {"stremio", ""}, {"hosted", film}, {"plugin", film},
	} {
		site := tc.site
		t.Run(site, func(t *testing.T) {
			var baseline string
			for _, mode := range []string{"alone", "held", "failed", "cancelled"} {
				t.Run(mode, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						b := &searchBarrier{site: site, gate: make(chan struct{}), requests: map[string]bool{}}
						svc, title, closeStack := b.stack(t)
						defer closeStack()
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						if mode != "alone" {
							go func() { _, _ = svc.SearchForKeep(ctx, title, "1080p") }()
							synctest.Wait()
							if !b.reached {
								close(b.gate)
								t.Fatal("no Keep request")
							}
							if mode == "cancelled" {
								cancel()
							}
							if mode != "held" {
								close(b.gate)
								synctest.Wait()
							}
						}
						play := func() string {
							got, err := svc.Resolve(core.WithExplicitPlay(t.Context()), core.ResolveRequest{Title: title, Client: core.ClientCaps{Product: "Plex Web", MaxHeight: 1080, VideoCodecs: []string{"h264"}}})
							var name string
							if got != nil {
								name = got.Release.Name
							}
							if name != tc.want || tc.want != "" && err != nil || tc.want == "" && !errors.Is(err, core.ErrNoCopyFound) {
								t.Errorf("Play returned %q, %v, want %q", name, err, tc.want)
							}
							b.mu.Lock()
							defer b.mu.Unlock()
							return fmt.Sprint(name, err, b.requests)
						}
						var result string
						go func() { result = play() }()
						synctest.Wait()
						if mode == "held" {
							if result == "" {
								t.Error("Play waited on Keep")
							}
							close(b.gate)
							synctest.Wait()
						}
						if mode == "alone" {
							baseline = result
							if !b.requests[site] {
								t.Fatalf("no Play request: %s", result)
							}
						}
						if result == "" || result != baseline {
							t.Fatalf("Play %q, alone %q", result, baseline)
						}
						if later := play(); later != baseline {
							t.Fatalf("later Play %q, alone %q", later, baseline)
						}
					})
				})
			}
		})
	}
}
