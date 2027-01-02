package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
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
		"cleared after another server's clock": func(s *State) error {
			if err := s.RateExact(ctx, 1, second, 5); err != nil {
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
		"position in Vela": func(s *State) error {
			for _, at := range []time.Duration{10 * time.Minute, 20 * time.Minute} {
				tell, err := s.AcceptProgress(ctx, 1, film, at, time.Hour, "playing")
				if err != nil {
					return err
				}
				tell()
			}
			return nil
		},
		"position in Silo": func(s *State) error {
			// It is told to send the report again, and does once the writer is free.
			err := s.ProgressWithReceipt(ctx, 1, film, 10*time.Minute, time.Hour, "stopped", func(*sql.Tx) error { return nil })
			if errors.Is(err, frontend.ErrSessionBusy) {
				err = nil
			}
			return err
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
						shown = append(shown, fmt.Sprint(key, " rated ", ws.UserRating, !ws.LastRatedAt.IsZero(), " seen ", ws.ViewCount, " at ", ws.ViewOffset))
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
					`SELECT 'watch '||rating_key||' '||user_rating||' '||(rating_at<>0)||' '||view_count||' '||view_offset_ns||' '||(last_viewed_at<>0) FROM state_watch ORDER BY rating_key`,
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

// Another server's clock can be ahead of this one. What it stored with a time that
// has not come yet never swallows what the viewer gives now.
func TestRatingBesideAClockThatIsAhead(t *testing.T) {
	ctx := t.Context()
	film := core.MovieKey(7)
	for _, held := range []bool{false, true} {
		db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "watch.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s := New(db, Options{PendingSQLite: true})
		theirs := 4.0
		if err := s.ApplyRemote(ctx, 1, film, nil, time.Time{}, &theirs, time.Now().Add(time.Hour)); err != nil {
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
		if err := s.RateExact(ctx, 1, film, 9); err != nil {
			t.Fatal(err)
		}
		check := func(when string) {
			t.Helper()
			if status, err := s.Get(ctx, 1, film); err != nil || status.UserRating != 9 {
				t.Errorf("held %t, %s: rated %v, %v", held, when, status.UserRating, err)
			}
		}
		check("at once")
		release()
		if idle := s.WatchWritesIdle(); idle != nil {
			<-idle
		}
		check("written")
		if err := s.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// An older rating that waits never comes after a newer one that was written
// directly, also when that one was cleared and has no time.
func TestNoOlderRatingFollowsANewerOne(t *testing.T) {
	ctx := t.Context()
	film := core.MovieKey(7)
	k := progressKey{1, film, watchRating}
	for name, newer := range map[string]float64{"another": 3, "cleared": -1} {
		s, now := newTestState(t)
		if store.DialectOf(s.db) != store.SQLite {
			t.Skip("PostgreSQL has no queue")
		}
		p := holdWriterQueue(t, s)
		rate := func(rating float64) {
			t.Helper()
			*now = now.Add(time.Second)
			if err := s.RateExact(ctx, 1, film, rating); err != nil {
				t.Fatal(err)
			}
		}
		// While one waits the next goes behind it.
		if _, err := p.put(k, pendingWrite{progress: progressWrite{at: *now}}); err != nil {
			t.Fatal(err)
		}
		rate(8)
		older := p.entries[k]
		// The newer one is written directly.
		p.refused = true
		rate(newer)
		if len(p.entries) != 0 {
			t.Errorf("%s: the older one still waits", name)
		}
		// The queue had already begun with the older one.
		if err := p.apply(ctx, k, older); err != nil {
			t.Fatal(err)
		}
		if status, err := s.Get(ctx, 1, film); err != nil || status.UserRating != max(newer, 0) {
			t.Errorf("%s: rated %v, %v", name, status.UserRating, err)
		}
	}
}

// "Remove from Continue Watching" closes the queue until everything in it is
// written. A rating given meanwhile follows then.
func TestRatingWaitsWhileTheQueueIsClosed(t *testing.T) {
	ctx := t.Context()
	s, now := newTestState(t)
	if store.DialectOf(s.db) != store.SQLite {
		t.Skip("PostgreSQL has no queue")
	}
	film := core.MovieKey(7)
	k := progressKey{1, film, watchRating}
	p := holdWriterQueue(t, s)
	if _, err := p.put(k, pendingWrite{progress: progressWrite{at: *now}}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Second)
	if err := s.RateExact(ctx, 1, film, 8); err != nil {
		t.Fatal(err)
	}
	p.fences = map[int64]*pendingFence{1: {done: make(chan struct{}), remaining: 1}}
	*now = now.Add(time.Second)
	left, leave := context.WithCancel(ctx)
	leave()
	if err := s.RateExact(left, 1, film, 3); !errors.Is(err, context.Canceled) {
		t.Errorf("does not wait for the older one: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.RateExact(ctx, 1, film, -1) }()
	replayWriterQueue(t, p)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if status, err := s.Get(ctx, 1, film); err != nil || status.UserRating != 0 {
		t.Errorf("rated %v, %v", status.UserRating, err)
	}
}
