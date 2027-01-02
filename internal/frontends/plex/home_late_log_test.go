package plex

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// lateLogRow is the part of a Home that isn't ready before a point in time.
func lateLogRow(ctx context.Context, there bool) {
	if !there {
		frontend.ReportHomeWorkPending(ctx)
	}
}

// The log names the row that a Home went out without, or waited for, and says whether it
// came: also when the rest of Home took so long that nobody waited for the row at all.
func TestLogNamesTheLateRowOfAHome(t *testing.T) {
	for name, tc := range map[string]struct {
		takes, ready time.Duration
		want         []string
	}{
		"it comes in time":         {100 * time.Millisecond, 2 * time.Second, []string{"waited=2", "lateLogRow", "came=true"}},
		"it never comes":           {100 * time.Millisecond, time.Hour, []string{"waited=2.9s", "lateLogRow", "came=false"}},
		"the rest takes long":      {5 * time.Second, time.Hour, []string{"waited=0s", "lateLogRow", "came=false"}},
		"all of it is there first": {100 * time.Millisecond, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(func(d *testServerDeps) {
					d.HomeCache = &testHomeCache{Revision: func(context.Context, *core.User) (experience.HomeRevision, error) {
						return experience.HomeRevision{ScopedSectionHubs: true}, nil
					}}
				})
				defer f.srv.Close()
				var log bytes.Buffer
				f.srv.log = slog.New(slog.NewTextHandler(&log, nil))
				start := time.Now()
				if tc.ready > 0 {
					bell := time.AfterFunc(tc.ready, frontend.HomeWorkSettled)
					defer bell.Stop()
				}
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				ctx = withRequest(ctx, &Request{User: &ownerUser, Format: model.JSON})
				w := httptest.NewRecorder()
				f.srv.serveHome(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/promoted", nil), "hubs/promoted", func(ctx context.Context, _ *http.Request) homeBuild {
					time.Sleep(tc.takes)
					lateLogRow(ctx, time.Since(start) >= tc.ready)
					return homeBuild{mc: &model.MediaContainer{Hub: []model.Hub{{HubIdentifier: "a", Metadata: []model.Metadata{{RatingKey: core.MovieKey(1).String(), Title: "Film"}}}}}}
				})
				line := ""
				for text := range strings.Lines(log.String()) {
					if strings.Contains(text, "rows that were not ready") {
						line += text
					}
				}
				if w.Code != http.StatusOK || strings.Count(line, "\n") != min(1, len(tc.want)) {
					t.Fatalf("%d, the log has %q", w.Code, line)
				}
				for _, want := range tc.want {
					if !strings.Contains(line, want) {
						t.Errorf("%q is not in %s", want, line)
					}
				}
			})
		})
	}
}
