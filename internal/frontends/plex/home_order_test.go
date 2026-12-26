package plex

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// slowReview is the rows of a viewer's own past. Nobody waits for them.
type slowReview struct {
	frontend.DiscoveryPersonal
	takes time.Duration
	asked func()
}

func (r slowReview) Hubs(ctx context.Context, _ *core.User, _ int) ([]core.Hub, error) {
	r.asked()
	select {
	case <-time.After(r.takes):
		return []core.Hub{{ID: "discovery.review.2026", Title: "Your 2026 in Review", Promoted: true, Items: []core.Title{alien}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (slowReview) ContinueAllowed(context.Context, int64, *core.Title) bool { return true }

func (slowReview) FilterContinue(_ context.Context, _ *core.User, titles []core.Title) []core.Title {
	return titles
}

// A page of libraries read the year in review before Continue Watching and the libraries'
// own rows. On a slow disk that takes ten seconds, and nothing else was left to be shown.
func TestTheYearInReviewComesAfterWhatPeopleOpenHomeFor(t *testing.T) {
	for path, lists := range map[string]int{"/hubs/promoted?count=12": 1, "/hubs/promoted?count=12&contentDirectoryID=1,2": 2} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var order []string
				note := func(what string) func() {
					return func() { mu.Lock(); defer mu.Unlock(); order = append(order, what) }
				}
				f, source, _ := silentHome(&ownerUser)
				defer f.srv.Close()
				source.layout, source.takes, source.asked = "arranged", 3*time.Second, note("rows")
				f.srv.setDiscovery(&frontend.DiscoveryFeatures{Personal: slowReview{takes: 10 * time.Second, asked: note("review")}})
				w, took := openHome(t, f, &ownerUser, path)
				if body := w.Body.String(); !strings.Contains(body, fightClub.Title) || !strings.Contains(body, "Picks") {
					t.Errorf("%d after %s: %.300s", w.Code, took, body)
				}
				mu.Lock()
				defer mu.Unlock()
				if slices.Index(order, "review") != lists {
					t.Errorf("read in this order: %v", order)
				}
			})
		})
	}
}
