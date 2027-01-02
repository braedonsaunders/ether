package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/sessions"
)

type episodeCopies struct{ startMedia }

func (m episodeCopies) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	rows, _ := m.startMedia.Search(ctx, q)
	a, b := rows[0], rows[0]
	a.Name += "-ONE"
	b.ID, b.GUID, b.Name = b.ID+"-two", b.GUID+"-two", b.Name+"-TWO"
	if q.Episode == 2 {
		b.Name = strings.Replace(b.Name, "720p", "1080p", 1)
		b.Info.Height = 1080
	}
	return []core.Release{a, b}, nil
}

func (w *startWorld) listedEpisode(n int) core.RatingKey {
	t := w.t
	key := core.EpisodeKey(9201, 1, n)
	w.title(key, fmt.Sprintf("Episode %d", n), "Drama")
	title, err := w.catalog.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if done := w.resolver.RefillSearchCache(title); done != nil {
		<-done
	}
	return key
}

func (w *startWorld) checkEpisodeChoice(protocol core.Protocol, key core.RatingKey, wantPick bool) string {
	t := w.t
	t.Helper()
	ps, ok := w.playback.SessionForSurfaceClient(string(protocol), w.viewer.ID, frontend.PlaybackClientID(protocol, "dev-"+string(protocol)), key)
	if !ok || ps.SourceReleaseID() == "" {
		t.Fatal("no playing release")
	}
	if (ps.VersionPick != "") != wantPick {
		t.Errorf("version pick %q, want explicit=%v", ps.VersionPick, wantPick)
	}
	for _, k := range []core.RatingKey{key, core.ShowKey(9201)} {
		choice, found := w.resolver.ViewerChoiceFor(w.viewer.ID, k)
		if found != wantPick || found && k == key && choice.Release.ID != ps.SourceReleaseID() {
			t.Errorf("key %d: saved=%v selector=%q release=%q, want explicit=%v", k, found, choice.Selector, choice.Release.ID, wantPick)
		}
	}
	return ps.SourceReleaseID()
}

type failingEpisodes struct {
	episodeCopies
	failed atomic.Bool
}

type failingEpisodeSource struct {
	*operabilitySource
	failed *atomic.Bool
}

func (m *failingEpisodes) Open(ctx context.Context, id string, data []byte) (core.MediaSource, error) {
	src, err := m.startMedia.Open(ctx, id, data)
	if err != nil || strings.HasSuffix(id, "-two") {
		return src, err
	}
	return &failingEpisodeSource{src.(*operabilitySource), &m.failed}, nil
}

func (s *failingEpisodeSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if s.failed.Load() {
		return 0, core.ErrArticleMissing
	}
	return s.operabilitySource.ReadAtContext(ctx, p, off)
}

func (s *failingEpisodeSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), p, off)
}

type convertedEpisode struct{ *operabilityTranscoder }

func (c convertedEpisode) Decide(info core.MediaInfo, caps core.ClientCaps, _ core.DecideOptions) core.Decision {
	return c.operabilityTranscoder.Decide(info, caps, core.DecideOptions{})
}

func (w *startWorld) watchSiloEpisode(key core.RatingKey, allow *bool, picked bool) string {
	t := w.t
	t.Helper()
	more := ""
	if allow != nil {
		more = fmt.Sprintf(`,"allow_alternate_versions":%t`, *allow)
	}
	code, body := w.siloPlayWithOptions(key, more)
	var p struct {
		ID   string                                `json:"session_id"`
		Plan struct{ Stream struct{ URL string } } `json:"playback_plan"`
	}
	if code != 201 || json.Unmarshal([]byte(body), &p) != nil || p.ID == "" {
		t.Fatalf("start %d %.500s", code, body)
	}
	if code, _ := w.call("GET", "/silo"+p.Plan.Stream.URL, "", w.siloHeaders()); code >= 300 {
		t.Fatalf("stream %d", code)
	}
	path := "/silo/api/v2/playback/" + p.ID
	for n := 1; n <= 6; n++ {
		msg := fmt.Sprintf(`{"installation_id":%q,"sequence":%d,"position":%d,"is_paused":false}`, w.siloID, n, n*60)
		if code, body := w.call("POST", path+"/progress", msg, w.siloHeaders()); code != 200 {
			t.Fatalf("progress %d %s", code, body)
		}
	}
	got := w.checkEpisodeChoice("silo", key, picked)
	if allow != nil {
		id := w.frontends.broker.PlayIDFor(p.ID)
		input := w.playback.InputURL(id)
		w.opts.FixtureMedia.(*failingEpisodes).failed.Store(true)
		resp, err := http.Get(input)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		// The opening bytes may already be buffered.
		if n >= 8<<20 {
			t.Fatalf("failed input still delivered %d bytes", n)
		}
		err = w.playback.FailoverInput(t.Context(), id, input, 0)
		ps, _ := w.playback.Session(id)
		if switched := ps != nil && ps.SourceReleaseID() != got; switched != *allow {
			t.Errorf("switched=%t, allow=%t, error=%v", switched, *allow, err)
		}
	}
	if code, body := w.call("DELETE", path, `{"stop_id":"stop","installation_id":"`+w.siloID+`"}`, w.siloHeaders()); code != 200 {
		t.Fatalf("stop %d %s", code, body)
	}
	return got
}

func TestSiloListedAutoChoice(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  int
		pin  bool
	}{{"keep file", 0, false}, {"allow alternates", 0, false}, {"auto", 0, false}, {"picked", 1, false}, {"pin changed", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			fail := tc.name == "keep file" || tc.name == "allow alternates"
			opts := Options{FixtureMedia: episodeCopies{startMedia{newLocalClientsRemoteMedia()}}}
			if fail {
				opts.FixtureMedia = &failingEpisodes{episodeCopies: opts.FixtureMedia.(episodeCopies)}
				opts.FixtureTranscoder = convertedEpisode{&operabilityTranscoder{max: 64}}
			}
			w := startWorldWithMedia(t, opts)
			w.title(core.ShowKey(9201), "Show Drama", "Drama")
			key := w.listedEpisode(1)
			w.siloPage(key)
			offers, err := sessions.NewSourceOffers(w.db, w.frontends.broker, "silo")
			if err != nil {
				t.Fatal(err)
			}
			scope := frontend.VersionScope{Viewer: w.viewer, Device: core.Device{ID: "dev-silo"}, Protocol: "silo"}
			play := func(key core.RatingKey, index int) string {
				code, body := w.call("GET", "/silo/api/v2/watch/"+ids.RatingKeyGUID(key), "", w.siloHeaders())
				var list struct {
					Versions []struct {
						FileID string `json:"file_id"`
					}
				}
				if code != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list.Versions) <= index {
					t.Fatalf("list %d %.900s", code, body)
				}
				w.silo[key] = list.Versions[index].FileID
				offer, err := offers.Resolve(t.Context(), scope, w.silo[key])
				if err != nil || offer.Target.ListedRelease == "" {
					t.Fatalf("missing listed release %v %+v", err, offer.Target)
				}
				if tc.pin {
					// Change the owner's pin after Silo received the file ID.
					m := episodeCopies{startMedia{newLocalClientsRemoteMedia()}}
					copies, _ := m.Search(t.Context(), core.SearchRequest{Title: "Show Drama", IDs: core.IDs{TMDB: 9201}, Season: 1, Episode: 1})
					other := copies[1]
					if other.ID == offer.Target.ListedRelease {
						other = copies[0]
					}
					if _, err := w.resolver.Pin(t.Context(), key, "Episode 1", other, ""); err != nil {
						t.Fatal(err)
					}
				}
				var alternates *bool
				if fail {
					allow := tc.name == "allow alternates"
					alternates = &allow
				}
				got := w.watchSiloEpisode(key, alternates, index != 0)
				if got != offer.Target.ListedRelease {
					t.Errorf("served %q, listed %q", got, offer.Target.ListedRelease)
				}
				return got
			}
			play(key, tc.row)
			if tc.name == "auto" {
				if got := play(w.listedEpisode(2), 0); !strings.HasSuffix(got, "-two") {
					t.Errorf("next episode opened %q, want 1080p", got)
				}
			}
		})
	}
}

func TestJellyfinListedAutoChoice(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprint("changed ", changed), func(t *testing.T) {
			m := episodeCopies{startMedia{newLocalClientsRemoteMedia()}}
			w := startWorldWithMedia(t, Options{FixtureMedia: m})
			w.title(core.ShowKey(9201), "Show Drama", "Drama")
			key := w.listedEpisode(1)
			guid := ids.RatingKeyGUID(key)
			user, _ := ids.GUID(ids.User, w.viewer.ID)
			headers := w.jellyfinHeaders()
			code, body := w.call("GET", "/jellyfin/Users/"+user+"/Items/"+guid+"?Fields=MediaSources", "", headers)
			var list struct{ MediaSources []struct{ ID string } }
			if code != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list.MediaSources) == 0 || list.MediaSources[0].ID != guid {
				t.Fatalf("sources %d %+v", code, list)
			}
			if changed {
				copies, _ := m.Search(t.Context(), core.SearchRequest{Title: "Show Drama", IDs: core.IDs{TMDB: 9201}, Season: 1, Episode: 1})
				if _, err := w.resolver.Pin(t.Context(), key, "Episode 1", copies[1], ""); err != nil {
					t.Fatal(err)
				}
			}
			code, body = w.call("POST", "/jellyfin/Items/"+guid+"/PlaybackInfo", `{"IsPlayback":true,"MediaSourceId":"`+list.MediaSources[0].ID+`","DeviceProfile":{"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"h264","AudioCodec":"aac"}]}}`, headers)
			var p struct {
				PlaySessionID string
				MediaSources  []struct{ Path, DirectStreamURL string }
			}
			if code != 200 || json.Unmarshal([]byte(body), &p) != nil || len(p.MediaSources) == 0 {
				t.Fatalf("play %d %.500s", code, body)
			}
			stream := p.MediaSources[0].DirectStreamURL
			if stream == "" {
				stream = p.MediaSources[0].Path
			}
			if code, _ := w.call("GET", stream, "", headers); code >= 300 {
				t.Fatalf("stream %d", code)
			}
			for n := 1; n <= 6; n++ {
				msg := fmt.Sprintf(`{"PlaySessionId":%q,"ItemId":%q,"PositionTicks":%d}`, p.PlaySessionID, guid, int64(n)*600000000)
				if code, body := w.call("POST", "/jellyfin/Sessions/Playing/Progress", msg, headers); code != 204 {
					t.Fatalf("progress %d %s", code, body)
				}
			}
			if got := w.checkEpisodeChoice("jellyfin", key, false); strings.HasSuffix(got, "-two") != changed {
				t.Errorf("changed=%v, played %q", changed, got)
			}
		})
	}
}
