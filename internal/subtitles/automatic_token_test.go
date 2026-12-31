package subtitles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// tokenService is OpenSubtitles with an account. It answers a download with
// 401 unless it carries the token of the last login or none at all.
type tokenService struct {
	t      *testing.T
	svc    *Service
	budget *AutomaticBudget
	srv    *httptest.Server
	log    strings.Builder

	mu       sync.Mutex
	token    string
	issued   int
	login    int                                       // status of the next logins, 0 = signed in
	download http.HandlerFunc                          // answers an accepted download, nil = a link
	refused  func(authorization string, fileID string) // runs before a 401 is sent
	logins   []string                                  // passwords
	asked    []string                                  // authorization of each download
}

func newTokenService(t *testing.T, username string) *tokenService {
	f := &tokenService{t: t, budget: NewAutomaticBudget(store.OpenTest(t))}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	mux.HandleFunc("/subtitles", func(w http.ResponseWriter, r *http.Request) {
		lang := r.URL.Query().Get("languages")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{
			"language": lang, "release": automaticFixture().Release,
			"files": []any{map[string]any{"file_id": map[string]int{"en": automaticEnglishFile, "pl": automaticPolishFile}[lang], "file_name": "subtitle.srt"}},
		}}}})
	})
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.logins = append(f.logins, body.Password)
		if f.login != 0 {
			w.WriteHeader(f.login)
			return
		}
		f.issued++
		f.token = fmt.Sprintf("token%d", f.issued)
		_ = json.NewEncoder(w).Encode(map[string]string{"token": f.token})
	})
	mux.HandleFunc("/download", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			FileID json.Number `json:"file_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		f.asked = append(f.asked, sent)
		accepted, download, refused := sent == "" || sent == f.token, f.download, f.refused
		f.mu.Unlock()
		switch {
		case !accepted:
			if refused != nil {
				refused(sent, body.FileID.String())
			}
			w.WriteHeader(http.StatusUnauthorized)
		case download != nil:
			download(w, r)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"link": f.srv.URL + "/file", "remaining": 5})
		}
	})
	mux.HandleFunc("/file", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "1\n00:00:01,000 --> 00:00:02,000\nHello\n\n")
	})
	f.svc = New(Options{
		Config:   config.OpenSubtitles{Enabled: true, APIKey: "k", Username: username, Password: "p"},
		CacheDir: t.TempDir(), BaseURL: f.srv.URL, MaxRetryAfter: 10 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
	})
	return f
}

// play runs the automatic work of an episode and returns the languages attached.
func (f *tokenService) play(ctx context.Context, key core.RatingKey, langs ...string) ([]string, error) {
	p := automaticFixture()
	title := *p.Title
	title.Key = key
	p.Title, p.Languages = &title, langs
	var attached []string
	err := f.svc.RunAutomatic(ctx, f.budget, AutomaticTarget{
		Current: func(context.Context) (AutomaticPlayback, error) { return p, nil },
		Attach: func(_ context.Context, _ AutomaticPlayback, st core.StreamInfo) error {
			attached = append(attached, st.Language)
			return nil
		},
	})
	return attached, err
}

// expire gives the server a token through a first play, and then ends it.
func (f *tokenService) expire() {
	f.t.Helper()
	if got, err := f.play(f.t.Context(), core.EpisodeKey(1, 1, 1), "en"); err != nil || len(got) != 1 {
		f.t.Fatalf("first play: %v, %v", got, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token, f.logins, f.asked = "expired", nil, nil
}

func (f *tokenService) counts() (logins, downloads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.logins), len(f.asked)
}

func (f *tokenService) row(key core.RatingKey, lang string) (status string, spent, failures int64) {
	f.t.Helper()
	if err := f.budget.db.QueryRowContext(f.t.Context(), `SELECT status,spent,failures FROM subtitles_auto_attempts WHERE viewer_id=1 AND rating_key=? AND language=?`,
		int64(key), lang).Scan(&status, &spent, &failures); err != nil {
		f.t.Fatal(err)
	}
	return status, spent, failures
}

// The login token expired between two plays. The second one signs in again and
// asks once more under its one reservation, and never more than that.
func TestAutomaticDownloadAfterTheTokenExpired(t *testing.T) {
	second := core.EpisodeKey(1, 1, 2)
	reject := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	for _, tc := range []struct {
		name              string
		change            func(*tokenService)
		logins, downloads int
		err               string // "" = attached
		status            string
		spent, failures   int64 // failures without the time of the first refusal
	}{
		{"new token", func(*tokenService) {}, 1, 2, "", "attached", 1, automaticUnknownOutcome},
		{"wrong password", func(f *tokenService) { f.login = 401 }, 1, 1, "opensubtitles login: 401", "error", 1, automaticUnknownOutcome},
		{"login limited", func(f *tokenService) { f.login = 429 }, 1, 1, "opensubtitles login: 429", "quota", 0, 1},
		{"login unavailable", func(f *tokenService) { f.login = 503 }, 1, 1, "opensubtitles login: 503", "quota", 0, 1},
		{"new token refused", func(f *tokenService) { f.download = reject(401) }, 1, 2, "opensubtitles download: 401", "error", 1, automaticUnknownOutcome},
		{"limit of the day", func(f *tokenService) { f.download = reject(406) }, 1, 2, ErrQuota.Error(), "quota", 0, 1},
		{"broken line", func(f *tokenService) {
			f.download = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
		}, 1, 2, "EOF", "error", 1, automaticUnknownOutcome},
		{"paused meanwhile", func(f *tokenService) {
			f.refused = func(string, string) {
				if err := f.budget.Pause(f.t.Context(), time.Now().Add(time.Hour)); err != nil {
					f.t.Error(err)
				}
			}
		}, 0, 1, "opensubtitles download: 401", "error", 1, automaticUnknownOutcome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTokenService(t, "u")
			f.expire()
			tc.change(f)
			attached, err := f.play(t.Context(), second, "en")
			if tc.err == "" && (err != nil || len(attached) != 1) || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err) || len(attached) != 0) {
				t.Errorf("attached %v, err %v, want %q", attached, err, tc.err)
			}
			if tc.err != "" && !strings.Contains(f.log.String(), tc.err) {
				t.Errorf("the log lacks %q:\n%s", tc.err, f.log.String())
			}
			if logins, downloads := f.counts(); logins != tc.logins || downloads != tc.downloads {
				t.Errorf("%d logins, %d download requests, want %d and %d", logins, downloads, tc.logins, tc.downloads)
			}
			status, spent, failures := f.row(second, "en")
			if status != tc.status || spent != tc.spent || failures%automaticFirstRefusal != tc.failures {
				t.Errorf("row %s, spent %d, failures %d, want %s, %d, %d", status, spent, failures, tc.status, tc.spent, tc.failures)
			}
		})
	}
}

// A play that stops while its download is refused asks nothing more.
func TestAutomaticStoppedPlayDoesNotSignInAgain(t *testing.T) {
	f := newTokenService(t, "u")
	f.expire()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	f.refused = func(string, string) { stop() }
	if attached, err := f.play(ctx, core.EpisodeKey(1, 1, 2), "en"); !errors.Is(err, context.Canceled) || len(attached) != 0 {
		t.Fatalf("attached %v, err %v", attached, err)
	}
	if logins, downloads := f.counts(); logins != 0 || downloads != 1 {
		t.Fatalf("%d logins, %d download requests", logins, downloads)
	}
}

// Two downloads are refused for the same expired token, at the same time or one
// after the other has its file. Both arrive, with one new login between them.
func TestDownloadsRacingOnAnExpiredToken(t *testing.T) {
	key := core.EpisodeKey(1, 1, 2)
	files := map[string]string{"en": fmt.Sprint(automaticEnglishFile), "pl": fmt.Sprint(automaticPolishFile)}
	for _, late := range []bool{false, true} {
		for _, manual := range []bool{false, true} {
			t.Run(fmt.Sprintf("late=%v manual=%v", late, manual), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				f := newTokenService(t, "u")
				f.expire()
				var both sync.WaitGroup
				both.Add(2)
				englishDone := make(chan struct{})
				f.refused = func(_, fileID string) {
					both.Done()
					both.Wait()
					if late && fileID == files["pl"] {
						select {
						case <-englishDone:
						case <-ctx.Done():
						}
					}
				}
				run := func(lang string) error {
					if !manual {
						attached, err := f.play(ctx, key, lang)
						if err == nil && len(attached) != 1 {
							err = fmt.Errorf("attached %v", attached)
						}
						return err
					}
					title := *episode
					title.Key = key
					if _, err := f.svc.SearchOnDemand(ctx, &title, lang, automaticFixture().Release); err != nil {
						return err
					}
					id := int64(automaticEnglishFile)
					if lang == "pl" {
						id = automaticPolishFile
					}
					_, err := f.svc.DownloadOnDemand(ctx, &title, id)
					return err
				}
				english, polish := make(chan error, 1), make(chan error, 1)
				go func() { english <- run("en"); close(englishDone) }()
				go func() { polish <- run("pl") }()
				if err := <-english; err != nil {
					t.Errorf("en: %v", err)
				}
				if err := <-polish; err != nil {
					t.Errorf("pl: %v", err)
				}
				if logins, downloads := f.counts(); logins != 1 || downloads != 4 {
					t.Errorf("%d logins, %d download requests, want 1 and 4", logins, downloads)
				}
				if manual {
					return
				}
				for lang := range files {
					if status, spent, failures := f.row(key, lang); status != "attached" || spent != 1 || failures != automaticUnknownOutcome {
						t.Errorf("%s: row %s, spent %d, failures %d", lang, status, spent, failures)
					}
				}
			})
		}
	}
}

// Without a token there is nothing to renew. A server that never had one goes on
// anonymously, with a wrong password too, and so does a viewer's own pick.
func TestDownloadsWithoutATokenStayAnonymous(t *testing.T) {
	key := core.EpisodeKey(1, 1, 2)
	for _, tc := range []struct {
		name     string
		username string
		code     int
		logins   int
	}{{"no account", "", 0, 0}, {"no account, refused", "", 401, 0}, {"wrong password", "u", 0, 1}, {"wrong password, refused", "u", 401, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTokenService(t, tc.username)
			f.login = 401
			if tc.code != 0 {
				f.download = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.code) }
			}
			attached, err := f.play(t.Context(), key, "en")
			if tc.code == 0 && (err != nil || len(attached) != 1) || tc.code != 0 && (err == nil || !strings.Contains(err.Error(), "opensubtitles download: 401")) {
				t.Errorf("attached %v, err %v", attached, err)
			}
			if logins, downloads := f.counts(); logins != tc.logins || downloads != 1 || f.asked[0] != "" {
				t.Errorf("%d logins, downloads with %q", logins, f.asked)
			}
		})
	}
	t.Run("a viewer's pick after the password changed", func(t *testing.T) {
		f := newTokenService(t, "u")
		f.expire()
		f.login = 401
		title := *episode
		title.Key = key
		if _, err := f.svc.SearchOnDemand(t.Context(), &title, "en", automaticFixture().Release); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.DownloadOnDemand(t.Context(), &title, automaticEnglishFile); err != nil {
			t.Fatal(err)
		}
		if logins, _ := f.counts(); logins != 1 || strings.Join(f.asked, ",") != "token1," {
			t.Errorf("%d logins, downloads with %q", logins, f.asked)
		}
	})
}
