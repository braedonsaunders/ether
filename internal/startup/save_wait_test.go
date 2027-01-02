package startup

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A save waits for a database that is away, as long as an app waits for its answer. It
// is stored when the database comes back in that time, and refused with the sentence
// when it doesn't. A page is refused at once.
func TestASaveWaitsForTheDatabase(t *testing.T) {
	for _, tt := range []struct {
		name, method, path string
		sent, away, back   time.Duration // back 0: never
		fails              int           // what its handler answers when the database went while it ran
		code               int
		took               time.Duration // of one sent while it is away and stored: what it waits and the handler's
		runs               int
	}{
		{"a position while it is away", "GET", "/:/timeline", 2 * time.Second, time.Second, 9 * time.Second, 0, 200, 0, 1},
		{"a setting while it is away", "POST", "/ether/api/settings", 2 * time.Second, time.Second, 9 * time.Second, 0, 200, 0, 1},
		{"a setting, and it stays away", "POST", "/ether/api/settings", 2 * time.Second, time.Second, 0, 0, 503, saveWait, 0},
		{"a page while it is away", "GET", "/hubs", 2 * time.Second, time.Second, 9 * time.Second, 0, 503, 0, 0},
		{"a page that it leaves", "GET", "/hubs", 0, time.Second, 9 * time.Second, 0, 503, time.Second, 1},
		{"a setting that it leaves", "PUT", "/ether/api/settings", 0, time.Second, 3 * time.Second, 0, 200, 4 * time.Second, 1},
		{"a setting that it leaves for good", "PUT", "/ether/api/settings", 0, time.Second, 0, 503, 503, 4 * time.Second, 1},
		{"a position that it leaves", "GET", "/:/timeline", 0, time.Second, 9 * time.Second, 500, 200, 13 * time.Second, 2},
		{"a position whose viewer couldn't be read", "GET", "/:/timeline", 0, time.Second, 3 * time.Second, 401, 200, 8 * time.Second, 2},
		{"a position that it leaves for good", "GET", "/:/timeline", 0, time.Second, 0, 500, 503, 4*time.Second + saveWait, 1},
		{"a position whose handler ends without a word", "GET", "/:/timeline", 0, time.Second, 3 * time.Second, -1, 200, 8 * time.Second, 2},
		{"the end of a film in Jellyfin", "POST", "/Sessions/Playing/Stopped", 0, time.Second, 3 * time.Second, 500, 200, 8 * time.Second, 2},
		{"a position in Emby", "POST", "/emby/Sessions/Playing/Progress", 0, time.Second, 3 * time.Second, 500, 200, 8 * time.Second, 2},
		{"a position in Silo", "POST", "/silo/api/v2/playback/one/progress", 0, time.Second, 3 * time.Second, 500, 200, 8 * time.Second, 2},
		{"a title marked as seen isn't done twice", "GET", "/:/scrobble", 0, time.Second, 3 * time.Second, 500, 503, 4 * time.Second, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				outage, runs := NewDatabaseOutage(), 0
				gate := &Gate{Tracker: NewTracker("", nil), DatabaseOutage: func() *DatabaseOutage { return outage }}
				gate.Open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					online := outage.online.Load()
					runs++
					if body, _ := io.ReadAll(r.Body); r.Method == "POST" && string(body) != "at 12:00" {
						t.Errorf("time %d it comes with %q", runs, body)
					}
					select {
					case <-time.After(4 * time.Second):
					case <-r.Context().Done():
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if online.Err() != nil && tt.fails < 0 {
						return
					}
					if online.Err() != nil && tt.fails != 0 {
						w.WriteHeader(tt.fails)
						return
					}
					w.WriteHeader(http.StatusOK)
				}))
				var g sync.WaitGroup
				defer g.Wait()
				g.Go(func() {
					time.Sleep(tt.away)
					outage.SetReachable(false)
					if tt.back > 0 {
						time.Sleep(tt.back - tt.away)
						outage.SetReachable(true)
					}
				})
				time.Sleep(tt.sent)
				answer, began := httptest.NewRecorder(), time.Now()
				gate.ServeHTTP(answer, httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, strings.NewReader("at 12:00")))
				want := tt.took
				if tt.sent > 0 && tt.code == http.StatusOK {
					want = tt.back - tt.sent + 4*time.Second
				}
				if took := time.Since(began); answer.Code != tt.code || took != want || runs != tt.runs {
					t.Errorf("%d after %v, done %d times, want %d after %v, %d times", answer.Code, took, runs, tt.code, want, tt.runs)
				}
			})
		})
	}
}

func TestSaveStillWaitsAtHeldGateWithMedia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outage := NewDatabaseOutage()
		outage.SetMedia(func(http.Handler, http.ResponseWriter, *http.Request) bool { return false })
		gate := &Gate{Tracker: NewTracker("", nil), DatabaseOutage: func() *DatabaseOutage { return outage }}
		gate.Open(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
		gate.Hold()
		outage.SetReachable(false)
		time.AfterFunc(saveWait+time.Second, func() {
			outage.SetReachable(true)
			gate.Release()
		})
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, httptest.NewRequest("POST", "/ether/api/settings", nil))
		if w.Code != 204 {
			t.Fatalf("held save got %d", w.Code)
		}
	})
}

// No more than so many saves wait at a time, and one whose app has gone makes room at once.
func TestSavesThatWaitAreCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outage, stored := NewDatabaseOutage(), 0
		outage.SetReachable(false)
		gate := &Gate{Tracker: NewTracker("", nil), DatabaseOutage: func() *DatabaseOutage { return outage }}
		gate.Open(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { stored++ }))
		save := func(ctx context.Context) int {
			answer := httptest.NewRecorder()
			gate.ServeHTTP(answer, httptest.NewRequestWithContext(ctx, http.MethodGet, "/:/timeline", nil))
			return answer.Code
		}
		ctx, leave := context.WithCancel(t.Context())
		var g sync.WaitGroup
		began := time.Now()
		for range savesKept {
			g.Go(func() { save(ctx) })
		}
		synctest.Wait()
		if code := save(t.Context()); code != http.StatusServiceUnavailable || time.Since(began) != 0 {
			t.Errorf("one too many: %d after %v", code, time.Since(began))
		}
		leave()
		g.Wait()
		if time.Since(began) != 0 || stored != 0 {
			t.Errorf("the apps left after nothing: their saves waited %v, %d stored", time.Since(began), stored)
		}
		g.Go(func() {
			if code := save(t.Context()); code != http.StatusOK {
				t.Errorf("there is room again, and it was refused with %d", code)
			}
		})
		time.Sleep(time.Second)
		outage.SetReachable(true)
		g.Wait()
	})
}
