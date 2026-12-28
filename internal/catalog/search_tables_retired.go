package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// The betas of 0.4.2 kept what a search asks in tables of the database. Every
// changed title moved its entries in them, and they were a fifth of the database.
// The file of names (search_file.go) takes their place. No other release had
// them, so a server that comes from 0.4.1 never builds them.
//
// Their triggers and the records of the steps that built them go before anything
// else, the tables, some gigabytes, afterwards behind the server (store.Retired).
var retiredSearchTables = []string{
	"catalog_search_lexemes", "catalog_search_pending", "catalog_search_lexicon_progress", "catalog_search_franchise_members", "catalog_search_frequency_delta", "catalog_search_frequency_fold",
	"catalog_search_spellings", "catalog_search_frequency", "catalog_search_postings",
	// Of a filling that was not finished.
	"catalog_search_fill_changed", "catalog_search_spellings_fill", "catalog_search_frequency_fill", "catalog_search_entries_fill", "catalog_search_postings_fill",
	"catalog_search_spellings_old", "catalog_search_frequency_old", "catalog_search_postings_old", "catalog_search_postings_next",
}

// Name and table. The triggers on the search tables go with them.
var postgresRetiredSearchTriggers = [][2]string{
	{"catalog_search_alias", "catalog_identity_alias"},
	{"catalog_search_franchise_member", "catalog_titles"},
	{"catalog_search_posting_title_impact", "catalog_titles"},
	{"catalog_stored_lexicon_title", "catalog_titles"},
	{"catalog_stored_lexicon_alternate", "catalog_alt_titles"},
	{"catalog_stored_lexicon_franchise", "catalog_franchises"},
}

var postgresRetiredSearchFunctions = []string{
	"ether_sync_search_alias()", "ether_sync_search_franchise_member()", "ether_refresh_search_impact()",
	"ether_sync_stored_title_lexemes()", "ether_sync_stored_alternate_lexeme()", "ether_sync_stored_franchise_lexeme()",
	"ether_sync_stored_posting_frequency_insert()", "ether_sync_stored_posting_frequency_delete()", "ether_sync_stored_posting_frequency_update()",
	"ether_queue_stored_posting_frequency()", "ether_lexeme_terms(TEXT,BOOLEAN)", "ether_lexeme_words(TEXT)",
	"ether_search_rank(DOUBLE PRECISION,BIGINT)", "ether_search_band(DOUBLE PRECISION,BIGINT)", "ether_search_impact(DOUBLE PRECISION,BIGINT)",
}

func init() {
	var postgres strings.Builder
	for _, trigger := range postgresRetiredSearchTriggers {
		postgres.WriteString("DROP TRIGGER IF EXISTS " + trigger[0] + " ON " + trigger[1] + ";\n")
	}
	for _, function := range postgresRetiredSearchFunctions {
		postgres.WriteString("DROP FUNCTION IF EXISTS " + function + " CASCADE;\n") // with the triggers of the search tables
	}
	store.RegisterRetired(store.Retired{
		Tables: retiredSearchTables,
		Steps:  []string{"catalog_stored_search_lexicon", "catalog_search_rank", "catalog_search_rank_order", "catalog_search_writer_fold"},
		// The triggers queue every changed title, and nobody works the queue off any
		// more. A beta that comes back must not take what they kept for up to date.
		AtOnce:   true,
		Postgres: postgres.String(),
	})
	for _, table := range retiredSearchTables {
		// A dump of a beta may still carry them.
		store.RegisterLocalTable(table)
	}
}
