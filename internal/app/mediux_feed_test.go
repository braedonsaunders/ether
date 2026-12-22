package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

type mediuxFeedTransport struct {
	*mediuxSettingsTransport
	newPoster []byte
	mu        sync.Mutex
	paths     []string
}

func (f *mediuxFeedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.Host+r.URL.Path)
	f.mu.Unlock()
	response := func(ct string, body io.Reader) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(body)}
	}
	if r.URL.Host == mediux.APIHost {
		if date, ok := strings.CutPrefix(r.URL.Path, "/feeds/media-sets/"); ok {
			count, changes := 1, `{"kind":"movieSet","id":9999}`
			truncated := date == "2026-12-22"
			if date == "2026-12-20" {
				count++
				changes += `,{"kind":"movieSet","id":` + routeSweepMediUXSetID + `}`
			}
			data := fmt.Sprintf(`{"data":[%s],"meta":{"date":%q,"totalItems":%d,"truncated":%t}}`, changes, date, count, truncated)
			return response("application/json", strings.NewReader(data)), nil
		}
	}
	if r.URL.Host == mediux.ImageHost && r.URL.Path == "/assets/original/"+mediuxSettingsReplacementID+".jpg" {
		return response("image/jpeg", bytes.NewReader(f.newPoster)), nil
	}
	return f.mediuxSettingsTransport.RoundTrip(r)
}

func TestMediUXFeedLoadsFinishedDaysOnlyForExplicitOptIn(t *testing.T) {
	if dsn, ok := store.NewTestPostgresTarget(t); ok {
		t.Setenv(config.DatabaseURLEnv, dsn)
	}
	encode := func(red uint8) []byte {
		t.Helper()
		var jpg bytes.Buffer
		im := image.NewRGBA(image.Rect(0, 0, 8, 8))
		im.SetRGBA(0, 0, color.RGBA{R: red, A: 255})
		if err := jpeg.Encode(&jpg, im, nil); err != nil {
			t.Fatal(err)
		}
		return jpg.Bytes()
	}
	f := &mediuxFeedTransport{
		mediuxSettingsTransport: &mediuxSettingsTransport{poster: encode(120), movieID: 8009},
		newPoster:               encode(220),
	}
	a := setupTestAppConfigured(t, true, Options{fixtureMediUXTransport: f}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(f.movieID)
	title := core.Title{Key: key, Type: core.TypeMovie, Title: "Feed fixture", IDs: core.IDs{TMDB: f.movieID}}
	if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	send := func(method, path, body string) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/ether/api"+path, strings.NewReader(body)).WithContext(ctx)
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ether-Admin-Token", "test-owner")
		req.Header.Set("X-Ether-Request", "1")
		out := httptest.NewRecorder()
		a.Handler().ServeHTTP(out, req)
		if out.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, out.Code, out.Body)
		}
		return out.Body.Bytes()
	}
	checkCalls := func(want ...string) {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		if !slices.Equal(f.paths, want) {
			t.Fatalf("upstream calls %v, want %v", f.paths, want)
		}
		f.paths = nil
	}
	m := a.mediuxArtwork().(*ownerMediUX)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	pass := func(day time.Time, want error) {
		t.Helper()
		if err := m.feedPass(ctx, day); !errors.Is(err, want) {
			t.Fatalf("activity day %s: %v, want %v", day, err, want)
		}
	}
	pass(now, nil)
	checkCalls()

	const root = "/artwork/mediux"
	var preview struct {
		PreviewID string
		Assets    []struct{ ID string }
	}
	raw := send(http.MethodPost, root+"/preview", fmt.Sprintf(`{"input":%q,"setType":"movie","targetKey":%q}`, routeSweepMediUXSetID, key.String()))
	if err := json.Unmarshal(raw, &preview); err != nil || len(preview.Assets) != 1 || preview.PreviewID == "" {
		t.Fatalf("preview response %s (%v)", raw, err)
	}
	send(http.MethodPost, root+"/apply", fmt.Sprintf(`{"previewId":%q,"assetIds":[%q],"autoSync":true}`, preview.PreviewID, preview.Assets[0].ID))
	checkCalls(mediux.APIHost+"/movie-set/"+routeSweepMediUXSetID, mediux.ImageHost+"/assets/original/"+routeSweepMediUXPosterID+".jpg")
	pass(now, nil)
	checkCalls()

	appPath := root + "/applications/" + preview.PreviewID
	raw = send(http.MethodPatch, appPath, `{"feedUpdates":true}`)
	if !bytes.Contains(raw, []byte(`"feedUpdates":true`)) || !bytes.Contains(raw, []byte(`"autoSync":false`)) {
		t.Fatalf("opt-in did not distinguish legacy polling: %s", raw)
	}
	f.replacement.Store(true)
	pass(now, nil)
	checkCalls(mediux.APIHost+"/feeds/media-sets/2026-12-20", mediux.APIHost+"/movie-set/"+routeSweepMediUXSetID,
		mediux.ImageHost+"/assets/original/"+mediuxSettingsReplacementID+".jpg")
	pass(now.Add(time.Hour), nil)
	checkCalls()
	stored, err := a.catalog.StoredTitle(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	art, _, err := a.artwork.ReadTitleOwnerArtwork(ctx, stored, frontend.ImagePoster)
	if err != nil || !bytes.Equal(art, f.newPoster) {
		t.Fatalf("selected image did not update: %v", err)
	}

	pass(now.AddDate(0, 0, 3), mediux.ErrFeedIncomplete)
	checkCalls(mediux.APIHost+"/feeds/media-sets/2026-12-21", mediux.APIHost+"/feeds/media-sets/2026-12-22", mediux.APIHost+"/feeds/media-sets/2026-12-23")
	var cursor int64
	if err := a.db.QueryRowContext(ctx, `SELECT last_run FROM maintenance_task WHERE id=?`, mediuxFeedTask).Scan(&cursor); err != nil ||
		time.Unix(cursor, 0).UTC().Format(time.DateOnly) != "2026-12-21" {
		t.Fatalf("cursor advanced past an incomplete day: %d %v", cursor, err)
	}
	send(http.MethodPut, "/config/mediux", `{"disabled":true}`)
	pass(now.AddDate(0, 0, 4), nil)
	checkCalls()
	send(http.MethodPost, appPath+"/revert", `{}`)
	send(http.MethodPut, "/config/mediux", `{"disabled":false}`)
	pass(now.AddDate(0, 0, 5), nil)
	checkCalls()
}
