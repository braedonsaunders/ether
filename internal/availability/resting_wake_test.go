package availability

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A setting that says which copies need a check reaches the resting ones within the hour,
// also when it changed while Ether was off. The same settings once more reach none.
func TestChangedNeedsWakeRestingCopies(t *testing.T) {
	const day = 24 * time.Hour
	for name, tc := range map[string]struct {
		protocol string
		episodes bool
		before   func(*config.Availability)
		change   func(*config.Availability) // nil: saved again as it was
	}{
		"checks switched on":     {protocol: core.ProtocolTorrent, change: func(a *config.Availability) { a.Verify = true }},
		"a higher allowance":     {protocol: core.ProtocolUsenet, before: func(a *config.Availability) { a.Verify = true }, change: func(a *config.Availability) { a.Checks = 500 }},
		"shows once playable":    {protocol: core.ProtocolTorrent, episodes: true, before: func(a *config.Availability) { a.ShowMode = config.ModeImmediate }, change: func(a *config.Availability) { a.ShowMode = config.ModePlayable }},
		"the same settings":      {protocol: core.ProtocolTorrent},
		"the same, with a limit": {protocol: core.ProtocolUsenet, before: func(a *config.Availability) { a.Verify = true }},
	} {
		for _, off := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: ", while Ether was off"}[off], func(t *testing.T) {
				ctx := t.Context()
				released := 1000 * day
				if tc.episodes {
					released = 10 * time.Hour
				}
				x := titlesWithCopiesOf(t, tc.protocol, tc.episodes, released, func(a *config.Availability) {
					a.Verify = false
					if tc.before != nil {
						tc.before(a)
					}
				})
				for range 25 * 4 {
					x.now = x.now.Add(15 * time.Minute)
					if err := x.s.cycle(ctx, false); err != nil {
						t.Fatal(err)
					}
				}
				// Whoever is woken is due sooner than before, whoever is judged later.
				for _, q := range restTriggers(store.DialectOf(x.s.db)) {
					if _, err := x.s.db.ExecContext(ctx, q); err != nil {
						t.Fatal(err)
					}
				}
				paused := x.now.Add(23 * time.Hour).Unix()
				if _, err := x.s.db.ExecContext(ctx, `UPDATE availability_releases SET last_attempt_at=?,next_check=? WHERE id='r7-1'`, x.now.Unix(), paused); err != nil {
					t.Fatal(err)
				}
				if _, err := x.s.db.ExecContext(ctx, `DELETE FROM copy_moves`); err != nil {
					t.Fatal(err)
				}
				if off {
					again, err := New(x.s.d)
					if err != nil {
						t.Fatal(err)
					}
					x.s = again
				}
				if tc.change != nil {
					tc.change(&x.c.Availability)
				}
				for range 60 {
					x.now = x.now.Add(time.Minute)
					if err := x.s.cycle(ctx, false); err != nil {
						t.Fatal(err)
					}
				}
				count := func(where string) (n int) {
					t.Helper()
					if err := x.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_releases WHERE `+where).Scan(&n); err != nil {
						t.Fatal(err)
					}
					return n
				}
				if tc.change == nil {
					if n := count(`id IN (SELECT id FROM copy_moves WHERE woken=1)`); n != 0 {
						t.Fatalf("%d copies were woken by the settings they rested by", n)
					}
					return
				}
				// A title with a checked copy is out of this queue.
				if n := count(`id<>'r7-1' AND id NOT IN (SELECT id FROM copy_moves WHERE woken=0) AND rating_key NOT IN (SELECT rating_key FROM availability_releases WHERE verified_at>0)`); n != 0 {
					t.Fatalf("%d copies were not judged within the hour", n)
				}
				if n := count(`id IN (SELECT id FROM copy_moves)`); n == 0 {
					t.Fatal("no copy was judged at all")
				}
				if n := count(`id='r7-1' AND id IN (SELECT id FROM copy_moves WHERE woken=1)`); n != 0 {
					t.Fatal("the pause after a check was cut short")
				}
			})
		}
	}
}

func restTriggers(d store.Dialect) []string {
	if d == store.Postgres {
		return []string{`CREATE TABLE copy_moves(id TEXT, woken INTEGER)`,
			`CREATE FUNCTION copy_moved() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO copy_moves VALUES(NEW.id,CASE WHEN NEW.next_check<OLD.next_check THEN 1 ELSE 0 END); RETURN NULL; END $$`,
			`CREATE TRIGGER copy_moved AFTER UPDATE ON availability_releases FOR EACH ROW WHEN (NEW.next_check<>OLD.next_check) EXECUTE FUNCTION copy_moved()`}
	}
	return []string{`CREATE TABLE copy_moves(id TEXT, woken INTEGER)`,
		`CREATE TRIGGER copy_moved AFTER UPDATE ON availability_releases WHEN NEW.next_check<>OLD.next_check BEGIN INSERT INTO copy_moves VALUES(NEW.id,NEW.next_check<OLD.next_check); END`}
}
