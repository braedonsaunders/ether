package livetv

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestM3ULoginPartialRefresh(t *testing.T) {
	for _, tc := range []struct {
		name, second string
		unread       bool
	}{
		{"empty", "", true}, {"unrelated", "weather", true},
		{"short", "music sport news", false}, {"ambiguous", "music sport news drama drama", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC()
			var phase atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				stage := phase.Load()
				switch r.URL.Path {
				case "/guide":
					id := "music"
					if stage > 0 {
						id = "news"
					}
					fmt.Fprintf(w, `<tv><channel id="%[1]s"><display-name>%[1]s</display-name></channel><programme channel="%[1]s" start="%[2]s" stop="%[3]s"><title>Bulletin %[4]d</title></programme></tv>`, id, formatXMLTVTime(now.Add(-time.Hour)), formatXMLTVTime(now.Add(time.Hour)), stage)
				case "/one", "/two", "/changed":
					names := "music sport drama"
					if stage > 0 {
						names += " news"
					}
					if stage == 1 && r.URL.Path != "/one" {
						names = tc.second
					}
					fmt.Fprintln(w, "#EXTM3U")
					for i, id := range strings.Fields(names) {
						path := r.URL.Path
						if path != "/one" {
							path += fmt.Sprintf("/v%d/choice%c", stage, 'a'+i)
						}
						fmt.Fprintf(w, "#EXTINF:-1 tvg-id=\"%s\",%s\nhttp://%s%s/%s.m3u8\n", id, id, r.Host, path, id)
					}
				default:
					if strings.HasSuffix(r.URL.Path, ".ts") {
						fmt.Fprint(w, r.URL.Path)
						return
					}
					fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n%s.ts\n", r.URL.Path)
				}
			}))
			defer up.Close()
			s := testService(t, Options{HTTPClient: up.Client()})
			src := Source{ID: "pool", Name: "Pool", PlaylistURL: up.URL + "/one", GuideURL: up.URL + "/guide", Logins: []ProviderLogin{{ID: "second", PlaylistURL: up.URL + "/two"}}}
			if _, err := s.ImportSource(ctx, src); err != nil {
				t.Fatal(err)
			}
			phase.Store(1)
			if _, err := s.RefreshSource(ctx, src.ID); err != nil {
				t.Fatal(err)
			}
			saved, err := s.storedSourceByID(ctx, src.ID)
			if err != nil || len(saved.Logins) != 1 {
				t.Fatalf("login missing: %v", err)
			}
			want := ""
			if tc.unread {
				want = "could not read this login's playlist"
			}
			if got := saved.Logins[0].Error; got != want {
				t.Fatalf("login error %q, want %q", got, want)
			}
			cs, err := s.Channels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			byName := map[string]Channel{}
			for _, c := range cs {
				byName[c.Name] = c
			}
			ps, err := s.LiveProgrammes(ctx, byName["news"], now)
			if err != nil || len(ps) != 1 || ps[0].Item.Title != "Bulletin 1" {
				t.Fatalf("new guide: %v %v", ps, err)
			}
			watch := func(user int64, name, prefix string) func() {
				t.Helper()
				u := &core.User{ID: user}
				ss, err := s.Tune(ctx, u, byName[name].ID, core.ClientCaps{})
				if err != nil {
					t.Fatalf("tune %s: %v", name, err)
				}
				r := httptest.NewRequest("GET", "/", nil)
				s.ServePlaylist(httptest.NewRecorder(), r, ss.ID, u)
				w := httptest.NewRecorder()
				s.ServeRelaySegment(w, r, ss.ID, 0, u)
				if w.Code != 200 || !strings.HasPrefix(w.Body.String(), prefix) || !strings.HasSuffix(w.Body.String(), "/"+name+".m3u8.ts") {
					t.Fatalf("%s media: %d %q", name, w.Code, w.Body.String())
				}
				return func() { s.Stop(ctx, ss.ID, u) }
			}
			defer watch(1, "music", "/one/")()
			missing, prefix := "drama", "/two/v1/"
			if tc.unread {
				missing, prefix = "news", "/two/v0/"
			}
			l, err := s.leaseLogin(ctx, src.ID, byName[missing].StreamURL, nil)
			if l != nil {
				s.releaseLogin(l)
			}
			if !errors.Is(err, ErrProviderBusy) {
				t.Fatalf("second login offered %s: %v", missing, err)
			}
			watch(2, "sport", prefix)()
			src.Logins[0].PlaylistURL = up.URL + "/changed"
			if _, err := s.ImportSource(ctx, src); err == nil {
				t.Fatal("accepted mismatched replacement login")
			}
			src.ID = "new"
			if _, err := s.ImportSource(ctx, src); err == nil || !strings.Contains(err.Error(), "playlist does not match") {
				t.Fatalf("new login mismatch: %v", err)
			}
			phase.Store(2)
			if _, err := s.RefreshSource(ctx, saved.ID); err != nil {
				t.Fatal(err)
			}
			if healed, err := s.storedSourceByID(ctx, saved.ID); err != nil || len(healed.Logins) != 1 || healed.Logins[0].Error != "" {
				t.Fatalf("login did not recover: %v", err)
			}
			watch(2, missing, "/two/v2/")()
		})
	}
}

func TestM3ULoginMustMatchOnceBeforeUse(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	var phase atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stage := phase.Load()
		switch r.URL.Path {
		case "/guide":
			fmt.Fprintf(w, `<tv><channel id="new%[1]d"><display-name>New</display-name></channel><programme channel="new%[1]d" start="%[2]s" stop="%[3]s"><title>Update %[1]d</title></programme></tv>`, stage, formatXMLTVTime(now.Add(-time.Hour)), formatXMLTVTime(now.Add(time.Hour)))
		case "/one", "/two":
			if r.URL.Path == "/two" && stage == 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintln(w, "#EXTM3U")
			for _, id := range []string{"music", "sport", fmt.Sprintf("new%d", stage)} {
				if r.URL.Path == "/two" && stage == 1 && id == "new1" {
					continue
				}
				fmt.Fprintf(w, "#EXTINF:-1 tvg-id=\"%s\",%s\nhttp://%s%s/%s.ts\n", id, id, r.Host, r.URL.Path, id)
			}
		}
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	src := Source{ID: "pool", Name: "Pool", PlaylistURL: up.URL + "/one", GuideURL: up.URL + "/guide", Logins: []ProviderLogin{{ID: "second", PlaylistURL: up.URL + "/two"}}}
	for stage, want := range []string{"could not fetch this login's playlist", "could not read this login's playlist", ""} {
		phase.Store(int32(stage))
		var err error
		if stage == 0 {
			_, err = s.ImportSource(ctx, src)
		} else {
			_, err = s.RefreshSource(ctx, src.ID)
		}
		if err != nil {
			t.Fatalf("stage %d: %v", stage, err)
		}
		saved, err := s.storedSourceByID(ctx, src.ID)
		if err != nil || len(saved.Logins) != 1 || saved.Logins[0].Error != want || (saved.Logins[0].Account != nil) != (stage == 2) {
			t.Fatalf("stage %d: expected login error %q and account only after complete match, %v", stage, want, err)
		}
		cs, err := s.Channels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var fresh Channel
		for _, c := range cs {
			if c.GuideID == fmt.Sprintf("new%d", stage) {
				fresh = c
			}
		}
		ps, err := s.LiveProgrammes(ctx, fresh, now)
		if err != nil || len(ps) != 1 || ps[0].Item.Title != fmt.Sprintf("Update %d", stage) {
			t.Fatalf("stage %d: stale lineup or guide: %v %v", stage, ps, err)
		}
		first, err := s.leaseLogin(ctx, src.ID, up.URL+"/one/music.ts", nil)
		if err != nil {
			t.Fatal(err)
		}
		second, err := s.leaseLogin(ctx, src.ID, up.URL+"/one/sport.ts", nil)
		s.releaseLogin(first)
		if second != nil {
			s.releaseLogin(second)
		}
		if stage < 2 {
			if !errors.Is(err, ErrProviderBusy) || second != nil {
				t.Fatalf("stage %d offered unverified login: %v", stage, err)
			}
		} else if err != nil || second == nil || second.raw != up.URL+"/two/sport.ts" {
			t.Fatalf("complete login unavailable: %v", err)
		}
	}
}
