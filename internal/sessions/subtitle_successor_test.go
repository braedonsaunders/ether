package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Jellyfin Web leaves a burned-in PGS track by setting the text track on the
// play it has while it asks for a new one, stops the old one, and then asks
// the old address for the words. Real Jellyfin's subtitle address belongs to
// no play, so it answers.
func TestSubtitleAddressOfAReplacedPlayAnswersFromItsSuccessor(t *testing.T) {
	ctx := context.Background()
	const film = "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello, citizen.\n"
	item := core.MovieKey(1)
	viewer := &core.Viewer{ID: 2}
	tv := core.Device{ID: "tv"}
	access := frontend.SessionAccess{Viewer: viewer, Device: tv, Protocol: "jellyfin"}

	type rig struct {
		b       *Broker
		source  *revisionSource
		allowed bool
		signed  bool
	}
	newRig := func(t *testing.T) *rig {
		t.Helper()
		r := &rig{source: &revisionSource{Reader: bytes.NewReader(nil), id: "release", name: "film.mkv", size: 100}, allowed: true, signed: true}
		p := &revisionPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, source: r.source}
		active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
		events := NewEventBus(nil, active)
		t.Cleanup(events.Close)
		b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			if !r.allowed {
				return nil, core.ErrNotFound
			}
			return &core.Title{Key: k}, nil
		}, Playback: p, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Events: events,
			DeviceSignedIn: func(_ context.Context, id int64, surface frontend.Protocol, device string) (bool, error) {
				return r.signed && id == viewer.ID && surface == "jellyfin" && device == tv.ID, nil
			},
			ExtractSubtitle: func(_ context.Context, _ string, _ int, _ string, w io.Writer) error {
				_, err := io.WriteString(w, film)
				return err
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		r.b = b
		return r
	}
	openFor := func(t *testing.T, r *rig, viewer *core.Viewer, device core.Device, item core.RatingKey) frontend.Session {
		t.Helper()
		plan, err := r.b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", Item: item, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}})
		if err != nil {
			t.Fatal(err)
		}
		session, err := r.b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: "jellyfin", PlanID: plan.ID})
		if err != nil {
			t.Fatal(err)
		}
		ps, ok := r.b.deps.Playback.Session(r.b.sessions[session.ID].playID)
		if !ok {
			t.Fatal("no play")
		}
		ps.Info.Streams = []core.StreamInfo{{Index: 2, Type: "subtitle", Codec: "subrip", Language: "eng"}}
		return session
	}
	open := func(t *testing.T, r *rig, device core.Device) frontend.Session {
		t.Helper()
		return openFor(t, r, viewer, device, item)
	}
	// playing opens a play, takes its subtitle address as htmlVideoPlayer asks
	// for it, and reports that the film runs.
	playing := func(t *testing.T, r *rig) (frontend.Session, string) {
		t.Helper()
		session := open(t, r, tv)
		path, err := r.b.SubtitleURL(ctx, access, session.ID, 2, "vtt")
		if err != nil {
			t.Fatal(err)
		}
		if err := r.b.Report(ctx, access, session.ID, frontend.Timeline{Started: true, PlaybackID: session.ID, State: "playing", Position: time.Minute, Duration: time.Hour}); err != nil {
			t.Fatal(err)
		}
		return session, strings.Replace(path, ".vtt", ".js", 1)
	}
	ask := func(r *rig, path string) (int, string) {
		w := httptest.NewRecorder()
		r.b.ServeMedia(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.String()
	}
	stop := func(t *testing.T, r *rig, id string) {
		t.Helper()
		if err := r.b.Stop(frontend.ByViewer(ctx), access, id); err != nil {
			t.Fatal(err)
		}
	}
	words := func(t *testing.T, r *rig, path string) {
		t.Helper()
		if code, body := ask(r, path); code != http.StatusOK || !strings.Contains(body, "Hello, citizen.") {
			t.Fatalf("old subtitle address: %d %s", code, body)
		}
	}
	refused := func(t *testing.T, r *rig, path string) {
		t.Helper()
		if code, body := ask(r, path); code != http.StatusNotFound || strings.Contains(body, "citizen") {
			t.Fatalf("old subtitle address: %d %s", code, body)
		}
	}
	t.Run("stopped after the switch", func(t *testing.T) {
		r := newRig(t)
		old, path := playing(t, r)
		open(t, r, tv)
		words(t, r, path)
		stop(t, r, old.ID)
		words(t, r, path)
	})
	t.Run("superseded by the switch", func(t *testing.T) {
		r := newRig(t)
		open(t, r, tv)
		var first string
		for id := range r.b.sessions {
			first = id
		}
		path, err := r.b.SubtitleURL(ctx, access, first, 2, "vtt")
		if err != nil {
			t.Fatal(err)
		}
		open(t, r, tv)
		if _, still := r.b.sessions[first]; still {
			t.Fatal("the first play was not superseded")
		}
		words(t, r, path)
	})
	// On a cluster a server hears its own announcement of the play it retired.
	t.Run("superseded on a cluster", func(t *testing.T) {
		r := newRig(t)
		first := open(t, r, tv)
		path, err := r.b.SubtitleURL(ctx, access, first.ID, 2, "vtt")
		if err != nil {
			t.Fatal(err)
		}
		open(t, r, tv)
		data, err := json.Marshal(remoteRetired{ID: first.ID, ViewerID: viewer.ID, Protocol: "jellyfin", DeviceID: tv.ID, Item: item})
		if err != nil {
			t.Fatal(err)
		}
		(&brokerCluster{broker: r.b}).receiveRetired(data)
		words(t, r, path)
	})
	// ended is a play that was stopped after another one was opened in its place.
	ended := func(t *testing.T, r *rig) string {
		t.Helper()
		old, path := playing(t, r)
		open(t, r, tv)
		stop(t, r, old.ID)
		return path
	}
	t.Run("another grant", func(t *testing.T) {
		r := newRig(t)
		parts := strings.Split(ended(t, r), "/")
		parts[4] = "not-the-grant"
		refused(t, r, strings.Join(parts, "/"))
	})
	t.Run("nothing plays", func(t *testing.T) {
		r := newRig(t)
		old, path := playing(t, r)
		stop(t, r, old.ID)
		refused(t, r, path)
	})
	for name, next := range map[string]struct {
		viewer *core.Viewer
		device core.Device
		item   core.RatingKey
	}{
		"only another viewer plays it":   {&core.Viewer{ID: 3}, tv, item},
		"only another device plays it":   {viewer, core.Device{ID: "phone"}, item},
		"the device plays another title": {viewer, tv, core.MovieKey(2)},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			old, path := playing(t, r)
			stop(t, r, old.ID)
			openFor(t, r, next.viewer, next.device, next.item)
			refused(t, r, path)
		})
	}
	t.Run("another file", func(t *testing.T) {
		r := newRig(t)
		old, path := playing(t, r)
		r.source.id = "other-release"
		open(t, r, tv)
		stop(t, r, old.ID)
		refused(t, r, path)
	})
	t.Run("title no longer visible", func(t *testing.T) {
		r := newRig(t)
		path := ended(t, r)
		r.allowed = false
		refused(t, r, path)
	})
	t.Run("after sign-out", func(t *testing.T) {
		r := newRig(t)
		path := ended(t, r)
		words(t, r, path)
		r.signed = false
		refused(t, r, path)
	})
	t.Run("nothing but subtitles", func(t *testing.T) {
		r := newRig(t)
		parts := strings.Split(ended(t, r), "/")
		for _, piece := range []string{"file", "stream", "master.m3u8", "base/index.m3u8"} {
			refused(t, r, strings.Join(parts[:5], "/")+"/"+piece)
		}
	})
}
