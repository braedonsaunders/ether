package playback

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// preparedWorld is a server with indexers of its own, on which a title is
// prepared ahead of Play or not. Only the indexers' servers, the debrid account,
// the file reads and the media probe are stand-ins.
type preparedWorld struct {
	indexers map[string][]string // the heights each indexer has of every title
	limits   map[string]int      // an indexer's requests a day
	feed     string              // the height of a release a feed has named
	refuse   int                 // searches for the prepared title that fail, after the first Play
	feedFrom string              // the indexer it is from, "" for a debrid torrent

	c     *nextEpisodeChain
	urls  map[string]string
	hold  chan struct{} // holds the answer for the prepared title's first NZB
	held  chan struct{} // closed when that NZB is asked for
	once  sync.Once
	mu    sync.Mutex
	asked []string
}

func (w *preparedWorld) note(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked = append(w.asked, what)
}

func (w *preparedWorld) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.asked
	w.asked = nil
	slices.Sort(out)
	return out
}

func (w *preparedWorld) serve(name string) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("t") {
		case "caps":
			fmt.Fprint(rw, `<caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,season,ep"/><movie-search available="yes" supportedParams="q"/></searching></caps>`)
			return
		case "get":
			id := q.Get("id")
			w.note("nzb " + id)
			if w.hold != nil && strings.HasPrefix(id, "2-") {
				first := false
				w.once.Do(func() { first = true; close(w.held) })
				if first {
					<-w.hold
				}
			}
			fmt.Fprintf(rw, `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file poster="a" date="1" subject="&quot;%[1]s.mkv&quot; yEnc (1/1)"><groups><group>a.b</group></groups><segments><segment bytes="700000" number="1">%[1]s@example</segment></segments></file></nzb>`, id)
			return
		}
		w.note("search " + name)
		w.mu.Lock()
		fail := w.refuse > 0 && q.Get("ep") != "1"
		if fail {
			w.refuse--
		}
		w.mu.Unlock()
		if fail {
			http.Error(rw, "try again", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(rw, `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>`)
		for n, height := range w.indexers[name] {
			title, number := "Quiet.Harbor.2025", "2"
			if ep := q.Get("ep"); ep != "" {
				title, number = "Boundary.Bay.S04E0"+ep, ep
			}
			link := fmt.Sprintf("http://%s/api?t=get&amp;id=%s-%s-%s", r.Host, number, name, height)
			fmt.Fprintf(rw, `<item><title>%[1]s.%[2]s.WEB-DL.H.264-%[3]s</title><guid>%[4]s</guid><link>%[4]s</link><enclosure url="%[4]s" length="2147483648" type="application/x-nzb"/><newznab:attr name="size" value="%[5]d"/></item>`,
				title, height, strings.ToUpper(name), link, 2147483648+n)
		}
		fmt.Fprint(rw, `</channel></rss>`)
	}
}

// probed tells ranking what the prepared file holds, as the server does.
func (w *preparedWorld) probed(r core.Release) (core.MediaInfo, bool) {
	_, id, ok := w.c.h.m.WarmProbeRelease(owner, w.c.caps, w.c.e2)
	if !ok || id != r.ID {
		return core.MediaInfo{}, false
	}
	return core.MediaInfo{Container: "mkv", Duration: 50 * time.Minute, Size: r.Size, BitrateKbps: 5000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: r.Info.Height * 16 / 9, Height: r.Info.Height},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: "eng"},
	}}, true
}

func (w *preparedWorld) fromFeed(_ context.Context, t *core.Title) []core.Release {
	if w.feed == "" || t.Key != w.c.e2 {
		return nil
	}
	name := "Boundary.Bay.S04E02." + w.feed + ".WEB-DL.H.264-FEED"
	if t.Type == core.TypeMovie {
		name = "Quiet.Harbor.2025." + w.feed + ".WEB-DL.H.264-FEED"
	}
	rel := core.Release{ID: "feed", GUID: "feed", Indexer: "feed", IndexerID: "feed", Name: name, Size: 2 << 30, PubDate: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), Info: releaseparse.Parse(name)}
	if w.feedFrom == "" {
		rel.Protocol, rel.InfoHash = core.ProtocolTorrent, strings.Repeat("b", 40)
	} else {
		rel.Protocol, rel.Indexer, rel.IndexerID = core.ProtocolUsenet, w.feedFrom, w.feedFrom
		rel.NZBURL = w.urls[w.feedFrom] + "/api?t=get&id=2-feed-" + w.feed
	}
	return []core.Release{rel}
}

func (w *preparedWorld) start(t *testing.T, film bool) {
	t.Helper()
	c := &nextEpisodeChain{e1: core.EpisodeKey(1396, 4, 1), e2: core.EpisodeKey(1396, 4, 2), caps: defaultCaps("phone")}
	if film {
		c.e2 = core.MovieKey(4711)
	}
	c.caps.Protocol = "plex"
	w.c, w.urls, w.held = c, map[string]string{}, make(chan struct{})
	var indexers []config.Indexer
	for name := range w.indexers {
		server := httptest.NewServer(w.serve(name))
		t.Cleanup(server.Close)
		w.urls[name] = server.URL
		indexers = append(indexers, config.Indexer{ID: name, Name: name, URL: server.URL, APIKey: "k", Enabled: true, DailyLimit: w.limits[name]})
	}
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c.fleet = newznab.NewManager(db, indexers, newznab.Options{})
	t.Cleanup(c.fleet.Close)
	cfg := config.Defaults(t.TempDir())
	cfg.Debrid = config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}}
	account := debrid.NewService(cfg.Debrid, debrid.Options{NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) {
		return preparedAccount{}, nil
	}})
	c.resolver = resolver.New(debrid.NewIndexer(c.fleet, account), chainHealth{}, nil, cfg, resolver.Options{ProbedMedia: w.probed, Discovered: w.fromFeed})
	t.Cleanup(func() { _ = c.resolver.Close() })
	c.h = newHarness(t, nil, nil, func(h *harness, _ *Options) {
		h.testResolver, h.testEngine = c.resolver, chainEngine{c}
		h.cfg.Cache.PrefetchNextEpisode = true
		released := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		for i, key := range []core.RatingKey{c.e1, core.EpisodeKey(1396, 4, 2)} {
			h.catalog.titles[key] = &core.Title{Key: key, Type: core.TypeEpisode, ShowKey: core.ShowKey(1396), ShowTitle: "Boundary Bay",
				Season: 4, Episode: i + 1, Title: fmt.Sprint("Part ", i+1), Runtime: 50 * time.Minute, Released: released}
		}
		h.catalog.titles[core.MovieKey(4711)] = &core.Title{Key: core.MovieKey(4711), Type: core.TypeMovie, Title: "Quiet Harbor", Year: 2025, Runtime: 50 * time.Minute, Released: released}
	})
	if !film {
		c.play(t)
	}
	w.take()
	c.h.m.pageHold = time.Millisecond
}

func (w *preparedWorld) prepare(t *testing.T, film bool) {
	if !film {
		w.c.prepare(t)
		return
	}
	done := make(chan struct{})
	if w.c.h.m.PrewarmWithOutcome(t.Context(), owner, w.c.e2, w.c.caps, core.PrewarmOptions{Reason: core.PrewarmDetail}, func(core.PrefetchResult) { close(done) }) == core.PrewarmScheduled {
		<-done
	}
}

func (w *preparedWorld) press(t *testing.T) string {
	t.Helper()
	ps, err := w.c.h.m.Prepare(core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback), owner, w.c.e2, w.c.caps)
	if err != nil {
		t.Fatal(err)
	}
	return ps.Resolution.Release.Name
}

type preparedAccount struct{}

func (preparedAccount) Kind() string { return config.DebridRealDebrid }
func (preparedAccount) CheckCached(_ context.Context, hashes []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, h := range hashes {
		out[h] = true
	}
	return out, nil
}
func (preparedAccount) Find(context.Context, string) (string, error) { return "t", nil }
func (preparedAccount) Acquire(_ context.Context, req debrid.AcquireRequest) (*debrid.Acquired, error) {
	f, err := req.Choose([]debrid.File{{ID: "1", Path: "/Quiet.Harbor.2025.720p.WEB-DL.mkv", Size: 2 << 30}})
	if err != nil {
		return nil, err
	}
	return &debrid.Acquired{TorrentID: "t", File: f}, nil
}
func (preparedAccount) Link(context.Context, debrid.Handle) (debrid.DirectLink, error) {
	return debrid.DirectLink{URL: "https://cdn.example/file", Size: 2 << 30, Expires: time.Now().Add(24 * time.Hour)}, nil
}
func (preparedAccount) Remove(context.Context, string) error { return nil }
func (preparedAccount) Account(context.Context) (debrid.Account, error) {
	return debrid.Account{User: "x", Premium: true}, nil
}

// What was prepared starts only if it is what Play would choose itself. Each
// case is played with and without the preparation, on servers with the same past.
func TestPreparedCopyIsTheOnePlayWouldChoose(t *testing.T) {
	for name, tc := range map[string]struct {
		world    func() *preparedWorld
		film     bool
		race     bool // Play comes while the first NZB is on its way
		want     string
		instead  string   // what Play takes after the preparation, if not want
		prepared []string // what the preparation asked for
		fetches  bool     // Play has to fetch its file
	}{
		"a feed knows a smaller copy": {
			world: func() *preparedWorld {
				return &preparedWorld{indexers: map[string][]string{"one": {"720p", "1080p"}}, feed: "720p", feedFrom: "one"}
			},
			want:     "Boundary.Bay.S04E02.1080p.WEB-DL.H.264-ONE",
			prepared: []string{"nzb 2-one-1080p", "search one"},
		},
		"a feed knows the best copy": {
			world: func() *preparedWorld {
				return &preparedWorld{indexers: map[string][]string{"one": {"720p"}}, feed: "1080p", feedFrom: "one"}
			},
			want:     "Boundary.Bay.S04E02.1080p.WEB-DL.H.264-FEED",
			prepared: []string{"nzb 2-feed-1080p"},
		},
		"nobody has more than a small copy": {
			world:    func() *preparedWorld { return &preparedWorld{indexers: map[string][]string{"one": {"720p"}}} },
			want:     "Boundary.Bay.S04E02.720p.WEB-DL.H.264-ONE",
			prepared: []string{"nzb 2-one-720p", "search one"},
		},
		"the indexer with the best copy is kept for Play": {
			world: func() *preparedWorld {
				return &preparedWorld{indexers: map[string][]string{"small": {"720p"}, "big": {"720p", "1080p"}}, limits: map[string]int{"big": 5}}
			},
			want:     "Boundary.Bay.S04E02.1080p.WEB-DL.H.264-BIG",
			prepared: []string{"nzb 2-small-720p", "search small"},
			fetches:  true,
		},
		"Play comes while the smaller copy is on its way": {
			world: func() *preparedWorld {
				return &preparedWorld{indexers: map[string][]string{"small": {"720p"}, "big": {"720p", "1080p"}}, limits: map[string]int{"big": 5}, hold: make(chan struct{})}
			},
			race:    true,
			want:    "Boundary.Bay.S04E02.1080p.WEB-DL.H.264-BIG",
			fetches: true,
		},
		"the best copy is known but kept for Play": {
			world: func() *preparedWorld {
				return &preparedWorld{indexers: map[string][]string{"small": {"720p"}, "big": {"720p", "1080p"}}, limits: map[string]int{"big": 6}}
			},
			want:     "Boundary.Bay.S04E02.1080p.WEB-DL.H.264-BIG",
			prepared: []string{"search big", "search small"},
			fetches:  true,
		},
		"a film's page knows a smaller copy": {
			world: func() *preparedWorld {
				return &preparedWorld{indexers: map[string][]string{"one": {"720p", "1080p"}}, feed: "720p"}
			},
			film:     true,
			want:     "Quiet.Harbor.2025.1080p.WEB-DL.H.264-ONE",
			prepared: []string{"nzb 2-one-1080p", "search one"},
		},
		"the one search fails": {
			world: func() *preparedWorld {
				return &preparedWorld{indexers: map[string][]string{"one": {"720p", "1080p"}}, feed: "720p", feedFrom: "one", refuse: 1}
			},
			want:     "Boundary.Bay.S04E02.1080p.WEB-DL.H.264-ONE",
			prepared: []string{"nzb 2-feed-720p", "search one"},
			// The indexer rests after the failure, so that Play can't ask it either.
			instead: "Boundary.Bay.S04E02.720p.WEB-DL.H.264-FEED",
		},
	} {
		t.Run(name, func(t *testing.T) {
			plain := tc.world()
			plain.hold, plain.refuse = nil, 0
			plain.start(t, tc.film)
			if got := plain.press(t); got != tc.want {
				t.Fatalf("without a preparation Play took %s, want %s", got, tc.want)
			}

			w := tc.world()
			w.start(t, tc.film)
			var got string
			if tc.race {
				done := make(chan struct{})
				go func() { defer close(done); w.prepare(t, tc.film) }()
				<-w.held
				time.AfterFunc(100*time.Millisecond, func() { close(w.hold) })
				got = w.press(t)
				<-done
			} else {
				w.prepare(t, tc.film)
				if asked := w.take(); !slices.Equal(asked, tc.prepared) {
					t.Errorf("the preparation asked for %q, want %q", asked, tc.prepared)
				}
				if tc.film {
					if _, _, ok := w.c.h.m.WarmProbeRelease(owner, w.c.caps, w.c.e2); !ok {
						t.Fatal("the page prepared nothing")
					}
				}
				got = w.press(t)
			}
			// A list may be completed behind Play. Only a file is asked for by Play alone.
			files := slices.DeleteFunc(w.take(), func(what string) bool { return strings.HasPrefix(what, "search") })
			if want := cmp.Or(tc.instead, tc.want); got != want || (len(files) > 0) != tc.fetches {
				t.Errorf("after the preparation Play took %s and fetched %q; want %s, fetching %v", got, files, want, tc.fetches)
			}
		})
	}
}
