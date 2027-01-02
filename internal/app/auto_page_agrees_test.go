package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// B arrives after the viewer played A.
type pageMedia struct {
	*operabilityMedia
	both atomic.Bool
	lost atomic.Bool // B's payload cannot be fetched
	dead atomic.Bool // B cannot be opened
	// B is a REMUX of A's height, so the probe, which measures every copy
	// alike, leaves it the better one.
	remux atomic.Bool
}

func (m *pageMedia) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	rs, err := m.operabilityMedia.Search(ctx, q)
	if len(rs) == 0 || !m.both.Load() {
		return rs, err
	}
	b := rs[0]
	b.ID, b.GUID, b.ContentID = "B", "B", "nzb:B"
	b.Name, b.Info.Height = q.Title+".2000.1080p.WEB-DL.H264.AAC", 1080
	if m.remux.Load() {
		b.Name, b.Info.Height, b.Info.Source = q.Title+".2000.720p.BluRay.REMUX.H264.AAC", 720, core.SourceRemux
	}
	return append(rs, b), nil
}

func (m *pageMedia) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	if r.ID == "B" && m.lost.Load() {
		return nil, core.ErrNotFound
	}
	return []byte("copy-" + r.ID), nil
}

func (m *pageMedia) Open(_ context.Context, id string, _ []byte) (core.MediaSource, error) {
	if id == "B" && m.dead.Load() {
		return nil, core.ErrNotFound
	}
	return &operabilitySource{id: id, body: m.body}, nil
}

var pageFilm = core.Title{
	Key: core.MovieKey(999), IDs: core.IDs{TMDB: 999}, Type: core.TypeMovie,
	Title: "Test Movie", Year: 2000, Language: "en", Runtime: 90 * time.Minute,
	Released: time.Unix(1, 0), HomeReleased: time.Unix(1, 0), HomeReleaseChecked: true,
}

func openPageApp(t *testing.T, dir string, media *pageMedia, protocol core.Protocol) (*App, *core.User, mountedClient) {
	t.Helper()
	ctx := t.Context()
	a := setupTestAppIn(t, dir, true, Options{FixtureMedia: media, FixtureTranscoder: &operabilityTranscoder{max: 4}}, func(c *config.Config) {
		c.Frontends = map[string]config.Frontend{string(protocol): {Enabled: true}}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin, c.Quality.Profiles[i].MaxSizeMBPerMin = 0, 0
		}
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	v, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.UpsertTitle(ctx, pageFilm, true); err != nil {
		t.Fatal(err)
	}
	if protocol == "jellyfin" || protocol == "emby" {
		product := "Jellyfin Web"
		if protocol == "emby" {
			product = "Emby"
		}
		return a, v, newMountedClient(ctx, t, a, v, protocol, product)
	}
	if protocol == "plex" {
		return a, v, newMountedClient(ctx, t, a, v, protocol, "Plex for Android")
	}
	inst, err := a.frontends.registry.Mount(ctx, protocol)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	dev := core.Device{ID: "dev-" + string(protocol)}
	token, err := grants.Issue(ctx, v.ID, nil, string(protocol), dev)
	if err != nil {
		t.Fatal(err)
	}
	if protocol == "vela" {
		if _, err := grants.IssueRefresh(ctx, "vela", token, dev); err != nil {
			t.Fatal(err)
		}
	}
	headers := map[string]string{
		"Authorization":                        "Bearer " + token,
		"X-" + string(protocol) + "-Device-Id": dev.ID,
		"Content-Type":                         "application/json",
	}
	if protocol == "silo" {
		headers["X-Silo-Client"] = "tv"
	}
	return a, v, mountedClient{t, ctx, inst.Handler(), headers}
}

type pageTrack struct{ Type, Language string }
type shownCopy struct {
	id    string
	audio []string
}

func (c mountedClient) readCopy(protocol core.Protocol) shownCopy {
	c.t.Helper()
	id := ids.RatingKeyGUID(pageFilm.Key)
	path := "/Items/" + id + "?Fields=MediaSources,MediaStreams"
	switch protocol {
	case "silo":
		path = "/api/v2/catalog/items/" + id
	case "vela":
		path = "/vela/v0/titles/" + id
	}
	body := c.call(http.MethodGet, path, "")
	var doc struct {
		MediaSources []struct {
			ID           string
			MediaStreams []pageTrack
		}
		Versions []struct {
			File  string      `json:"file_id"`
			Audio []pageTrack `json:"audio_tracks"`
		}
		MediaSummary struct{ Audio []pageTrack }
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		c.t.Fatal(err)
	}
	var out shownCopy
	tracks := doc.MediaSummary.Audio
	if len(doc.MediaSources) > 0 {
		out.id, tracks = doc.MediaSources[0].ID, doc.MediaSources[0].MediaStreams
	}
	if len(doc.Versions) > 0 && protocol == "silo" {
		out.id, tracks = doc.Versions[0].File, doc.Versions[0].Audio
	}
	for _, st := range tracks {
		if st.Type == "" || st.Type == "Audio" {
			out.audio = append(out.audio, st.Language)
		}
	}
	if protocol != "vela" && out.id == "" {
		c.t.Fatal("page has no source ID")
	}
	return out
}

func (c mountedClient) playCopy(a *App, v *core.User, protocol core.Protocol, source string) *core.PlaySession {
	c.t.Helper()
	id := ids.RatingKeyGUID(pageFilm.Key)
	switch protocol {
	case "silo":
		var caps struct {
			Installation string `json:"installation_id"`
		}
		if err := json.Unmarshal([]byte(c.call("GET", "/api/v2/playback/capabilities", "")), &caps); err != nil {
			c.t.Fatal(err)
		}
		c.call("POST", "/api/v2/playback/start", fmt.Sprintf(`{"protocol_version":3,"file_id":%q,"profile_id":"%d","installation_id":%q,"playback_attempt_id":%q,"client_capabilities":{"codecs_video":["h264"],"codecs_audio":["aac"],"containers":["mp4"]}}`, source, v.ID, caps.Installation, source))
	case "vela":
		// A new key each time: a repeated one answers with the start before it.
		c.call("POST", "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"page-%d","titleId":%q,"client":%s}`, time.Now().UnixNano(), id, startClient))
	default:
		c.call("POST", "/Items/"+id+"/PlaybackInfo", fmt.Sprintf(`{"IsPlayback":true,"EnableDirectPlay":true,"MediaSourceId":%q}`, source))
	}
	ps := a.playback.Sessions()
	if len(ps) != 1 || ps[0].Resolution == nil {
		c.t.Fatalf("sessions: %+v", ps)
	}
	return ps[0]
}

func seedPage(t *testing.T, dir string, protocol core.Protocol, half bool) *pageMedia {
	t.Helper()
	ctx := t.Context()
	media := &pageMedia{operabilityMedia: &operabilityMedia{tmdb: 999, relID: "A", body: make([]byte, 8<<20)}}
	a, v, c := openPageApp(t, dir, media, protocol)
	defer a.Close()
	source := ""
	if protocol == "silo" {
		source = c.readCopy(protocol).id
	}
	ps := c.playCopy(a, v, protocol, source)
	if ps.Resolution.Release.ID != "A" {
		t.Fatal("first play did not open A")
	}
	a.playback.Stop(ps.ID)
	if half {
		if err := a.state.Progress(ctx, v.ID, pageFilm.Key, pageFilm.Runtime/2, pageFilm.Runtime, "stopped"); err != nil {
			t.Fatal(err)
		}
	} else if err := a.state.Scrobble(ctx, v.ID, pageFilm.Key); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	media.both.Store(true)
	found, err := a.resolver.SearchReleases(ctx, &pageFilm, resolver.SearchOptions{Fresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if found.Winner != "B" {
		t.Fatalf("B must rank first, got %q", found.Winner)
	}
	for _, r := range found.Releases {
		if r.Release.ID == "B" {
			// The extra French track tells the two copies apart.
			info := core.CloneMediaInfo(ps.Info)
			info.Streams[0].Width, info.Streams[0].Height = 1920, 1080
			info.Streams = append(info.Streams, core.StreamInfo{Index: 2, Type: "audio", Language: "fra", Codec: "aac", Channels: 2})
			a.playback.RecordReleaseProbe(ctx, r.Release, []byte("copy-B"), info)
		}
	}
	return media
}

// The viewer has watched copy A, and a better copy B is there after a restart. The page
// changes to the copy that Play opens. In the middle of A both stay with it.
func TestPageAndPlayAgree(t *testing.T) {
	for _, p := range []core.Protocol{"jellyfin", "emby", "silo", "vela"} {
		for _, half := range []bool{false, true} {
			name, want := "finished", "B"
			if half {
				name, want = "half", "A"
			}
			t.Run(string(p)+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				media := seedPage(t, dir, p, half)
				a, v, c := openPageApp(t, dir, media, p)
				_, last, sel, ok := a.playback.ResumedVersion(t.Context(), v, pageFilm.Key, core.ClientCaps{Protocol: p})
				if !ok || last.ID != "A" || !core.IsAutoVersionSelector(sel) || a.playback.ResumeInProgress(t.Context(), v.ID, pageFilm.Key) != half {
					t.Fatalf("last %s selector %q ok %t half %t", last.ID, sel, ok, a.playback.ResumeInProgress(t.Context(), v.ID, pageFilm.Key))
				}
				first := c.readCopy(p)
				device := "device"
				if p == "vela" || p == "silo" {
					device = "dev-" + string(p)
				}
				caps := core.ClientCaps{Protocol: p, ClientID: frontend.PlaybackClientID(p, device)}
				if half {
					time.Sleep(time.Second) // nothing is to happen
				} else {
					for began := time.Now(); ; time.Sleep(20 * time.Millisecond) {
						if _, warm, _ := a.playback.WarmProbeRelease(v, caps, pageFilm.Key); warm == "B" {
							break
						} else if time.Since(began) > 30*time.Second {
							t.Fatalf("the page prepared %q, want B", warm)
						}
					}
				}
				second := c.readCopy(p)
				ps := c.playCopy(a, v, p, second.id)
				var tracks []string
				for _, st := range ps.Info.Streams {
					if st.Type == "audio" {
						tracks = append(tracks, st.Language)
					}
				}
				t.Logf("page %v then %v, Play opened %s %v", first.audio, second.audio, ps.Resolution.Release.ID, tracks)
				if ps.VersionPick != "" {
					t.Errorf("Auto was kept as the chosen version %q", ps.VersionPick)
				}
				expected := []string{"eng"}
				if !half {
					expected = append(expected, "fra")
				}
				if len(first.audio) == 0 || ps.Resolution.Release.ID != want || !slices.Equal(second.audio, tracks) || !slices.Equal(tracks, expected) {
					t.Errorf("wanted %s and matching tracks", want)
				}
			})
		}
	}
}
