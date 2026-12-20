package availability

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	const component = "availability_movie_publication"
	store.RegisterAfter(component, "availability_gate", "availability_home_release_sources", "availability_torrent_file_evidence", "catalog_section_hub_revision")
	store.Register(component, 1, recheckMoviePublicationSQL(store.SQLite))
	store.RegisterDialect(component, 1, store.Postgres, recheckMoviePublicationSQL(store.Postgres))
}

// Sticky openings and the home-source flag predate the publication check.
// Clear admissions for movies still awaiting home release, then let the
// normal queue rejudge each retained descriptor before reusing its check.
func recheckMoviePublicationSQL(d store.Dialect) string {
	now := "(" + store.ClockMillisSQL(d) + ")/1000"
	pending := `WITH movie_dates AS (
 SELECT t.key,t.released_ts,
 COALESCE((SELECT MIN(released_ts) FROM catalog_home_release_dates WHERE key=t.key AND kind BETWEEN 1 AND 3),0) AS cinema,
 COALESCE((SELECT MIN(released_ts) FROM catalog_home_release_dates WHERE key=t.key AND kind IN (4,5)),
 CASE WHEN h.theatrical=-1 AND NOT EXISTS (SELECT 1 FROM catalog_home_release_dates WHERE key=t.key) THEN h.earliest_ts ELSE 0 END) AS home
 FROM catalog_titles t LEFT JOIN catalog_home_release h ON h.key=t.key WHERE t.type='movie'
 ), pending_movies AS (
 SELECT key FROM movie_dates WHERE home>(` + now + `)+86400
 OR (home=0 AND ((released_ts<>0 AND released_ts>=(` + now + `)-2592000) OR (cinema<>0 AND cinema>=(` + now + `)-2592000)))
 )
 `
	return pending + `DELETE FROM availability_gate WHERE closed=0 AND rating_key IN (SELECT key FROM pending_movies);
` + pending + `UPDATE catalog_section_hub_revision SET generation=generation+1,visibility=visibility+1
 WHERE media='movie' AND EXISTS (SELECT 1 FROM catalog_home_release_sources WHERE key IN (SELECT key FROM pending_movies));
` + pending + `DELETE FROM catalog_home_release_sources WHERE key IN (SELECT key FROM pending_movies);
` + pending + `UPDATE availability_releases SET next_check=0 WHERE rating_key IN (SELECT key FROM pending_movies);`
}
