package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Two writers of titles can meet in the word counts of the search, and PostgreSQL ends one
// of them. The episodes that were found playable are recorded all the same.
func TestPostgresPlayableEpisodesSurviveADeadlock(t *testing.T) {
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	if store.DialectOf(c.db) != store.Postgres {
		t.Skip("SQLite has one writer")
	}
	ctx, episode := t.Context(), core.EpisodeKey(700_001, 1, 1)
	// The sequence counts on when the transaction is rolled back, so only the first fails.
	if _, err := c.db.ExecContext(ctx, `CREATE SEQUENCE tries;
CREATE FUNCTION first_try_fails() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF nextval('tries')=1 THEN RAISE EXCEPTION 'deadlock detected' USING ERRCODE='40P01'; END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER first_try_fails AFTER INSERT ON catalog_episode_release FOR EACH STATEMENT EXECUTE FUNCTION first_try_fails()`); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := c.RecordPlayableEpisodes(ctx, []core.RatingKey{episode}, at); err != nil {
		t.Fatal(err)
	}
	var tries, recorded int64
	if err := c.db.QueryRowContext(ctx, `SELECT (SELECT last_value FROM tries),(SELECT earliest_ts FROM catalog_episode_release WHERE key=?)`, int64(episode)).Scan(&tries, &recorded); err != nil {
		t.Fatal(err)
	}
	if tries != 2 || recorded != at.Unix() {
		t.Errorf("%d tries recorded %d, want 2 and %d", tries, recorded, at.Unix())
	}
}
