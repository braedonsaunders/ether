package availability

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// quietDay counts how often one copy is written while a day goes by and no list brings
// anything new.
func quietDay(t *testing.T, x *fixture, hours int) (perCopy float64) {
	t.Helper()
	ctx := t.Context()
	trigger := `CREATE TRIGGER copy_written AFTER UPDATE ON availability_releases BEGIN INSERT INTO copy_writes VALUES(1); END`
	if store.DialectOf(x.s.db) == store.Postgres {
		trigger = `CREATE FUNCTION copy_written() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO copy_writes VALUES(1); RETURN NULL; END $$;
 CREATE TRIGGER copy_written AFTER UPDATE ON availability_releases FOR EACH ROW EXECUTE FUNCTION copy_written()`
	}
	for _, q := range []string{`CREATE TABLE copy_writes(n INTEGER)`, trigger} {
		if _, err := x.s.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for range hours * 4 {
		x.now = x.now.Add(15 * time.Minute)
		if err := x.s.cycle(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	var writes, copies int
	if err := x.s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM copy_writes),(SELECT COUNT(*) FROM availability_releases)`).Scan(&writes, &copies); err != nil || copies == 0 {
		t.Fatal(copies, err)
	}
	return float64(writes) / float64(copies)
}

func titlesWithCopies(t *testing.T, protocol string, verify bool, released time.Duration) *fixture {
	t.Helper()
	return titlesWithCopiesOf(t, protocol, false, released, func(a *config.Availability) { a.Verify = verify })
}

func titlesWithCopiesOf(t *testing.T, protocol string, episodes bool, released time.Duration, set func(*config.Availability)) *fixture {
	t.Helper()
	x := setup(t)
	x.c.Availability = config.DefaultAvailability()
	set(&x.c.Availability)
	x.c.Debrid.Providers = []config.DebridProvider{{Enabled: true, Kind: "fake", APIKey: "key"}}
	x.f.sources[0].Protocol = protocol
	var page []core.Release
	for n := range 30 {
		title := core.Title{Key: core.MovieKey(int64(100 + n)), Type: core.TypeMovie, Title: fmt.Sprintf("Film %d", n), Released: x.now.Add(-released), HomeReleased: x.now.Add(-released)}
		if episodes {
			title.Key, title.Type = core.EpisodeKey(7, 1, n+1), core.TypeEpisode
		}
		x.cat.titles[title.Key] = title
		for c := range 3 {
			r := core.Release{ID: fmt.Sprintf("r%d-%d", n, c), Name: title.Title, IndexerID: "f", Protocol: protocol}
			switch protocol {
			case core.ProtocolTorrent:
				r.InfoHash = fmt.Sprintf("%040x", n*10+c+1)
			case core.ProtocolHTTP:
				r.StreamOnDemand = true
			default:
				r.NZBURL = "https://indexer.invalid/" + r.ID
			}
			page = append(page, r)
		}
	}
	x.f.pages = [][]core.Release{page}
	if err := x.s.cycle(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	x.f.fail = core.ErrNotAvailable // the list brings nothing more
	return x
}

// A copy that nobody has to check, or that can't be, rests. A new wish of the owner still
// reaches each of them.
func TestCopiesNobodyChecksRest(t *testing.T) {
	const day = 24 * time.Hour
	for name, tc := range map[string]struct {
		protocol string
		verify   bool
		released time.Duration
		most     float64
	}{
		"torrents of old titles":       {core.ProtocolTorrent, false, 1000 * day, 2},
		"usenet of old titles":         {core.ProtocolUsenet, false, 1000 * day, 2},
		"torrents of new titles":       {core.ProtocolTorrent, false, 10 * day, 5},
		"links nobody can check":       {core.ProtocolHTTP, true, 1000 * day, 5},
		"the day's allowance is spent": {core.ProtocolUsenet, true, 1000 * day, 7},
	} {
		t.Run(name, func(t *testing.T) {
			x := titlesWithCopies(t, tc.protocol, tc.verify, tc.released)
			if got := quietDay(t, x, 25); got > tc.most {
				t.Fatalf("each copy was written %.1f times in 25 hours, want %.0f at most", got, tc.most)
			}
			// A title with a checked copy is out of this queue.
			unjudged := func() (n int) {
				t.Helper()
				if err := x.s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM availability_releases WHERE policy<>? AND rating_key NOT IN (SELECT rating_key FROM availability_releases WHERE verified_at>0)`, x.s.policy()).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if n := unjudged(); n != 0 {
				t.Fatalf("%d copies were not judged by today's settings", n)
			}
			x.c.Resolver.BlockedTerms = append(x.c.Resolver.BlockedTerms, "camrip")
			if unjudged() == 0 {
				t.Fatal("the settings are not new")
			}
			for range 30 {
				x.now = x.now.Add(time.Minute)
				if err := x.s.cycle(t.Context(), false); err != nil {
					t.Fatal(err)
				}
			}
			if n := unjudged(); n != 0 {
				t.Fatalf("%d copies were not judged by the new settings", n)
			}
		})
	}
}
