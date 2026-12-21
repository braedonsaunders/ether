package state

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// linkedTitle is one title under two keys. The link can appear at any time.
type linkedTitle struct {
	old, current core.RatingKey
	linked       atomic.Bool
}

func newLinkedTitle(t *testing.T, n int64) *linkedTitle {
	t.Helper()
	old, ok := core.AllocatedKey(core.KindMovie, n)
	if !ok {
		t.Fatal("no allocated key")
	}
	return &linkedTitle{old: old, current: core.MovieKey(n + 500)}
}

func (l *linkedTitle) options() Options {
	resolve := func(key core.RatingKey) core.RatingKey {
		if key == l.old && l.linked.Load() {
			return l.current
		}
		return key
	}
	return Options{
		HoldWatchReplay: true,
		ResolveTitleAlias: func(_ context.Context, _ *sql.Tx, key core.RatingKey) (core.RatingKey, error) {
			return resolve(key), nil
		},
		ResolveTitleAliases: func(_ context.Context, _ *sql.Tx, keys []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
			out := map[core.RatingKey]core.RatingKey{}
			for _, key := range keys {
				if title := resolve(key); title != key {
					out[key] = title
				}
			}
			return out, nil
		},
	}
}

// eachLink runs a sequence with the link made before any write, and made
// only once the queued ones are accepted.
func eachLink(t *testing.T, run func(t *testing.T, title *linkedTitle, link func())) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprint("linked while queued ", late), func(t *testing.T) {
			title := newLinkedTitle(t, 7)
			title.linked.Store(!late)
			run(t, title, func() { title.linked.Store(true) })
		})
	}
}

// A mark waits under the title's old key while a direct write reaches the
// title first. The worker is held, so the order is the same every time.
func TestDirectWriteFollowsMarksUnderALinkedKey(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		name   string
		write  func(s *State, ctx context.Context, key core.RatingKey) error
		views  int
		plays  int
		offset time.Duration
	}{
		{"unwatched", func(s *State, ctx context.Context, key core.RatingKey) error {
			return s.UnscrobbleMany(ctx, 1, []core.RatingKey{key})
		}, 0, 1, 0},
		{"watched again", func(s *State, ctx context.Context, key core.RatingKey) error {
			return s.ScrobbleMany(ctx, 1, []core.RatingKey{key})
		}, 2, 2, 0},
		{"resumed", func(s *State, ctx context.Context, key core.RatingKey) error {
			return s.ProgressWithReceipt(ctx, 1, key, 20*time.Minute, time.Hour, "playing", func(*sql.Tx) error { return nil })
		}, 1, 1, 20 * time.Minute},
		{"tree", func(s *State, ctx context.Context, key core.RatingKey) error {
			return s.ScrobbleTree(ctx, 1, key, []core.RatingKey{key, core.MovieKey(900)}, false)
		}, 0, 1, 0},
		{"account mark", func(s *State, ctx context.Context, key core.RatingKey) error {
			return s.ApplyRemote(ctx, 1, key, &yes, time.Now().Add(time.Hour), nil, time.Time{})
		}, 1, 1, 0},
		{"account position", func(s *State, ctx context.Context, key core.RatingKey) error {
			return s.ApplyRemoteResume(ctx, 1, key, 25*time.Minute, time.Now().Add(time.Hour))
		}, 1, 1, 25 * time.Minute},
		{"import", func(s *State, ctx context.Context, key core.RatingKey) error {
			return s.ImportTransaction(ctx, func(*sql.Tx) (ImportBatch, error) {
				return ImportBatch{Records: []ImportRecord{{UserID: 1, Key: key, Views: 3, ViewedAt: time.Now().Add(time.Hour)}}}, nil
			})
		}, 3, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachLink(t, func(t *testing.T, title *linkedTitle, link func()) {
				db := openWatchFile(t, t.TempDir())
				s := openWatchState(t, db, title.options())
				must(t, s.Scrobble(t.Context(), 1, title.old))
				link()
				must(t, tc.write(s, t.Context(), title.current))
				if n := s.PendingWatchWrites(); n != 0 {
					t.Fatalf("%d older writes still queued", n)
				}
				s.StartWatchReplay()
				waitWatchIdle(t, s)
				requireWatch(t, s, 1, title.current, tc.views, tc.offset)
				requirePlays(t, db, title.current, tc.plays)
			})
		})
	}
}

// Writes to one title alternate between its keys. They apply in the order
// they were accepted, also after a restart, and even if the clock ran
// backwards between them.
func TestQueuedWritesUnderLinkedKeysInterleave(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, step := range []time.Duration{time.Second, 0, -time.Second} {
			t.Run(fmt.Sprintf("restart %v clock %s", restart, step), func(t *testing.T) {
				eachLink(t, func(t *testing.T, title *linkedTitle, link func()) {
					ctx := t.Context()
					now := time.Now().UTC()
					opts := title.options()
					opts.Now = func() time.Time { return now }
					db := openWatchFile(t, t.TempDir())
					s := openWatchState(t, db, opts)
					// Views: 1, 2, 0, 1, 2. Any other order ends elsewhere.
					must(t, s.Scrobble(ctx, 1, title.current))
					now = now.Add(step)
					must(t, s.Scrobble(ctx, 1, title.old))
					now = now.Add(step)
					must(t, s.Unscrobble(ctx, 1, title.current))
					now = now.Add(step)
					must(t, s.Scrobble(ctx, 1, title.old))
					now = now.Add(step)
					must(t, s.Scrobble(ctx, 1, title.current))
					link()
					if restart {
						must(t, s.Close(ctx)) // held: all of it stays in the journal
						s = openWatchState(t, db, opts)
					}
					s.StartWatchReplay()
					waitWatchIdle(t, s)
					requireWatch(t, s, 1, title.current, 2, 0)
					requirePlays(t, db, title.current, 4)
					must(t, s.pending.retireApplied())
					if n := journalRows(t, s); n != 0 {
						t.Fatalf("journal still has %d rows", n)
					}
				})
			})
		}
	}
}

// Playback and browsing read watch state constantly. A save stuck on the
// disk, with another writer holding the database, must not hold them up.
func TestReadsDoNotWaitForAStuckWatchSave(t *testing.T) {
	ctx := t.Context()
	db := openWatchFile(t, t.TempDir())
	s := openWatchState(t, db, Options{})
	seen, saving := core.MovieKey(81), core.MovieKey(82)
	holdWatchWriter(t, db)
	must(t, s.Progress(ctx, 1, seen, 15*time.Minute, time.Hour, "paused"))

	stuck, free := make(chan struct{}), make(chan struct{})
	failWatchCommits(t, func(call int) (bool, bool) {
		if call == 1 {
			close(stuck)
			<-free
		}
		return false, false
	})
	saved := make(chan error, 1)
	go func() { saved <- s.Scrobble(ctx, 1, saving) }()
	<-stuck

	// Every read finishes while the save is stuck; one that waited for it
	// would never return.
	read := make(chan error, 1)
	go func() {
		read <- func() error {
			ws, err := s.GetMany(ctx, 1, []core.RatingKey{seen, saving})
			if err != nil {
				return err
			}
			if ws[seen].ViewOffset != 15*time.Minute || ws[saving].ViewCount != 0 {
				return fmt.Errorf("read %+v", ws)
			}
			items, err := s.InProgress(ctx, 1, 10)
			if err != nil {
				return err
			}
			if len(items) != 1 {
				return fmt.Errorf("%d items in progress, want 1", len(items))
			}
			if s.PendingWatchRevision(1) == 0 || !s.HasPendingWatch(1) || s.PendingWatchWrites() != 1 {
				return fmt.Errorf("the queue is not visible")
			}
			return nil
		}()
	}()
	select {
	case err := <-read:
		must(t, err)
	case <-time.After(time.Minute):
		t.Error("reads waited for the save")
	}
	close(free)
	must(t, <-saved)
	requireWatch(t, s, 1, saving, 1, 0)
}
