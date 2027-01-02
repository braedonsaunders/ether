package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

type noSegments struct{}

func (noSegments) Get(string, int) ([]byte, bool) { return nil, false }
func (noSegments) Put(string, int, []byte) error  { return nil }
func (noSegments) Pin(string, string) error       { return nil }
func (noSegments) Unpin(string, string) error     { return nil }
func (noSegments) Usage() (int64, int64)          { return 0, 0 }

// Every account called a kept copy missing for a while. The owner checks it by hand
// right after the articles are back: the answer is what is there now, and the copy is
// offered again and plays. While it still has holes the check says so.
func TestACheckByHandBringsAKeptCopyBack(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same process", true: "after a restart"}[restart], func(t *testing.T) {
			ctx := t.Context()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			db := store.OpenTest(t)
			lib, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
			if err != nil {
				t.Fatal(err)
			}
			payload := make([]byte, 96<<10)
			_, _ = rand.NewChaCha8([32]byte{1}).Read(payload)
			files := map[string][]byte{"Movie.2020.1080p.WEB-DL.x264-GRP.mkv": payload}
			servers := []*nntptest.Server{nntptest.Start(t, nntptest.Options{}), nntptest.Start(t, nntptest.Options{})}
			var post *nntptest.Posting
			for _, s := range servers {
				if post, err = s.Post(files, 2<<10, nntptest.PostOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			var all, holes []string
			segments := post.Files[0].Segments
			for i, seg := range segments {
				all = append(all, seg.MessageID)
				if i%3 == 1 && i != len(segments)/2 {
					holes = append(holes, seg.MessageID)
				}
			}
			missing := func(gone bool, ids []string) {
				for _, s := range servers {
					s.SetMissing(gone, ids...)
				}
			}
			release := core.Release{IndexerID: "idx1", ID: "idx1-kept", Name: "Movie.2020.1080p.WEB-DL.x264-GRP", Size: int64(len(payload)), Protocol: core.ProtocolUsenet,
				Poster: "poster@example.com", UsenetDate: time.Now().Add(-48 * time.Hour), Info: core.ReleaseInfo{Title: "Movie", Year: 2020}}
			key, err := lib.Put(ctx, vault.PutRequest{NZB: post.NZB, Release: release})
			if err != nil {
				t.Fatal(err)
			}
			seen, title := release, core.MovieKey(9020) // as it was first found
			start := func() *App {
				a := &App{vault: lib, db: db, log: log}
				a.fetcher = usenet.New([]config.UsenetProvider{servers[0].Provider("first", 4), servers[1].Provider("second", 4)}, usenet.Options{MinIdle: -1})
				t.Cleanup(func() { _ = a.fetcher.Close() })
				a.syncProviderScope()
				a.engine = stream.New(a.fetcher, noSegments{}, stream.Options{}, log)
				t.Cleanup(func() { _ = a.engine.Close() })
				a.resolver = resolver.New(nil, a.engine, db, config.Defaults(t.TempDir()), resolver.Options{Vault: lib, Verifier: a.fetcher, ProviderScope: a.fetcher.Scope})
				t.Cleanup(func() { _ = a.resolver.Close() })
				return a
			}
			press := func(a *App) error {
				return a.resolver.VerifyPlaybackResolution(core.WithExplicitPlay(ctx), &core.Resolution{Title: title, Release: release, NZB: post.NZB})
			}
			byHand := func(a *App) string {
				w := httptest.NewRecorder()
				r := httptest.NewRequest("POST", "/vault/"+string(key)+"/check", nil)
				r.SetPathValue("key", string(key))
				a.checkVaultRecord(w, r)
				var got map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatalf("%d %s", w.Code, w.Body.String())
				}
				return got["health"]
			}
			expect := func(a *App, when, health string, offered bool) {
				t.Helper()
				if got := byHand(a); got != health {
					t.Fatalf("%s: the check by hand says %q, want %q", when, got, health)
				}
				if got := !a.resolver.VersionSourceUnavailable(title, release) && !a.resolver.VersionSourceUnavailable(title, seen); got != offered {
					t.Fatalf("%s: offered %v, want %v", when, got, offered)
				}
			}

			for _, s := range servers {
				s.SetFault(func(cmd, _ string) nntptest.Fault { return nntptest.Fault{Drop: cmd == "STAT" || cmd == "BODY"} })
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest("POST", "/vault/"+string(key)+"/check", nil)
			r.SetPathValue("key", string(key))
			start().checkVaultRecord(w, r)
			if w.Code != 503 || !strings.Contains(w.Body.String(), "usenet_unanswered") {
				t.Fatalf("no account answers: %d %s", w.Code, w.Body.String())
			}
			if e, err := lib.Entry(ctx, key); err != nil || e.Health != vault.HealthUnknown {
				t.Fatalf("a check without an answer says %v (%v)", e.Health, err)
			}
			for _, s := range servers {
				s.SetFault(nil)
			}

			missing(true, all)
			a := start()
			if err := press(a); err == nil {
				t.Fatal("a copy without articles opened")
			}
			// It broke while it played, and its facts were learned since.
			if err := a.resolver.MarkBad(ctx, release.ID, "health check"); err != nil {
				t.Fatal(err)
			}
			release.Info.Height = 1080
			if err := press(a); err == nil {
				t.Fatal("a copy without articles opened")
			}
			if restart {
				_ = a.resolver.Close() // writes down what it still has to
				a = start()
			}
			expect(a, "while all are missing", "dead", false)
			missing(false, all)
			missing(true, holes)
			expect(a, "with holes", "dead", false)
			missing(false, holes)
			expect(a, "whole again", "ok", true)
			if err := press(a); err != nil {
				t.Fatalf("the copy is whole and does not open: %v", err)
			}
			_ = a.resolver.Close()
			if a = start(); a.resolver.VersionSourceUnavailable(title, release) {
				t.Fatal("not offered after another restart")
			}
			var noted int
			if err := db.QueryRowContext(context.WithoutCancel(ctx), `SELECT (SELECT count(*) FROM resolver_failed_grabs)+(SELECT count(*) FROM resolver_bad)`).Scan(&noted); err != nil || noted != 0 {
				t.Fatalf("%d notes left (%v)", noted, err)
			}
		})
	}
}
