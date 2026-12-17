package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 96, sectionHubRevisionSQL(false, false))
	store.RegisterDialect("catalog", 96, store.Postgres, sectionHubRevisionSQL(true, false))
	store.RegisterLocalTable("catalog_section_hub_pending")
	// The pending rows are a commit-time queue, not state: the restored
	// catalog_section_hub_revision already holds the published counters.
	// Replaying title inserts into the queue would publish them a second
	// time at commit.
	store.RegisterRestore("catalog_section_hub_pending", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return nil, nil
	}, "catalog_section_hub_pending")
	const component = "catalog_section_hub_commit"
	store.RegisterAfter(component, "catalog", "catalog_home_release_sources")
	store.Register(component, 1, "SELECT 1;")
	store.RegisterSQLiteAdditions(component, 1) // Only PostgreSQL changes.
	store.RegisterDialect(component, 1, store.Postgres, sectionHubPendingSQL+sectionHubRevisionSQL(true, true)+`
CREATE OR REPLACE FUNCTION catalog_home_sources_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN PERFORM catalog_queue_section_hub_revision('movie', 0); RETURN NULL; END; $$;
`)
}

// A title trigger must not hold a shared revision row while the transaction
// can still wait for other title keys. Accumulate the exact increments in
// a row private to this transaction, then publish them together at commit.
const sectionHubPendingSQL = `
CREATE TABLE catalog_section_hub_pending (
 xid BIGINT PRIMARY KEY,
 movie_generation BIGINT NOT NULL, movie_visibility BIGINT NOT NULL,
 show_generation BIGINT NOT NULL, show_visibility BIGINT NOT NULL
);
CREATE FUNCTION catalog_queue_section_hub_revision(kind TEXT, loss INTEGER) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO catalog_section_hub_pending AS p
 VALUES (txid_current(), (kind='movie')::integer, CASE WHEN kind='movie' THEN loss ELSE 0 END,
                         (kind='show')::integer, CASE WHEN kind='show' THEN loss ELSE 0 END)
 ON CONFLICT (xid) DO UPDATE SET
  movie_generation=p.movie_generation+EXCLUDED.movie_generation,
  movie_visibility=p.movie_visibility+EXCLUDED.movie_visibility,
  show_generation=p.show_generation+EXCLUDED.show_generation,
  show_visibility=p.show_visibility+EXCLUDED.show_visibility;
END $$;
CREATE FUNCTION catalog_publish_section_hub_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE delta catalog_section_hub_pending%ROWTYPE;
BEGIN
 DELETE FROM catalog_section_hub_pending WHERE xid=NEW.xid RETURNING * INTO delta;
 -- A mixed movie and show transaction always takes the movie lock first.
 IF delta.movie_generation>0 THEN
  UPDATE catalog_section_hub_revision
  SET generation=generation+delta.movie_generation, visibility=visibility+delta.movie_visibility
  WHERE media='movie';
 END IF;
 IF delta.show_generation>0 THEN
  UPDATE catalog_section_hub_revision
  SET generation=generation+delta.show_generation, visibility=visibility+delta.show_visibility
  WHERE media='show';
 END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER catalog_publish_section_hub_revision
 AFTER INSERT ON catalog_section_hub_pending DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW EXECUTE FUNCTION catalog_publish_section_hub_revision();
`

// Keep these counters in the title transaction. Summary and detail upserts,
// bulk mirrors, and direct edits all compare the values that actually landed.
func sectionHubRevisionSQL(postgres, deferRevision bool) string {
	const schema = `CREATE TABLE catalog_section_hub_revision (
		media TEXT PRIMARY KEY, generation BIGINT NOT NULL DEFAULT 0, visibility BIGINT NOT NULL DEFAULT 0
	);
	INSERT INTO catalog_section_hub_revision(media) VALUES ('movie'),('show');`
	// Show rows also depend on their seasons and episodes.
	media := func(row string) string {
		return "CASE WHEN " + row + ".type='movie' THEN 'movie' ELSE 'show' END"
	}
	changed := func(columns ...string) string {
		op := " IS NOT "
		if postgres {
			op = " IS DISTINCT FROM "
		}
		for i, col := range columns {
			columns[i] = "OLD." + col + op + "NEW." + col
		}
		return "(" + strings.Join(columns, " OR ") + ")"
	}
	// A change to a membership predicate may remove titles. Ranking changes
	// can use the existing response while new rows are assembled.
	visibility := changed("type", "key", "adult", "released_ts", "release_epoch",
		"show_key", "season", "episode", "content_rating", "content_rating_rank", "enforcement_rating",
		"language", "runtime_sec", "year", "collection_id", "status", "manual_type", "manual_library") +
		" OR NEW.browsable<OLD.browsable OR (OLD.type='movie' AND OLD.browsable=0 AND (NEW.popularity<OLD.popularity OR NEW.vote_count<OLD.vote_count))"
	ranking := changed("browsable", "sort_title", "title", "popularity", "rating", "vote_count", "added_at",
		"show_added_ts", "last_air_ts", "child_count", "leaf_count")
	stmt := func(where, loss string) string {
		if deferRevision {
			return "PERFORM catalog_queue_section_hub_revision(media," + loss + ") FROM (VALUES ('movie'),('show')) AS kinds(media) WHERE " + where + ";"
		}
		return "UPDATE catalog_section_hub_revision SET generation=generation+1, visibility=visibility+" + loss + " WHERE " + where + ";"
	}
	var sql strings.Builder
	if !deferRevision {
		sql.WriteString(schema)
	}
	trigger := func(table, action, condition, body string) {
		name := "section_hubs_" + table + "_" + strings.ToLower(action)
		when := ""
		if condition != "" {
			when = " WHEN (" + condition + ")"
		}
		if !postgres {
			fmt.Fprintf(&sql, "CREATE TRIGGER %s AFTER %s ON %s%s BEGIN %s END;", name, action, table, when, body)
			return
		}
		if deferRevision {
			fmt.Fprintf(&sql, "CREATE OR REPLACE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %s RETURN NULL; END; $$;", name, body)
			return
		}
		fmt.Fprintf(&sql, "CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %s RETURN NULL; END; $$;", name, body)
		fmt.Fprintf(&sql, "CREATE TRIGGER %s AFTER %s ON %s FOR EACH ROW%s EXECUTE FUNCTION %s();", name, action, table, when, name)
	}
	for _, event := range []struct{ action, when, where, loss string }{
		{"INSERT", "", "media=" + media("NEW"), "0"},
		{"DELETE", "", "media=" + media("OLD"), "1"},
		{"UPDATE", visibility + " OR " + ranking, "media IN (" + media("OLD") + "," + media("NEW") + ")", "CASE WHEN " + visibility + " THEN 1 ELSE 0 END"},
	} {
		trigger("catalog_titles", event.action, event.when, stmt(event.where, event.loss))
	}
	point := func(row string) string {
		return "(SELECT " + media("t") + " FROM catalog_titles t WHERE t.key=" + row + ".key)"
	}
	// Facet and credit membership changes can remove a title from a rule
	// library or a restricted viewer's scope. Credit artwork and names do
	// not change that membership.
	for _, table := range []string{"catalog_genres", "catalog_keywords", "catalog_countries", "catalog_studios", "catalog_credits"} {
		trigger(table, "INSERT", "", stmt("media="+point("NEW"), "0"))
		trigger(table, "DELETE", "", stmt("media="+point("OLD"), "1"))
	}
	trigger("catalog_credits", "UPDATE", changed("key", "person_tmdb", "kind"),
		stmt("media IN ("+point("OLD")+","+point("NEW")+")", "1"))
	trigger("catalog_owner_includes", "INSERT", "", stmt("media="+point("NEW"), "0"))
	trigger("catalog_owner_includes", "DELETE", "", stmt("media="+point("OLD"), "1"))

	// Digital release evidence changes playability, independently of the
	// detail row. Attempts that leave the evidence unchanged are ignored.
	trigger("catalog_home_release", "INSERT", "NEW.checked=1", stmt("media='movie'", "0"))
	trigger("catalog_home_release", "UPDATE", changed("checked", "earliest_ts", "fallback_admitted"),
		stmt("media='movie'", "CASE WHEN OLD.checked=1 AND (NEW.checked=0 OR NEW.earliest_ts=0 OR NEW.earliest_ts>OLD.earliest_ts) THEN 1 ELSE 0 END"))
	trigger("catalog_home_release", "DELETE", "OLD.checked=1", stmt("media='movie'", "1"))
	return sql.String()
}
