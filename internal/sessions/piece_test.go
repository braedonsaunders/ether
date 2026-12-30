package sessions

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

// Exercise the questions shared by the media handlers. The byte source is
// replaced by one write, so no listener, encoder or clock tick is needed.
func TestRunningPiece(t *testing.T) {
	for _, app := range []string{"plex", "jellyfin", "emby", "silo", "vela", "xtream", "m3u"} {
		t.Run(app, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			start := time.Date(2026, 1, 1, 8, 50, 0, 0, time.UTC)
			now := start
			clock := func() time.Time { return now }
			db := store.OpenTest(t)
			_, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,active,created_at,updated_at) VALUES(2,42,'viewer',1,0,0)`)
			must(err)
			_, err = db.ExecContext(ctx, `INSERT INTO auth_tokens(token_hash,user_id,source,created_at) VALUES(?,2,'friend',0)`, auth.HashToken("account"))
			must(err)
			users, err := auth.New(ctx, db, auth.Options{Now: func() time.Time { return start }})
			must(err)
			defer users.Close()
			rules, err := safety.New(ctx, db)
			must(err)
			policy := safety.Policy{RemoteDisabled: true, KidProfile: true, StopAtBedtime: true, Timezone: "UTC", AllowedHours: []int{8}, DailyMinutesSchoolDay: 2, DailyMinutesWeekend: 2}
			must(rules.Put(ctx, 2, policy))
			grants, err := identity.NewGrants(db, users, time.Hour, func() time.Time { return start })
			must(err)
			defer grants.ViewerTimes().Close(ctx)
			device := core.Device{ID: "screen"}
			token, err := grants.Issue(ctx, 2, nil, app, device)
			must(err)
			ref, viewer, err := grants.GrantReference(ctx, app, token)
			must(err)

			live := &policyLive{allowed: true}
			key := core.MovieKey(9)
			session := &brokerSession{public: frontend.Session{ID: "running", Item: key, Protocol: frontend.Protocol(app), ViewerID: 2, Device: device}, playID: "play", format: frontend.StreamHLS, grant: "link"}
			var itemErr error
			b := &Broker{sessions: map[string]*brokerSession{"running": session}, deps: BrokerDeps{
				Now: clock, CurrentPlay: rules.ConfirmPlayback, Live: live,
				MediaLookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: key}, itemErr
				},
			}}
			grants.OnForget = b.ForgetPieces
			path := "/sessions/media/running/link/base/1.ts"
			var scope string
			switch app {
			case "silo":
				path = "/api/v2/playback/transcode/running/segment/1.ts"
			case "vela":
				_, err = grants.IssueRefresh(ctx, app, token, device)
				must(err)
				scope, err = grants.GrantScope(ctx, app, token, device)
				must(err)
			case "emby", "jellyfin":
				path = "/Videos/" + ids.RatingKeyGUID(key) + "/hls1/1.ts?PlaySessionId=running&MediaGrant=link"
			case "xtream", "m3u":
				session.live = true
				session.format = ""
				session.public.Channel = "news"
				session.lazyKeys = []string{lazyHash("signed") + "/"}
				path = frontend.LazyStreamPathPrefix + "signed/live/1.ts"
			case "plex":
				path = "/video/:/transcode/universal/session/running/base/1.ts"
				session.piece = new(mediacheck.Play)
			}
			door := startup.NewDatabaseOutage()
			alone, remote, moved := true, false, false
			keeper := mediacheck.Keeper{Down: door.Down, Alone: func() bool { return alone }, Now: clock, Window: 45 * time.Second}
			credential := ""
			door.SetMedia(func(next http.Handler, w http.ResponseWriter, r *http.Request) bool {
				p, k := b.Piece(r)
				if app == "plex" && r.URL.Path == path {
					p, k = session.piece, "account"
				}
				if credential != "" {
					k = credential
				}
				return keeper.Serve(next, w, r, p, k, remote)
			})
			check := func(ctx context.Context) error {
				var err error
				switch app {
				case "plex":
					var receipt auth.Acceptance
					_, receipt, err = users.Accept(ctx, "account")
					if err == nil {
						err = users.ReceiptCurrent(ctx, receipt)
					}
				case "silo":
					_, _, err = grants.ResolveDevice(ctx, app, token, device)
				case "vela":
					_, err = grants.GrantScopeCurrent(ctx, app, scope, device)
				case "xtream", "m3u":
					err = grants.ValidateGrantReference(ctx, app, ref, 2)
				default:
					_, err = grants.Resolve(ctx, app, token)
				}
				if err != nil {
					return err
				}
				return b.mediaRefusal(ctx, viewer, session)
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := check(r.Context()); err != nil {
					http.NotFound(w, r)
					return
				}
				if moved {
					b.ForgetPieces(2)
				}
				_, _ = w.Write([]byte("piece"))
			})
			gate := &startup.Gate{Tracker: startup.NewTracker("test", clock), DatabaseOutage: func() *startup.DatabaseOutage { return door }}
			gate.Open(handler)
			read := func(want int) {
				t.Helper()
				w := httptest.NewRecorder()
				r := httptest.NewRequest("GET", path, nil)
				r.Header.Set("Authorization", "Bearer "+token)
				r.Header.Set("X-Silo-Device-Id", device.ID)
				gate.ServeHTTP(w, r)
				if w.Code != want || want == 503 && w.Header().Get("Retry-After") == "" || (want == 200) != (w.Body.String() == "piece") {
					t.Fatalf("at %s down=%t remote=%t alone=%t status %d want %d, retry %q body %q", now, door.Down(), remote, alone, w.Code, want, w.Header().Get("Retry-After"), w.Body.String())
				}
			}
			door.SetReachable(false)
			read(503)
			door.SetReachable(true)
			read(200)
			door.SetReachable(false)
			read(200)
			for _, other := range []string{"/browse", "/sessions/media/foreign/link/1.ts"} {
				w := httptest.NewRecorder()
				gate.ServeHTTP(w, httptest.NewRequest("GET", other, nil))
				if w.Code != 503 || w.Header().Get("Retry-After") == "" {
					t.Fatalf("gate let through %s", other)
				}
			}
			credential = "another"
			read(503)
			credential = ""
			now = start.Add(45 * time.Second)
			alone = false
			read(503)
			alone = true
			read(200)
			remote = true
			read(404)
			remote = false
			read(200) // A different address did not revoke the grant.
			door.SetReachable(true)
			read(200)
			door.SetReachable(false)
			now = start.Add(10 * time.Minute)
			read(404)
			now = start
			door.SetReachable(true)
			read(200)
			moved = true
			read(200) // No borrowed answers were used.
			moved = false
			door.SetReachable(false)
			read(503)
			door.SetReachable(true)
			read(200)
			itemErr, live.allowed = core.ErrUnauthorized, false
			read(404)
			door.SetReachable(false)
			read(503)
			itemErr, live.allowed = nil, true
			door.SetReachable(true)
			// Another server takes the permission away while this one can't read it:
			// it ends with the first answer, and without one when the window is over.
			for _, back := range []bool{true, false} {
				read(200)
				door.SetReachable(false)
				itemErr, live.allowed = core.ErrUnauthorized, false
				now = start.Add(45*time.Second - 1)
				alone = false
				read(200)
				if back {
					door.SetReachable(true)
					read(404)
				} else {
					now = start.Add(45 * time.Second)
					read(503)
					door.SetReachable(true)
					read(404)
				}
				itemErr, live.allowed, alone, now = nil, true, true, start
			}
			_, err = rules.EnforceLimits(ctx, viewer, policy, []safety.LimitStream{{ID: "running", Playing: true}}, start.Add(-time.Minute), start)
			must(err)
			read(200)
			door.SetReachable(false)
			rules.CountOffline(2, start, start.Add(time.Minute))
			now = start.Add(time.Minute)
			read(404)
			door.SetReachable(true)
			rules.FlushOffline(ctx)
			status, err := rules.WatchStatus(ctx, 2, policy, now)
			must(err)
			if !status.Exhausted {
				t.Fatal("watch time lost")
			}
			now = start.Add(24*time.Hour + 10*time.Minute)
			policy.StopAtBedtime = false
			must(rules.Put(ctx, 2, policy))
			read(200) // Already playing, outside allowed hours.
			door.SetReachable(false)
			read(200)
			door.SetReachable(true)
			read(200)
			door.SetReachable(false)
			_, err = grants.SignOutViewer(ctx, 2)
			must(err)
			read(503)
		})
	}
}

func TestMarkedXtreamEntryTakesOver(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := func() time.Time { return time.Unix(1000, 0) }
	db := store.OpenTest(t)
	_, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,username,title,active,created_at,updated_at,stream_limit) VALUES(1,'viewer','Viewer',1,0,0,1)`)
	must(err)
	_, err = db.ExecContext(ctx, `INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires) VALUES('grant',1,'xtream','screen','','','',0,0,?)`, now().Add(time.Hour).UnixMilli())
	must(err)
	u := &core.Viewer{ID: 1}
	active := func(context.Context, int64) (*core.Viewer, error) { return u, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	preview := false
	b, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy, Now: now, Live: &fakeLive{}, Events: events,
		Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2}, Progress: &fakeProgress{}, ActiveViewer: active,
		CanPlay: func(*core.Viewer, bool, time.Time) bool { return true },
		PreviewPlay: func(context.Context, *core.Viewer, bool, time.Time, bool) (*core.Viewer, error) {
			preview = true
			return u, nil
		},
		BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
			return nil, core.ErrNotFound
		},
	})
	must(err)
	defer b.Close(ctx)
	lazy, err := NewLazyStreams(db, b, "xtream", xtreamGrants{}, time.Hour, func(*http.Request) bool { return false })
	must(err)
	must(EnableStatelessLazyLinks(lazy, []byte("test")))
	path, err := lazy.Issue(ctx, "password", frontend.PlanRequest{Protocol: "xtream", Viewer: u, Device: core.Device{ID: "screen"}, Channel: "channel"})
	must(err)
	entry := func(t *testing.T, method string, running bool) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, nil)
		p, key := b.Piece(r)
		k := mediacheck.Keeper{Down: func() bool { return false }, Now: now, Window: 45 * time.Second}
		if marked := k.Serve(lazy, w, r, p, key, false); marked != running {
			t.Fatalf("marked %t, want %t", marked, running)
		} else if !marked {
			lazy.ServeHTTP(w, r)
		}
		if w.Code != 200 {
			t.Fatalf("%s entry returned %d", method, w.Code)
		}
	}
	entry(t, "GET", false)
	t.Run("HEAD previews", func(t *testing.T) {
		preview = false
		entry(t, "HEAD", true)
		if !preview {
			t.Fatal("HEAD did not preview")
		}
	})
	// Another node took the slot while this session was still running.
	_, err = db.ExecContext(ctx, `UPDATE sessions_xtream_connections SET target='other',device_id='other'`)
	must(err)
	entry(t, "GET", true)
}

func TestPieceDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var play mediacheck.Play
		no := func() bool { return false }
		keeper := mediacheck.Keeper{Down: no, Alone: no, Now: time.Now, Window: 45 * time.Second}
		read := func(ctx context.Context, want time.Duration, ok bool) {
			t.Helper()
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(ctx, "GET", "/piece", nil)
			start := time.Now()
			keeper.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				err := mediacheck.Check(r.Context(), "item", func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(6 * time.Second):
						return nil
					}
				})
				if err == nil {
					_, _ = w.Write([]byte("piece"))
				}
			}), w, r, &play, "grant", false)
			if time.Since(start) != want || (w.Body.String() == "piece") != ok {
				t.Fatalf("after %s got %q", time.Since(start), w.Body.String())
			}
		}
		read(t.Context(), 6*time.Second, true)
		read(t.Context(), 4*time.Second, true)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		read(ctx, time.Second, false)
		cancel()
		read(ctx, 0, false)
		for _, method := range []string{"POST", "DELETE"} {
			if keeper.Serve(nil, httptest.NewRecorder(), httptest.NewRequest(method, "/piece", nil), &play, "grant", false) {
				t.Fatal(method)
			}
		}
	})
}

func TestPiecePartialAnswer(t *testing.T) {
	var play mediacheck.Play
	now := time.Unix(1, 0)
	keeper := mediacheck.Keeper{Down: func() bool { return false }, Alone: func() bool { return true }, Now: func() time.Time { return now }, Window: 45 * time.Second}
	read := func(first, second error, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		keeper.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a := mediacheck.Check(r.Context(), "account", func(context.Context) error { return first })
			b := mediacheck.Check(r.Context(), "item", func(context.Context) error { return second })
			if a != nil || b != nil {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(200)
		}), w, httptest.NewRequest("GET", "/piece", nil), &play, "grant", false)
		if w.Code != want || want == 503 && w.Header().Get("Retry-After") == "" {
			t.Fatalf("got %d want %d", w.Code, want)
		}
	}
	read(nil, sql.ErrConnDone, 503)
	read(nil, nil, 200)
	now = now.Add(40 * time.Second)
	read(nil, sql.ErrConnDone, 200)
	now = now.Add(5 * time.Second)
	read(sql.ErrConnDone, nil, 503)
	read(nil, nil, 200)
	read(sql.ErrConnDone, core.ErrUnauthorized, 404)
	read(sql.ErrConnDone, nil, 503)
}

// The play that an app's own stream address names is found without a question,
// and only for the viewer, the screen, the title and the source it runs for.
func TestRunningFile(t *testing.T) {
	const id, version, detail = "0f8fad5bd9cb469fa16570867728950e", "82b0c3fc-7616-46da-8528-fc26ec5cb4ab", "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	key := core.MovieKey(9)
	path := "/sessions/media/" + id + "/link/file"
	b := &Broker{sessions: map[string]*brokerSession{}}
	fresh := func() *brokerSession {
		return &brokerSession{playID: "play", format: frontend.StreamDirect, grant: "link", piece: new(mediacheck.Play),
			public: frontend.Session{ID: id, Item: key, Protocol: "jellyfin", ViewerID: 2, Device: core.Device{ID: "screen"}, MediaPath: path}}
	}
	access := frontend.SessionAccess{Viewer: &core.Viewer{ID: 2}, Device: core.Device{ID: "screen"}, Protocol: "jellyfin"}
	keeper := mediacheck.Keeper{Down: func() bool { return false }, Alone: func() bool { return true }, Now: func() time.Time { return time.Time{} }}
	for _, tc := range []struct {
		name    string
		version string
		change  func(*brokerSession, *frontend.SessionAccess)
		want    bool
	}{
		{"running", "", nil, true},
		{"chosen version", version, func(s *brokerSession, _ *frontend.SessionAccess) { s.versionHandle = normalizeVersionHandle(version) }, true},
		{"chosen on the title's page", detail, func(s *brokerSession, _ *frontend.SessionAccess) {
			s.detailSource, s.sourcePinned = normalizeDetailSource(detail), true
		}, true},
		{"another version", version, nil, false},
		{"another viewer", "", func(_ *brokerSession, a *frontend.SessionAccess) { a.Viewer = &core.Viewer{ID: 3} }, false},
		{"another screen", "", func(_ *brokerSession, a *frontend.SessionAccess) { a.Device.ID = "phone" }, false},
		{"another app", "", func(_ *brokerSession, a *frontend.SessionAccess) { a.Protocol = "emby" }, false},
		{"another title", "", func(s *brokerSession, _ *frontend.SessionAccess) { s.public.Item = core.MovieKey(8) }, false},
		{"converted", "", func(s *brokerSession, _ *frontend.SessionAccess) { s.format = frontend.StreamHLS }, false},
		{"live", "", func(s *brokerSession, _ *frontend.SessionAccess) { s.live = true }, false},
		{"held by several servers", "", func(s *brokerSession, _ *frontend.SessionAccess) { s.distributed = true }, false},
	} {
		s, a := fresh(), access
		if tc.change != nil {
			tc.change(s, &a)
		}
		b.sessions[id] = s
		if got, ok := b.RunningFile(t.Context(), a, id, key, tc.version); ok || got != "" {
			t.Fatalf("%s: found %q for a request that is no piece", tc.name, got)
		}
		keeper.Serve(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if got, ok := b.RunningFile(r.Context(), a, id, key, tc.version); ok != tc.want || ok && got != path || !ok && got != "" {
				t.Errorf("%s: got %q, %t", tc.name, got, ok)
			}
		}), httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), s.piece, "token", false)
	}
	// Apps spell the name and the id of a play in their own way.
	s := fresh()
	b.sessions[id] = s
	for _, query := range []string{"PlaySessionId=" + id, "playSessionId=" + id, "playsessionid=0f8fad5b-d9cb-469f-a165-70867728950e"} {
		r := httptest.NewRequest("GET", "/Videos/"+ids.RatingKeyGUID(key)+"/stream?static=true&api_key=token&"+query, nil)
		if play, credential := b.Piece(r); play != s.piece || credential != "token" {
			t.Errorf("%s: play %t, credential %q", query, play == s.piece, credential)
		}
	}
}
