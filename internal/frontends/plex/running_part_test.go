package plex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
)

// An app that reads an original file goes on with it while the database is away: from
// its first read on, the next one asks nothing. Nobody else gets in that way, and a new
// play of the title for the same app is looked up the whole way.
func TestTheNextPartOfARunningFileAsksForNothing(t *testing.T) {
	f, m := issue94Fixture(t, true, "open")
	const path = "/library/parts/1000000000000550/1759276800/file.mkv"
	down := false
	keeper := mediacheck.Keeper{Down: func() bool { return down }, Alone: func() bool { return true }, Now: time.Now, Window: time.Minute}
	read := func(target, token, client string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.RemoteAddr = "192.168.1.50:51000"
		r.Header.Set("X-Plex-Token", token)
		r.Header.Set("X-Plex-Client-Identifier", client)
		r.Header.Set("Range", "bytes=0-9")
		w := httptest.NewRecorder()
		play, credential := (Frontend{Server: f.srv}).Piece(r, false)
		if !keeper.Serve(f.srv, w, r, play, credential, false) {
			f.srv.ServeHTTP(w, r)
		}
		if w.Code != want || want == 206 && w.Body.Len() != 10 {
			t.Fatalf("%s for %s got %d with %d bytes, want %d, the database away: %v", target, client, w.Code, w.Body.Len(), want, down)
		}
	}
	read(path, ownerToken, "tv", 206)
	first, ok := m.SessionFor(ownerUser.ID, "tv", fightClub.Key)
	if !ok {
		t.Fatal("no play")
	}
	// Nothing can be looked up any more.
	f.catalog.mu.Lock()
	title := f.catalog.titles[fightClub.Key]
	delete(f.catalog.titles, fightClub.Key)
	f.catalog.mu.Unlock()
	down = true
	read(path, ownerToken, "tv", 206)
	read(path, ownerToken, "phone", 503)
	read(path, friendToken, "tv", 503)
	read("/library/parts/1000000000000551/1759276800/file.mkv", ownerToken, "tv", 503)

	// Back again, and the viewer may not see the title any more.
	down = false
	read(path, ownerToken, "tv", 404)
	down = true
	read(path, ownerToken, "tv", 503)

	down = false
	f.catalog.mu.Lock()
	f.catalog.titles[fightClub.Key] = title
	f.catalog.mu.Unlock()
	read(path, ownerToken, "tv", 206)
	m.Stop(first.ID)
	if _, ok := m.Session(first.ID); ok {
		t.Fatal("the play goes on")
	}
	read(path, ownerToken, "tv", 206)
	if next, ok := m.SessionFor(ownerUser.ID, "tv", fightClub.Key); !ok || next.ID == first.ID {
		t.Fatal("no new play")
	}
	down = true
	read(path, ownerToken, "tv", 206)
}

// startRunningPart gives the fixture the policies and the sessions of a real server.
func startRunningPart(t *testing.T, f *fixture, m *playback.Manager) *safety.Service {
	t.Helper()
	db := store.OpenTest(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,active,created_at,updated_at) VALUES(2,2002,'friend',1,0,0)`); err != nil {
		t.Fatal(err)
	}
	rules, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	f.srv.setTestPolicy(rules)
	active := func(context.Context, int64) (*core.Viewer, error) { return &friendUser, nil }
	broker, err := sessions.NewBroker(sessions.BrokerDeps{
		SurfacePolicy: func(core.Protocol) core.SessionPolicy { return SessionPolicy() },
		Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			title, err := f.catalog.Get(ctx, key)
			if err == nil && !rules.Allowed(&friendUser, title) {
				return nil, core.ErrNotFound
			}
			return title, err
		},
		Playback: m, Transcoder: fixtureTranscoder{f: f}, ActiveViewer: active,
		FreshPlay: rules.ConfirmAdmission, CurrentPlay: rules.ConfirmPlayback,
		CanPlay: rules.CanPlay, BitrateLimit: rules.BitrateLimit, Progress: fixtureProgress{f: f},
		OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Events:     sessions.NewEventBus(nil, active), Now: f.srv.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.usePlaybackBroker(sessions.BindSurface(broker, "plex"))
	return rules
}

func TestRunningPartRechecksWhereTheViewerIs(t *testing.T) {
	f, m := issue94Fixture(t, true, "open")
	rules := startRunningPart(t, f, m)
	if err := rules.Put(t.Context(), friendUser.ID, safety.Policy{RemoteDisabled: true}); err != nil {
		t.Fatal(err)
	}
	const path = "/library/parts/1000000000000550/1759276800/file.mkv"
	down := false
	keeper := mediacheck.Keeper{Down: func() bool { return down }, Alone: func() bool { return true }, Now: time.Now, Window: time.Minute}
	read := func(name string, remote bool, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "192.168.1.50:51000"
		if remote {
			r.RemoteAddr = "203.0.113.10:51000"
		}
		r.Header.Set("X-Plex-Token", friendToken)
		r.Header.Set("X-Plex-Client-Identifier", "tv")
		r.Header.Set("Range", "bytes=0-9")
		w := httptest.NewRecorder()
		p, credential := (Frontend{Server: f.srv}).Piece(r, remote)
		if !keeper.Serve(f.srv, w, r, p, credential, remote) {
			f.srv.ServeHTTP(w, r)
		}
		if w.Code != want || want == http.StatusPartialContent && w.Body.Len() != 10 {
			t.Errorf("%s: status %d, want %d, body %q", name, w.Code, want, w.Body.String())
		}
	}
	read("first read at home", false, http.StatusPartialContent)
	read("next read outside", true, http.StatusForbidden)
	read("back at home", false, http.StatusPartialContent)
	down = true
	read("outside during outage", true, http.StatusServiceUnavailable)
	read("back at home during outage", false, http.StatusPartialContent)
}

// A right that is taken away in the middle of a file counts at the next range, as if the
// file were opened anew.
func TestARunningPartEndsWithTheRightToIt(t *testing.T) {
	const part = "/library/parts/1000000000000550/1759276800/file.mkv"
	for _, tc := range []struct {
		name string
		take func(*fixture, *safety.Service) error
		want int
	}{
		{"signed out, or the account switched off", func(f *fixture, _ *safety.Service) error {
			f.srv.setTestAuth(&fakeAuth{users: map[string]core.User{ownerToken: ownerUser}})
			return nil
		}, http.StatusUnauthorized},
		{"the title is blocked", func(_ *fixture, rules *safety.Service) error {
			return rules.Put(t.Context(), friendUser.ID, safety.Policy{BlockedGenres: fightClub.Genres})
		}, http.StatusNotFound},
		{"playing is not allowed from here", func(_ *fixture, rules *safety.Service) error {
			return rules.Put(t.Context(), friendUser.ID, safety.Policy{RemoteDisabled: true})
		}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, m := issue94Fixture(t, true, "open")
			rules := startRunningPart(t, f, m)
			keeper := mediacheck.Keeper{Down: func() bool { return false }, Alone: func() bool { return true }, Now: time.Now, Window: time.Minute}
			read := func(when string, want int) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, part, nil)
				r.RemoteAddr = "203.0.113.10:51000"
				r.Header.Set("X-Plex-Token", friendToken)
				r.Header.Set("X-Plex-Client-Identifier", "tv")
				r.Header.Set("Range", "bytes=0-9")
				w := httptest.NewRecorder()
				p, credential := (Frontend{Server: f.srv}).Piece(r, true)
				if !keeper.Serve(f.srv, w, r, p, credential, true) {
					f.srv.ServeHTTP(w, r)
				}
				if w.Code != want {
					t.Errorf("%s: status %d, want %d", when, w.Code, want)
				}
			}
			read("first", http.StatusPartialContent)
			read("next", http.StatusPartialContent)
			if err := tc.take(f, rules); err != nil {
				t.Fatal(err)
			}
			read("without the right", tc.want)
		})
	}
}
