package state

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Ratings, the views that an episode adds to its season and show, and a title
// that comes back into Continue Watching are accepted while something holds
// SQLite's only writer, and shown at once. What is written later is what a free
// writer gets, also when the server stops first.
func TestRatingsAndReturnsOutliveAHeldWriter(t *testing.T) {
	ctx := t.Context()
	film, second := core.MovieKey(7), core.MovieKey(8)
	episode, season, show := core.EpisodeKey(9, 1, 2), core.SeasonKey(9, 1), core.ShowKey(9)
	everything := []core.RatingKey{film, second, episode, season, show}
	for name, change := range map[string]func(*State) error{
		"rated":        func(s *State) error { return s.RateExact(ctx, 1, film, 8) },
		"rated 0 - 10": func(s *State) error { return s.Rate(ctx, 1, film, 3.5) },
		"changed their mind": func(s *State) error {
			if err := s.RateExact(ctx, 1, film, 2); err != nil {
				return err
			}
			return s.RateExact(ctx, 1, film, 9)
		},
		"cleared": func(s *State) error {
			if err := s.RateExact(ctx, 1, second, 7); err != nil {
				return err
			}
			return s.RateExact(ctx, 1, second, -1)
		},
		"rated and watched": func(s *State) error {
			if err := s.RateExact(ctx, 1, film, 6); err != nil {
				return err
			}
			return s.ScrobbleTree(ctx, 1, film, []core.RatingKey{film}, true)
		},
		"episodes seen to the end": func(s *State) error {
			for range 2 {
				if err := s.TouchParents(ctx, 1, episode, s.now(), true); err != nil {
					return err
				}
			}
			return s.TouchParents(ctx, 1, episode, s.now(), false)
		},
		"film comes back":    func(s *State) error { return s.RestoreContinue(ctx, 1, film) },
		"episode comes back": func(s *State) error { return s.RestoreContinue(ctx, 1, episode) },
		"nothing to restore": func(s *State) error { return s.RestoreContinue(ctx, 1, second) },
	} {
		t.Run(name, func(t *testing.T) {
			run := func(held, stop bool) (shown, rows []string) {
				db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "watch.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				s := New(db, Options{PendingSQLite: true})
				if _, err := db.ExecContext(ctx, `INSERT INTO state_continue_hidden(user_id,item_key) VALUES(1,?),(1,?)`, film, show); err != nil {
					t.Fatal(err)
				}
				release := func() {}
				if held {
					tx, err := db.BeginTx(ctx, nil)
					if err != nil {
						t.Fatal(err)
					}
					release = func() { _ = tx.Rollback() }
				}
				if err := change(s); err != nil {
					t.Fatalf("held %v: %v", held, err)
				}
				look := func(read func(context.Context, int64, []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error)) {
					t.Helper()
					status, err := read(ctx, 1, everything)
					if err != nil {
						t.Fatal(err)
					}
					for _, key := range everything {
						ws := status[key]
						shown = append(shown, fmt.Sprint(key, " rated ", ws.UserRating, !ws.LastRatedAt.IsZero(), " seen ", ws.ViewCount))
					}
				}
				look(s.GetMany)
				look(s.PageUserData)
				hidden, err := s.ContinueHidden(ctx, 1, everything)
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range everything {
					_, one, err := s.ContinueHiddenAt(ctx, 1, key)
					if err != nil {
						t.Fatal(err)
					}
					shown = append(shown, fmt.Sprint(key, " removed ", hidden[key], one))
				}
				release()
				if !stop {
					if idle := s.WatchWritesIdle(); idle != nil {
						<-idle
					}
				}
				if err := s.Close(ctx); err != nil {
					t.Fatal(err)
				}
				for _, query := range []string{
					`SELECT 'watch '||rating_key||' '||user_rating||' '||(rating_at<>0)||' '||view_count||' '||(last_viewed_at<>0) FROM state_watch ORDER BY rating_key`,
					`SELECT 'removed '||item_key FROM state_continue_hidden ORDER BY item_key`,
				} {
					found, err := db.QueryContext(ctx, query)
					if err != nil {
						t.Fatal(err)
					}
					for found.Next() {
						var row string
						if err := found.Scan(&row); err != nil {
							t.Fatal(err)
						}
						rows = append(rows, row)
					}
					found.Close()
				}
				return shown, rows
			}
			shown, rows := run(false, false)
			for _, stop := range []bool{false, true} {
				heldShown, heldRows := run(true, stop)
				if !reflect.DeepEqual(heldShown, shown) {
					t.Errorf("shown while held\n%q\nwith a free writer\n%q", heldShown, shown)
				}
				if !reflect.DeepEqual(heldRows, rows) {
					t.Errorf("server stops first %v: written\n%q\nwith a free writer\n%q", stop, heldRows, rows)
				}
			}
		})
	}
}
