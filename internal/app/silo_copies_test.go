package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/sessions"
)

type siloCopies struct{ startMedia }

func (m siloCopies) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	rows, _ := m.startMedia.Search(ctx, q)
	a, b := rows[0], rows[0]
	a.ID, a.GUID = "first", "first"
	b.ID, b.GUID = "second", "second"
	b.Protocol, b.InfoHash = core.ProtocolTorrent, strings.Repeat("b", 40)
	return []core.Release{a, b}, nil
}

func (siloCopies) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte(r.ID), nil
}

func (siloCopies) Check(_ context.Context, data []byte) (bool, error) {
	if string(data) == "first" {
		return false, core.ErrSourceUnavailable
	}
	return true, nil
}

func (m siloCopies) CheckRelease(ctx context.Context, _ string, data []byte) (bool, error) {
	return m.Check(ctx, data)
}

func TestSiloWatchKeepsPlayedCopy(t *testing.T) {
	t.Setenv("ETHER_SOURCE_PREFERENCE", "usenet")
	w := startWorldWithMedia(t, Options{FixtureMedia: siloCopies{startMedia{newLocalClientsRemoteMedia()}}})
	key := core.MovieKey(999)
	w.title(key, "Fixture", "")
	w.siloPage(key)
	headers := w.siloHeaders()
	delete(headers, "X-Silo-Client")
	headers["User-Agent"] = "Silo/1.0"
	code, body := w.call("POST", "/silo/api/v2/playback/start", `{"protocol_version":3,"file_id":"`+w.silo[key]+`","installation_id":"`+w.siloID+`","playback_attempt_id":"play","client_capabilities":{"codecs_video":["h264","hevc"],"codecs_audio":["aac"],"containers":["mp4"],"hdr":true,"max_resolution":"2160p"}}`, headers)
	var start struct {
		Session string `json:"session_id"`
		Plan    struct {
			Stream struct{ URL string } `json:"stream"`
		} `json:"playback_plan"`
	}
	if code != 201 || json.Unmarshal([]byte(body), &start) != nil || start.Session == "" {
		t.Fatalf("play %d %.500s", code, body)
	}
	if code, _ := w.call("GET", "/silo"+start.Plan.Stream.URL, "", headers); code >= 400 {
		t.Fatalf("stream %d", code)
	}
	ps, ok := w.playback.SessionForSurfaceClient("silo", w.viewer.ID, frontend.PlaybackClientID("silo", "dev-silo"), key)
	if !ok || ps.SourceReleaseID() != "second" {
		t.Fatalf("wrong session: found=%v release=%s", ok, ps.SourceReleaseID())
	}
	w.checkSiloCopy(key, headers, "while playing")
	if code, body := w.call("DELETE", "/silo/api/v2/playback/"+start.Session, `{"stop_id":"stop","installation_id":"`+w.siloID+`"}`, headers); code != 200 {
		t.Fatalf("stop %d %s", code, body)
	}
	w.checkSiloCopy(key, headers, "after stop")
}

func (w *startWorld) checkSiloCopy(key core.RatingKey, headers map[string]string, when string) {
	t := w.t
	code, body := w.call("GET", "/silo/api/v2/watch/"+ids.RatingKeyGUID(key), "", headers)
	var page struct {
		Versions []struct {
			FileID string `json:"file_id"`
		}
	}
	if code != 200 || json.Unmarshal([]byte(body), &page) != nil {
		t.Fatalf("watch %s %d %.500s", when, code, body)
	}
	offers, err := sessions.NewSourceOffers(w.db, w.frontends.broker, "silo")
	if err != nil {
		t.Fatal(err)
	}
	scope := frontend.VersionScope{Viewer: w.viewer, Device: core.Device{ID: "dev-silo"}, Protocol: "silo"}
	var listed []string
	for _, row := range page.Versions {
		offer, err := offers.Resolve(t.Context(), scope, row.FileID)
		if err != nil {
			t.Fatal(err)
		}
		listed = append(listed, offer.Target.ListedRelease)
	}
	if len(listed) == 0 || listed[0] != "second" {
		t.Errorf("watch %s listed %q, want played copy first", when, listed)
	}
}
