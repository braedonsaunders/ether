package plex

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

type refusedIndexer struct{ etheLabIndexer }

func (i *refusedIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	i.fetches.Add(1)
	return nil, vault.ErrPayloadMissing
}

func TestRepeatedFailedPlay(t *testing.T) {
	const base = "?path=/library/metadata/1000000000000550&session=attempt&hasMDE=1&directPlay=1&mediaIndex=0&partIndex=0"
	const prefix = "/video/:/transcode/universal/"
	const decision = prefix + "decision" + base
	const start = prefix + "start.m3u8" + base
	const part = "/library/parts/1000000000000550/1/file.mkv"
	transcode := strings.Replace(decision, "directPlay=1", "directPlay=0", 1)
	loader := strings.Replace(start, "directPlay=1", "directPlay=0", 1)
	const segment = prefix + "session/attempt/0/0.ts"
	const timeline = "/:/timeline?ratingKey=1000000000000550&state=buffering&time=0"
	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{"decision", []string{decision}},
		{"capped", []string{transcode + "&maxVideoBitrate=3000&videoResolution=1280x720",
			loader + "&maxVideoBitrate=3000", loader + "&videoResolution=1280x720", loader, part}},
		{"start", []string{start}},
		{"part", []string{part}},
		{"all", []string{decision, start, segment, timeline, part}},
		{"new session", []string{decision, start, segment, timeline, part}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			dir := t.TempDir()
			cfg := config.Defaults(dir)
			var clock atomic.Int64
			clock.Store(fixedNow.UnixNano())
			now := func() time.Time { return time.Unix(0, clock.Load()) }
			logger := slog.New(slog.DiscardHandler)
			f := newFixture(func(d *testServerDeps) { d.DisableEnrichment = true; setDepsNow(d, now) })
			f.srv.log = logger
			idx := &refusedIndexer{}
			idx.releases = []core.Release{{ID: "hd", GUID: "hd", Indexer: "offline", Name: "Fjord.Harbor.1999.1080p.WEB-DL.H264-GRP", Size: 8000 << 20, PubDate: fixedNow.Add(-24 * time.Hour), NZBURL: "offline"}}
			rs := resolver.New(idx, nil, db, cfg, resolver.Options{Now: now, Logger: logger})
			defer rs.Close()
			mgr, err := playback.New(playback.Deps{Catalog: f.catalog, State: f.state, Resolver: rs, Engine: issue94Engine{}, Transcoder: f.trans, DB: db, Logger: logger, SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) }}, cfg, playback.Options{DataDir: dir, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			f.srv.setPlayback(mgr)
			defer f.srv.Close()
			history := stats.New(db, stats.Options{Now: now, Logger: logger, Playback: mgr})
			defer history.Close(context.Background())
			var failed atomic.Int32
			defer mgr.Subscribe(func(ev playback.Event) {
				if ev.Kind == "error" {
					failed.Add(1)
				}
				history.ObservePlayback(ev)
			})()
			h := map[string]string{"X-Plex-Product": "Plex for Android (TV)", "X-Plex-Platform": "Android", "X-Plex-Client-Identifier": "client", "X-Plex-Session-Identifier": "attempt"}
			for n := range 100 {
				if tc.name == "new session" {
					h["X-Plex-Session-Identifier"] = "press" + strconv.Itoa(n)
				}
				for _, path := range tc.paths {
					path = strings.ReplaceAll(path, "attempt", h["X-Plex-Session-Identifier"])
					r := f.request(t, http.MethodGet, path, h)
					if r.Header().Get("Retry-After") != "" || (strings.Contains(path, "decision") || path == timeline) != (r.Code == http.StatusOK) {
						t.Fatalf("request %d %s: status=%d retry=%q", n, path, r.Code, r.Header().Get("Retry-After"))
					}
					if n == 0 && strings.Contains(path, "decision") && containerAttrs(t, r.Body.Bytes())["generalDecisionCode"] != "2000" {
						t.Fatal("expected terminal decision")
					}
				}
				clock.Add(int64(50 * time.Millisecond))
			}
			var rows int
			if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM stats_plays").Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if failed.Load() != 1 || idx.searches.Load() != 1 || idx.fetches.Load() != 1 || rows != 1 {
				t.Fatalf("100 presses: failed prepares=%d searches=%d fetches=%d history=%d", failed.Load(), idx.searches.Load(), idx.fetches.Load(), rows)
			}
			// Exactly five seconds after the first failure. Media retries
			// must not push that deadline out, even for the same binding.
			f.request(t, http.MethodGet, strings.ReplaceAll(tc.paths[0], "attempt", h["X-Plex-Session-Identifier"]), h)
			if failed.Load() != 2 {
				t.Fatalf("after expiry: %d failed prepares", failed.Load())
			}
			if tc.name == "capped" {
				// Removing the limit in a new decision, changing the burn
				// setting and choosing Off are each a new press.
				for i, query := range []string{"", "&subtitles=burn", "&subtitles=burn&subtitleStreamID=0"} {
					for range 2 {
						f.request(t, http.MethodGet, transcode+query, h)
					}
					if failed.Load() != int32(3+i) {
						t.Fatalf("new decision %q: %d failed prepares", query, failed.Load())
					}
				}
			}
		})
	}
}
