package catalog

import "github.com/braedonsaunders/ether/internal/store"

// Betas of 0.4.2 kept a copy of every credit with its title's popularity
// (catalog_person_title_rank), 135 MB for 55,000 films and 53,000 series, and wrote all
// of a title's rows when its popularity changed. person_top.go reads the credits
// themselves. Search read the copy, and the titles, through two views of its own.
func init() {
	const views = `
DROP VIEW IF EXISTS catalog_search_credits;
DROP VIEW IF EXISTS catalog_search_titles;`
	store.RegisterRetired(store.Retired{
		Tables: []string{"catalog_person_title_rank", "catalog_person_title_rank_progress"},
		Steps: []string{"catalog/105", "catalog_person_title_rank_backfill", "catalog_person_title_rank_pg", "catalog_person_credit_order",
			"catalog_search_source_keys"},
		Heirs:  []string{"catalog"},
		SQLite: views,
		Postgres: `
DROP TRIGGER IF EXISTS catalog_person_title_rank_title ON catalog_titles;
DROP TRIGGER IF EXISTS catalog_person_title_rank_credit ON catalog_credits;` + views + `
DROP FUNCTION IF EXISTS catalog_person_title_rank_title();
DROP FUNCTION IF EXISTS catalog_person_title_rank_credit();
DROP FUNCTION IF EXISTS catalog_project_person_credit(BIGINT, BIGINT);`,
	})
}
