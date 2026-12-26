package catalog

import "github.com/braedonsaunders/ether/internal/store"

// Betas of 0.4.2 kept a copy of every credit with its title's popularity
// (catalog_person_title_rank), 135 MB for 55,000 films and 53,000 series, and wrote all
// of a title's rows when its popularity changed. person_top.go reads the credits
// themselves.
func init() {
	store.RegisterRetired(store.Retired{
		Tables: []string{"catalog_person_title_rank", "catalog_person_title_rank_progress"},
		Steps:  []string{"catalog/105", "catalog_person_title_rank_backfill", "catalog_person_title_rank_pg", "catalog_person_credit_order"},
		Heirs:  []string{"catalog"},
		SQLite: `
DROP VIEW IF EXISTS catalog_search_credits;` + searchCreditsView,
		Postgres: `
DROP TRIGGER IF EXISTS catalog_person_title_rank_title ON catalog_titles;
DROP TRIGGER IF EXISTS catalog_person_title_rank_credit ON catalog_credits;
DROP VIEW IF EXISTS catalog_search_credits;` + searchCreditsView + `
DROP FUNCTION IF EXISTS catalog_person_title_rank_title();
DROP FUNCTION IF EXISTS catalog_person_title_rank_credit();
DROP FUNCTION IF EXISTS catalog_project_person_credit(BIGINT, BIGINT);`,
	})
}

// searchCreditsView is what the view over the copy said, from the credits. Only a beta
// that opens the database again reads it.
const searchCreditsView = `
CREATE VIEW catalog_search_credits AS
	SELECT DISTINCT cr.person_tmdb,t.type,t.popularity,t.key AS canonical_key
	FROM catalog_credits cr JOIN catalog_titles t ON t.key=cr.key
	WHERE cr.person_tmdb>0 AND t.adult=0;`
