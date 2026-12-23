package keep

import "github.com/braedonsaunders/ether/internal/store"

// A list (a watchlist, a collection from outside) that is switched on keeps
// what is on it: it is one more reason of ordinary keeps. keep_lists has the
// lists, keep_list_titles what each one has and what became of it (ListState).
const (
	listStep     = 50
	listRankStep = 51
)

func init() {
	// A list's row stays when it is switched off (enabled): what was stopped by
	// hand and what is still held are told by its titles. source is who can read
	// it, in the reader's own words; by_id who switched it on; policy how much of
	// a show it keeps; most how many of its first titles count, 0 for all.
	// complete_at is when it was last read whole and had how many titles it had
	// then, both 0 before the first time. revision moves when a person or a
	// reading changes it.
	//
	// Of a title: place is where it was on the list while it waited; fresh that it was not
	// there when the list was last read whole; after_at until when it is put off.
	//
	// A job's rank is 0 when a person wants its title, 1 when only lists do
	// (rankSQL): people come first. Its index has a step of its own, so that it is
	// built while the server runs.
	store.Register("keep", listStep, `
CREATE TABLE keep_lists(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 source TEXT NOT NULL UNIQUE,
 enabled INTEGER NOT NULL DEFAULT 1,
 by_id INTEGER NOT NULL DEFAULT 0,
 policy TEXT NOT NULL,
 most INTEGER NOT NULL DEFAULT 0,
 complete_at BIGINT NOT NULL DEFAULT 0,
 had INTEGER NOT NULL DEFAULT 0,
 look_at BIGINT,
 revision INTEGER NOT NULL DEFAULT 1,
 created_at BIGINT NOT NULL
);
CREATE TABLE keep_list_titles(
 list_id INTEGER NOT NULL REFERENCES keep_lists(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 place INTEGER NOT NULL,
 state TEXT NOT NULL,
 fresh INTEGER NOT NULL DEFAULT 1,
 after_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(list_id,title_key)
);
CREATE INDEX keep_list_titles_key ON keep_list_titles(title_key);
CREATE INDEX keep_list_titles_state ON keep_list_titles(list_id,state,title_key);
CREATE INDEX keep_list_titles_waiting ON keep_list_titles(place,list_id) WHERE state='waiting';
CREATE INDEX keep_list_titles_leaving ON keep_list_titles(list_id,title_key) WHERE state='leaving';
CREATE INDEX keep_list_titles_after ON keep_list_titles(after_at) WHERE after_at>0;
ALTER TABLE keep_jobs ADD COLUMN rank INTEGER NOT NULL DEFAULT 0;
`+historyListColumns)
	store.Register("keep", listRankStep, `
CREATE INDEX keep_jobs_rank ON keep_jobs(rank,due_at,id) WHERE due_at IS NOT NULL;
`)
}
