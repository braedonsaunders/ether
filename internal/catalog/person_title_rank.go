package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// Betas of 0.4.2 kept a copy of every credit with its title's popularity
// (catalog_person_title_rank), 135 MB for 55,000 films and 53,000 series, and wrote all
// of a title's rows when its popularity changed. person_top.go reads the credits
// themselves. The steps that made the copy keep their numbers and make nothing.
const personTitleRankRetired = "catalog_person_title_rank_retired"

func init() {
	store.Register("catalog", 105, "")
	// The betas filled the copy with it after they listened.
	const backfill = "catalog_person_title_rank_backfill"
	store.RegisterRetiredComponent(backfill, personTitleRankRetired)
	const pgPersonRank = "catalog_person_title_rank_pg"
	store.RegisterAfter(pgPersonRank, "catalog")
	store.Register(pgPersonRank, 1, "")
	store.RegisterAfter("catalog_person_credit_order", "catalog", pgPersonRank)
	store.Register("catalog_person_credit_order", 1, "")
	store.RegisterRetiredTable("catalog_person_title_rank")
	store.RegisterRetiredTable("catalog_person_title_rank_progress")

	store.RegisterAfter(personTitleRankRetired, "catalog", pgPersonRank, "catalog_person_credit_order", "catalog_search_source_keys")
	store.Register(personTitleRankRetired, 1, "")
	store.RegisterSQLiteApply(personTitleRankRetired, 1, retirePersonTitleRankSQLite)
	// An older beta that opens this database finds the copy still to be filled, and
	// reads the credits and the titles until then.
	store.RegisterDialect(personTitleRankRetired, 1, store.Postgres, `
DROP TRIGGER IF EXISTS catalog_person_title_rank_title ON catalog_titles;
DROP TRIGGER IF EXISTS catalog_person_title_rank_credit ON catalog_credits;
DROP VIEW IF EXISTS catalog_search_credits;
DROP FUNCTION IF EXISTS catalog_person_title_rank_title();
DROP FUNCTION IF EXISTS catalog_person_title_rank_credit();
DROP FUNCTION IF EXISTS catalog_project_person_credit(BIGINT, BIGINT);
DROP TABLE IF EXISTS catalog_person_title_rank;
DROP TABLE IF EXISTS catalog_person_title_rank_progress;`)
}

// retirePersonTitleRankSQLite ends the copy at once: nothing writes it any more, and it
// has the name of a table that online work drops, an index and a table per turn
// (store.resumeSwaps).
func retirePersonTitleRankSQLite(ctx context.Context, tx *sql.Tx) error {
	for _, name := range []string{"credit_insert", "credit_delete", "credit_update", "title_insert", "title_delete", "title_update"} {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS catalog_person_title_rank_`+name); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP VIEW IF EXISTS catalog_search_credits`); err != nil {
		return err
	}
	retired, err := store.RetireSQLiteTable(ctx, tx, "catalog_person_title_rank")
	if err != nil || !retired {
		return err
	}
	// An older beta that opens this database reads the credits and the titles as long
	// as its copy is still to be filled.
	if err := store.ForgetMigration(ctx, tx, "catalog_person_title_rank_backfill", 1); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, store.BackfillPending("catalog_person_title_rank_backfill"))
	return err
}
