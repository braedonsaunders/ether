package livetv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// While the database is away a viewer is judged by the rules last read. They
// still hold for what begins meanwhile, and count no longer than the outage.
func TestAViewersRulesThroughAnOutageOfTheDatabase(t *testing.T) {
	for _, tc := range []struct {
		name          string
		starts        bool   // the viewer comes only during the outage
		rating        string // of what is on during the outage
		taken         bool   // the channel is taken away meanwhile
		broken        bool   // the database is there, but fails
		during, after bool
	}{
		{name: "the same programme goes on", rating: "G", during: true, after: true},
		{name: "a programme above the viewer's limit begins", rating: "R"},
		{name: "the channel was taken away meanwhile", rating: "G", taken: true, during: true},
		{name: "somebody starts during it", starts: true, rating: "G", after: true},
		{name: "the database fails in another way", rating: "G", broken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.OpenMemory(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			database := store.NewAvailability(nil)
			s := testService(t, Options{DB: db, Database: database})
			c := testChannel()
			if _, err := s.SaveChannel(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			u := core.User{ID: 2}
			if err := s.SavePolicy(t.Context(), Policy{UserID: u.ID, MaxRating: "PG"}); err != nil {
				t.Fatal(err)
			}
			ss := &session{ctx: t.Context(), user: u, ready: true, info: SessionInfo{ID: "viewer", UserID: u.ID, Channel: c}}
			sees := func(rating string) bool {
				tag := s.programmePolicy(t.Context(), Programme{Item: Item{Rating: rating}})
				return s.broadcastSegmentAllowed(t.Context(), ss, transcode.Segment{PolicyTags: []any{tag}})
			}
			if !tc.starts && !sees("G") {
				t.Fatal("refused before the outage")
			}
			if tc.taken {
				c.Enabled = false
				if _, err := s.SaveChannel(t.Context(), c); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.broken {
				database.Fail(errors.New("connection refused"))
			}
			rename := func(from, to string) {
				t.Helper()
				if _, err := db.ExecContext(t.Context(), "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
					t.Fatal(err)
				}
			}
			rename("livetv_policies", "gone") // no read gets an answer
			if got := sees(tc.rating); got != tc.during {
				t.Errorf("during the outage the viewer sees it: %v, want %v", got, tc.during)
			}
			if tc.broken {
				return
			}
			rename("gone", "livetv_policies")
			database.OK()
			if got := sees(tc.rating); got != tc.after {
				t.Errorf("after the outage the viewer sees it: %v, want %v", got, tc.after)
			}
		})
	}
}

// The rules are read once. A slow database gets its time, and one that is away
// is given up as soon as that is known.
func TestASlowReadOfAViewersRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		held time.Duration // the database answers after that
		away time.Duration // and is known to be away from then on, 0: never
		took time.Duration
		sees bool // by the rules last read: the channel has been taken away since
	}{
		{name: "it needs three seconds", held: 3 * time.Second, took: 3 * time.Second},
		{name: "it needs a minute", held: time.Minute, took: time.Minute},
		{name: "it hangs, and is known to be away after two seconds", held: time.Minute, away: 2 * time.Second, took: 2 * time.Second, sees: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(store.TestPostgresEnv, "") // a bubble cannot own a PostgreSQL connection
			db, err := store.OpenMemory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			synctest.Test(t, func(t *testing.T) {
				database := store.NewAvailability(nil)
				s := testService(t, Options{DB: db, Database: database, Now: time.Now})
				defer func() {
					s.Close()
					synctest.Wait()
				}()
				c := testChannel()
				if _, err := s.SaveChannel(context.Background(), c); err != nil {
					t.Fatal(err)
				}
				u := core.User{ID: 1, IsOwner: true}
				ss := &session{ctx: context.Background(), user: u, ready: true, info: SessionInfo{ID: "viewer", UserID: u.ID, Channel: c}}
				piece := transcode.Segment{PolicyTags: []any{s.programmePolicy(context.Background(), Programme{Item: Item{Rating: "G"}})}}
				if !s.broadcastSegmentAllowed(context.Background(), ss, piece) {
					t.Fatal("refused at first")
				}
				c.Enabled = false
				if _, err := s.SaveChannel(context.Background(), c); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				conn, err := db.Conn(context.Background()) // the only one there is
				if err != nil {
					t.Fatal(err)
				}
				time.AfterFunc(tc.held, func() { conn.Close() })
				if tc.away > 0 {
					time.AfterFunc(tc.away, func() { database.Fail(errors.New("no route to host")) })
				}
				ctx, stats := store.WithQueryStats(context.Background())
				began := time.Now()
				sees := s.broadcastSegmentAllowed(ctx, ss, piece)
				if took := time.Since(began); sees != tc.sees || took < tc.took || took > tc.took+500*time.Millisecond {
					t.Errorf("sees it: %v after %v, want %v after %v", sees, took, tc.sees, tc.took)
				}
				rules := 0
				for _, q := range stats.Statements() {
					if strings.Contains(q.SQL, "livetv_policies") {
						rules += int(q.Count)
					}
				}
				if rules > 2 { // the second reads the changed channel with them
					t.Errorf("%d reads of the rules", rules)
				}
				time.Sleep(tc.held)
			})
		})
	}
}
