package app

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// labelAndTracks is what the page names as Auto: every text that can name a
// resolution, and Auto's audio tracks.
func (c mountedClient) labelAndTracks(p core.Protocol) (string, []string, string) {
	c.t.Helper()
	id := ids.RatingKeyGUID(pageFilm.Key)
	var label []string
	var audio []string
	source := ""
	doc := func(path string) map[string]any {
		var out map[string]any
		body := c.call(http.MethodGet, path, "")
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			c.t.Fatal(err, body)
		}
		return out
	}
	list := func(v any) []any { l, _ := v.([]any); return l }
	obj := func(v any) map[string]any { m, _ := v.(map[string]any); return m }
	text := func(m map[string]any, keys ...string) {
		for _, k := range keys {
			if s, ok := m[k].(string); ok && s != "" {
				label = append(label, k+"="+s)
			}
		}
	}
	tracks := func(streams any, want string) {
		for _, s := range list(streams) {
			m := obj(s)
			if want != "" && m["Type"] != want {
				continue
			}
			l, _ := m["Language"].(string)
			if l == "" {
				l, _ = m["language"].(string)
			}
			audio = append(audio, l)
		}
	}
	switch p {
	case "silo":
		d := doc("/api/v2/catalog/items/" + id)
		if v := list(d["versions"]); len(v) > 0 {
			first := obj(v[0])
			text(first, "resolution", "quality_label", "release_name")
			source, _ = first["file_id"].(string)
			tracks(first["audio_tracks"], "")
		}
	case "vela":
		d := doc("/vela/v0/titles/" + id + "/versions")
		for _, k := range []string{"versions", "items"} {
			if v := list(d[k]); len(v) > 0 {
				first := obj(v[0])
				for k, x := range first {
					if s, ok := x.(string); ok && k != "id" {
						label = append(label, k+"="+s)
					}
				}
				break
			}
		}
		if len(label) == 0 {
			b, _ := json.Marshal(d)
			c.t.Log("vela versions:", string(b))
		}
		page := doc("/vela/v0/titles/" + id)
		tracks(obj(page["mediaSummary"])["audio"], "")
	case "plex":
		d := doc("/library/metadata/" + pageFilm.Key.String())
		md := list(obj(d["MediaContainer"])["Metadata"])
		if len(md) > 0 {
			if media := list(obj(md[0])["Media"]); len(media) > 0 {
				first := obj(media[0])
				text(first, "videoResolution", "title", "displayTitle")
				for _, part := range list(first["Part"]) {
					for _, st := range list(obj(part)["Stream"]) {
						if n, _ := obj(st)["streamType"].(float64); n == 2 {
							l, _ := obj(st)["languageCode"].(string)
							audio = append(audio, l)
						}
					}
				}
			}
		}
	default:
		d := doc("/Items/" + id + "?Fields=MediaSources,MediaStreams")
		if s := list(d["MediaSources"]); len(s) > 0 {
			first := obj(s[0])
			text(first, "Name")
			source, _ = first["Id"].(string)
			tracks(first["MediaStreams"], "Audio")
			for _, st := range list(first["MediaStreams"]) {
				if obj(st)["Type"] == "Video" {
					text(obj(st), "DisplayTitle")
				}
			}
		}
	}
	return strings.Join(label, " | "), audio, source
}

// For Plex, source is the media index of the row to play; empty is Auto.
func (c mountedClient) playAuto(a *App, v *core.User, p core.Protocol, source, session string) *core.PlaySession {
	c.t.Helper()
	if p != "plex" {
		return c.playCopy(a, v, p, source)
	}
	path := url.QueryEscape("/library/metadata/" + pageFilm.Key.String())
	q := "path=" + path + "&session=" + session + "&hasMDE=1&directPlay=0&directStream=1&protocol=hls&mediaIndex=" + cmp.Or(source, "0")
	c.call(http.MethodGet, "/video/:/transcode/universal/decision?"+q, "")
	c.call(http.MethodGet, "/video/:/transcode/universal/start.m3u8?"+q, "")
	ps := a.playback.Sessions()
	if len(ps) != 1 || ps[0].Resolution == nil {
		c.t.Fatalf("sessions: %+v", ps)
	}
	return ps[0]
}

// fallbackPage is a film whose page app can be opened again, as after a restart.
type fallbackPage struct {
	t     *testing.T
	dir   string
	p     core.Protocol
	media *pageMedia
	a     *App
	v     *core.User
	c     mountedClient
}

// newFallbackPage has only copy A at first. The second app, which the caller
// reads pages from, also has B, ranked first.
func newFallbackPage(t *testing.T, p core.Protocol) *fallbackPage {
	f := &fallbackPage{t: t, dir: t.TempDir(), p: p,
		media: &pageMedia{operabilityMedia: &operabilityMedia{tmdb: 999, relID: "A", body: make([]byte, 8<<20)}}}
	f.a, f.v, f.c = openPageApp(t, f.dir, f.media, p)
	t.Cleanup(func() { f.a.Close() })
	return f
}

func (f *fallbackPage) restart() {
	f.t.Helper()
	f.a.Close()
	f.media.both.Store(true)
	f.a, f.v, f.c = openPageApp(f.t, f.dir, f.media, f.p)
	found, err := f.a.resolver.SearchReleases(f.t.Context(), &pageFilm, resolver.SearchOptions{Fresh: true})
	if err != nil || found.Winner != "B" {
		f.t.Fatal("B must rank first: ", err, found)
	}
}

func (f *fallbackPage) play(row, session string) *core.PlaySession {
	f.t.Helper()
	if row == "" && f.p != "plex" {
		_, _, row = f.c.labelAndTracks(f.p)
	}
	return f.c.playAuto(f.a, f.v, f.p, row, session)
}

func (f *fallbackPage) watched(ps *core.PlaySession) {
	f.t.Helper()
	f.a.playback.Stop(ps.ID)
	if err := f.a.state.Scrobble(f.t.Context(), f.v.ID, pageFilm.Key); err != nil {
		f.t.Fatal(err)
	}
	if err := f.a.state.Flush(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

// caps names the app as its prepared copy is kept: Plex by the identifier it
// sends, the other apps with their protocol in front.
func (f *fallbackPage) caps() core.ClientCaps {
	device := "device"
	if f.p == "vela" || f.p == "silo" {
		device = "dev-" + string(f.p)
	}
	if f.p != "plex" {
		device = frontend.PlaybackClientID(f.p, device)
	}
	return core.ClientCaps{Protocol: f.p, ClientID: device}
}

// opened reads the page, waits until a copy is prepared for it and reads it
// again. A Plex page with saved tracks prepares nothing: it is done once it
// names plexName.
func (f *fallbackPage) opened(plexName string) string {
	f.t.Helper()
	f.c.labelAndTracks(f.p)
	for began := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		label, _, _ := f.c.labelAndTracks(f.p)
		_, warm, _ := f.a.playback.WarmProbeRelease(f.v, f.caps(), pageFilm.Key)
		if warm == "A" || warm == "B" || f.p == "plex" && plexName != "" && strings.Contains(label, plexName) {
			label, _, _ = f.c.labelAndTracks(f.p)
			return label
		}
		if time.Since(began) > 30*time.Second {
			f.t.Fatalf("the page prepared nothing: %s", label)
		}
	}
}

// Copy B ranks first and its download fails while the page is prepared, so the
// page prepares A. What it names as Auto must be what Play opens. Emby, Silo and
// Vela prepare nothing for a title the viewer never played.
func TestPageNamesThePreparedCopy(t *testing.T) {
	for _, p := range []core.Protocol{"jellyfin", "emby", "silo", "vela", "plex"} {
		for _, state := range []string{"new", "finished"} {
			if state == "new" && p != "jellyfin" && p != "plex" {
				continue
			}
			t.Run(string(p)+"/"+state, func(t *testing.T) {
				f := newFallbackPage(t, p)
				if state == "finished" {
					f.watched(f.play("", "seed"))
				}
				f.media.lost.Store(true)
				f.restart()
				label := f.opened("720")
				if ps := f.play("", "play"); ps.Resolution.Release.ID != "A" {
					t.Fatal("B cannot be fetched, yet Play opened ", ps.Resolution.Release.ID)
				}
				if strings.Contains(label, "1080") || !strings.Contains(label, "720") {
					t.Error("the page names another copy than the one Play opens: ", label)
				}
			})
		}
	}
}

// A pin and a Play that fails over while the page stays open keep the last word
// over what the page prepared.
func TestPageNoteYieldsToPinAndFailover(t *testing.T) {
	for _, p := range []core.Protocol{"jellyfin", "emby", "silo", "plex"} {
		for _, state := range []string{"pinned", "failover"} {
			t.Run(string(p)+"/"+state, func(t *testing.T) {
				f := newFallbackPage(t, p)
				f.watched(f.play("", "seed"))
				f.restart()
				// Empty for a failover: B may die only when the page is done with it.
				want := ""
				if state == "pinned" {
					want = "720"
					if err := (&appResolverService{a: f.a}).PinRelease(t.Context(), pageFilm.Key, "A", ""); err != nil {
						t.Fatal(err)
					}
				}
				label := f.opened(want)
				if state == "failover" {
					// The fixture's B holds A's 720p picture, so only the name tells them apart.
					f.media.dead.Store(true)
					f.a.playback.DiscardWarm(f.v, f.caps(), pageFilm.Key)
				}
				ps := f.play("", "play")
				after, _, _ := f.c.labelAndTracks(p)
				t.Logf("page{%s}; Play opened %s; page then{%s}", label, ps.Resolution.Release.ID, after)
				if ps.Resolution.Release.ID != "A" {
					t.Fatal("Play opened ", ps.Resolution.Release.ID)
				}
				if state == "pinned" && !strings.Contains(label, "720") {
					t.Error("the page does not name the pinned copy: ", label)
				}
				if !strings.Contains(after, "720") {
					t.Error("after Play the page names another copy than the one playing: ", after)
				}
			})
		}
	}
}

// Copy B is found after A was watched to the end. The opened page still names
// B after it has weighed the two, and Play opens B.
func TestPageKeepsTheBetterCopyFoundSinceItWasPlayed(t *testing.T) {
	for _, p := range []core.Protocol{"jellyfin", "emby", "silo", "vela", "plex"} {
		t.Run(string(p), func(t *testing.T) {
			f := newFallbackPage(t, p)
			f.watched(f.play("", "seed"))
			f.media.remux.Store(true)
			f.restart()
			f.opened("")
			// The page reads that follow the weighing, over two seconds.
			for range 20 {
				time.Sleep(100 * time.Millisecond)
				if label, _, _ := f.c.labelAndTracks(f.p); !strings.Contains(strings.ToLower(label), "remux") {
					t.Fatal("the page names the copy played before: ", label)
				}
			}
			if ps := f.play("", "play"); ps.Resolution.Release.ID != "B" {
				t.Fatal("the page names B, yet Play opened ", ps.Resolution.Release.ID)
			}
		})
	}
}
