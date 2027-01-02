package keep

// The first tables are those that Keep had before it could be switched on (keep/1 to
// keep/8), as they are now. A table another file is about is described there.

const dropFirstTables = `
DROP TABLE keep_dispatches;
DROP TABLE keep_jobs;
DROP TABLE keep_routes;
DROP TABLE keep_bindings;
DROP TABLE keep_reasons;
DROP TABLE keep_account_reads;
DROP TABLE keep_holds;
DROP TABLE keep_titles;
`

// lockFirstTables takes all of them or none: another server of the household reads them
// meanwhile, some of them in one statement and in no one order, and PostgreSQL would end
// one of the two as a deadlock. It also keeps a row from coming after makeTables looked
// for one. After ten seconds without a free moment it waits in line like anybody.
const lockFirstTables = `DO $$
BEGIN
 FOR i IN 1..200 LOOP
  BEGIN
   LOCK TABLE keep_holds,keep_bindings,keep_titles,keep_routes,keep_reasons,keep_account_reads,keep_jobs,keep_dispatches IN ACCESS EXCLUSIVE MODE NOWAIT;
   RETURN;
  EXCEPTION WHEN lock_not_available THEN
   PERFORM pg_sleep(0.05);
  END;
 END LOOP;
 LOCK TABLE keep_holds,keep_bindings,keep_titles,keep_routes,keep_reasons,keep_account_reads,keep_jobs,keep_dispatches IN ACCESS EXCLUSIVE MODE;
END $$`

// Of keep_titles: look_at is when a show is looked at next and looks how often that was;
// narrowed and order_by are told of in showpass.go. version_of is the first row of a
// title that is kept in a further version (versions.go).
//
// keep_reasons.policy is what a reason of a show wants of it (showwish.go), and empty
// for any other.
//
// Of keep_bindings:
//   - job_need is the warning a title gives the owner (fillNeeds): its job's, as
//     jobOutcome says, or a hand pick's kept-open note. open_failed and what follows is
//     that note; open_started is when the open behind it began, in microseconds of the
//     database's clock (RecordOpen).
//   - story is the episode the row is kept for (Story.id), story_number the number that
//     goes with it (Story.number). While the row's binding revision is in
//     renumbered_revision, renumbered_at says how the row was last seen: above zero it is
//     marked, since then; below zero it was not right at the first look, then, and a
//     second one marks it. renumbered_by is the title in its way, if there is one.
//   - ever_held is 1 once a copy was bound, and stays so while the title is kept: an
//     unbind leaves nothing else that tells a lost copy from one there never was. Whoever
//     asks takes hold_id for a yes as well.
//   - named_hold is the hold that release_name is of. A name of another hold is none.
//
// Of keep_routes:
//   - next_due is when a copy is looked at next, 0 for one the leader has not armed yet.
//     It is NULL for copies left behind by Unkeep.
//   - first_failed_at is when the first of the readings that said that its provider marks
//     a copy failed ended, and failed_open_at since when one that says so leaves open
//     whether another copy has the title's file. failed_at is when it was confirmed. A
//     finished sighting erases them (reads.go).
//   - checked_set, checked_at and check_state are of a kept NZB (checks.go).
//
// keep_account_reads.confirmed_at is when the owner last confirmed an account's losses.
//
// Of keep_jobs: coverage is under which of Keep's own source refusals its last verdict
// was reached, known kinds only, sorted and joined with commas; no hosts or names. due_at
// and park are told of at keep/3, found at Job.Found. rank is 0 when a person wants its
// title, 1 when only lists do (rankSQL): people come first.
//
// keep_dispatches.motion and what follows is what its unfinished item did (stalls.go).
const firstTables = `
CREATE TABLE keep_titles(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 title_key INTEGER NOT NULL,
 scope TEXT NOT NULL DEFAULT 'title' CHECK(scope IN ('title','show')),
 slot TEXT NOT NULL DEFAULT 'auto',
 profile TEXT NOT NULL DEFAULT '',
 monitor TEXT NOT NULL DEFAULT '{}',
 target_providers TEXT NOT NULL DEFAULT '[]',
 revision INTEGER NOT NULL DEFAULT 1,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 look_at BIGINT,
 looks INTEGER NOT NULL DEFAULT 0,
 narrowed TEXT NOT NULL DEFAULT '',
 order_by TEXT NOT NULL DEFAULT '',
 version_of INTEGER REFERENCES keep_titles(id) ON DELETE CASCADE,
 has_version INTEGER NOT NULL DEFAULT 1,
 versions_set INTEGER NOT NULL DEFAULT 0,
 UNIQUE(title_key, scope, slot)
);
CREATE TABLE keep_reasons(
 keep_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 reason TEXT NOT NULL,
 source TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL,
 policy TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(keep_id, reason, source)
);
CREATE TABLE keep_holds(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 release_id TEXT NOT NULL DEFAULT '',
 size INTEGER NOT NULL DEFAULT 0,
 selections TEXT NOT NULL DEFAULT '[]',
 protocol TEXT NOT NULL,
 content_key TEXT NOT NULL,
 vault_key TEXT NOT NULL DEFAULT '',
 name TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL,
 verified_at INTEGER NOT NULL DEFAULT 0,
 UNIQUE(protocol,content_key)
);
CREATE TABLE keep_bindings(
 keep_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 hold_id INTEGER REFERENCES keep_holds(id),
 revision INTEGER NOT NULL DEFAULT 1,
 history_revision INTEGER NOT NULL DEFAULT 1,
 recent_losses TEXT NOT NULL DEFAULT '[]',
 put_backs INTEGER NOT NULL DEFAULT 0,
 file_path TEXT NOT NULL DEFAULT '',
 file_size INTEGER NOT NULL DEFAULT 0,
 bound_by TEXT NOT NULL DEFAULT '',
 bound_at INTEGER NOT NULL DEFAULT 0,
 release_id TEXT NOT NULL DEFAULT '',
 payload_crc BIGINT,
 job_need TEXT NOT NULL DEFAULT '',
 open_failed TEXT NOT NULL DEFAULT '',
 open_failed_revision BIGINT,
 open_failed_at BIGINT,
 open_started BIGINT,
 story TEXT NOT NULL DEFAULT '',
 story_number TEXT NOT NULL DEFAULT '',
 renumbered_revision BIGINT,
 renumbered_at BIGINT,
 renumbered_by BIGINT,
 ever_held INTEGER NOT NULL DEFAULT 0,
 release_name TEXT NOT NULL DEFAULT '',
 named_hold BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(keep_id, title_key)
);
CREATE INDEX keep_bindings_title ON keep_bindings(title_key);
CREATE INDEX keep_bindings_hold ON keep_bindings(hold_id);
CREATE TABLE keep_routes(
 hold_id INTEGER NOT NULL REFERENCES keep_holds(id),
 provider_id TEXT NOT NULL,
 account_fp TEXT NOT NULL,
 selection TEXT NOT NULL DEFAULT '{}',
 item_id TEXT NOT NULL DEFAULT '',
 origin TEXT NOT NULL,
 status TEXT NOT NULL,
 seen_generation INTEGER NOT NULL DEFAULT 0,
 misses INTEGER NOT NULL DEFAULT 0,
 seen_at INTEGER NOT NULL DEFAULT 0,
 updated_at INTEGER NOT NULL,
 claim_id TEXT,
 next_due INTEGER DEFAULT 0,
 first_miss_at INTEGER,
 gone_at INTEGER,
 first_failed_at BIGINT,
 failed_open_at BIGINT,
 failed_at BIGINT,
 checked_set TEXT NOT NULL DEFAULT '',
 checked_at BIGINT NOT NULL DEFAULT 0,
 check_state TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(hold_id, provider_id, account_fp, item_id)
);
CREATE INDEX keep_routes_by_item ON keep_routes(item_id,hold_id) WHERE item_id<>'';
CREATE TABLE keep_account_reads(
 provider_id TEXT NOT NULL,
 account_fp TEXT NOT NULL,
 generation INTEGER NOT NULL DEFAULT 0,
 complete_at INTEGER NOT NULL DEFAULT 0,
 previous_complete_at INTEGER NOT NULL DEFAULT 0,
 attempted_at INTEGER NOT NULL DEFAULT 0,
 items INTEGER NOT NULL DEFAULT 0,
 updated_at INTEGER NOT NULL,
 confirmed_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(provider_id,account_fp)
);
CREATE TABLE keep_jobs(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 keep_id INTEGER NOT NULL,
 title_key INTEGER NOT NULL,
 keep_revision INTEGER NOT NULL,
 binding_revision INTEGER NOT NULL,
 batch TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL,
 status TEXT NOT NULL,
 outcome TEXT NOT NULL DEFAULT '',
 reason TEXT NOT NULL DEFAULT '',
 adds INTEGER NOT NULL DEFAULT 0,
 tried INTEGER NOT NULL DEFAULT 0,
 attempts TEXT NOT NULL DEFAULT '[]',
 retry_at INTEGER NOT NULL DEFAULT 0,
 owner_node TEXT NOT NULL DEFAULT '',
 lease_until INTEGER NOT NULL DEFAULT 0,
 resume_release TEXT NOT NULL DEFAULT '',
 wait_until INTEGER NOT NULL DEFAULT 0,
 waiting_since INTEGER NOT NULL DEFAULT 0,
 revision INTEGER NOT NULL DEFAULT 1,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 coverage TEXT NOT NULL DEFAULT '',
 due_at INTEGER,
 park TEXT NOT NULL DEFAULT '',
 adopting_hash TEXT NOT NULL DEFAULT '',
 wait_account_fp TEXT NOT NULL DEFAULT '',
 flag_at BIGINT,
 selection_stop TEXT NOT NULL DEFAULT '',
 wait_provider_id TEXT NOT NULL DEFAULT '',
 found INTEGER NOT NULL DEFAULT 0,
 rank INTEGER NOT NULL DEFAULT 0,
 FOREIGN KEY(keep_id,title_key) REFERENCES keep_bindings(keep_id,title_key) ON DELETE CASCADE ON UPDATE CASCADE
);
CREATE UNIQUE INDEX keep_jobs_active ON keep_jobs(keep_id,title_key) WHERE status IN ('queued','running','waiting');
CREATE INDEX keep_jobs_due_at ON keep_jobs(due_at,id) WHERE due_at IS NOT NULL;
CREATE INDEX keep_jobs_lease ON keep_jobs(lease_until,id) WHERE status='running';
CREATE INDEX keep_jobs_owner ON keep_jobs(owner_node,id) WHERE status='running';
CREATE INDEX keep_jobs_parked ON keep_jobs(keep_id,title_key) WHERE park='permanent';
CREATE INDEX keep_jobs_adopting ON keep_jobs(adopting_hash) WHERE status='running' AND adopting_hash<>'';
CREATE TABLE keep_dispatches(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 dispatch_id TEXT NOT NULL UNIQUE,
 provider_id TEXT NOT NULL,
 provider_kind TEXT NOT NULL,
 account_fp TEXT NOT NULL,
 credential_fp TEXT NOT NULL,
 content_key TEXT NOT NULL,
 selection TEXT NOT NULL DEFAULT '',
 release_id TEXT NOT NULL DEFAULT '',
 release_name TEXT NOT NULL DEFAULT '',
 release_size INTEGER NOT NULL DEFAULT 0,
 private INTEGER NOT NULL DEFAULT 0,
 target TEXT NOT NULL DEFAULT '',
 purpose TEXT NOT NULL,
 cached_only INTEGER NOT NULL DEFAULT 0,
 backup INTEGER NOT NULL DEFAULT 0,
 job_id INTEGER NOT NULL,
 keep_id INTEGER NOT NULL,
 title_key INTEGER NOT NULL,
 claim_id TEXT NOT NULL,
 install_id TEXT NOT NULL,
 node TEXT NOT NULL,
 epoch INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL,
 charged INTEGER NOT NULL DEFAULT 0,
 item_kind TEXT NOT NULL DEFAULT '',
 item_id TEXT NOT NULL DEFAULT '',
 queue_id TEXT NOT NULL DEFAULT '',
 selected TEXT NOT NULL DEFAULT '[]',
 select_count INTEGER NOT NULL DEFAULT 0,
 authorized_at INTEGER NOT NULL,
 read_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 motion TEXT,
 motion_progress BIGINT,
 motion_since BIGINT,
 motion_readings INTEGER,
 motion_read_at BIGINT,
 UNIQUE(content_key,account_fp)
);
CREATE INDEX keep_dispatches_job ON keep_dispatches(job_id);
CREATE INDEX keep_dispatches_item ON keep_dispatches(item_id) WHERE item_id<>'';
CREATE INDEX keep_dispatches_queue ON keep_dispatches(queue_id) WHERE queue_id<>'';
CREATE INDEX keep_dispatches_read ON keep_dispatches(read_at,id);
CREATE INDEX keep_dispatches_keep ON keep_dispatches(keep_id,id);
`

// growFirstTables adds to the first tables what firstTables has more than they had.
const growFirstTables = `
ALTER TABLE keep_titles ADD COLUMN look_at BIGINT;
ALTER TABLE keep_titles ADD COLUMN looks INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_titles ADD COLUMN narrowed TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_titles ADD COLUMN order_by TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_titles ADD COLUMN version_of INTEGER REFERENCES keep_titles(id) ON DELETE CASCADE;
ALTER TABLE keep_titles ADD COLUMN has_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE keep_titles ADD COLUMN versions_set INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_reasons ADD COLUMN policy TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN release_id TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN payload_crc BIGINT;
ALTER TABLE keep_bindings ADD COLUMN job_need TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN open_failed TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN open_failed_revision BIGINT;
ALTER TABLE keep_bindings ADD COLUMN open_failed_at BIGINT;
ALTER TABLE keep_bindings ADD COLUMN open_started BIGINT;
ALTER TABLE keep_bindings ADD COLUMN story TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN story_number TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN renumbered_revision BIGINT;
ALTER TABLE keep_bindings ADD COLUMN renumbered_at BIGINT;
ALTER TABLE keep_bindings ADD COLUMN renumbered_by BIGINT;
ALTER TABLE keep_bindings ADD COLUMN ever_held INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_bindings ADD COLUMN release_name TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN named_hold BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_routes ADD COLUMN next_due INTEGER DEFAULT 0;
ALTER TABLE keep_routes ADD COLUMN first_miss_at INTEGER;
ALTER TABLE keep_routes ADD COLUMN gone_at INTEGER;
ALTER TABLE keep_routes ADD COLUMN first_failed_at BIGINT;
ALTER TABLE keep_routes ADD COLUMN failed_open_at BIGINT;
ALTER TABLE keep_routes ADD COLUMN failed_at BIGINT;
ALTER TABLE keep_routes ADD COLUMN checked_set TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_routes ADD COLUMN checked_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_routes ADD COLUMN check_state TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_account_reads ADD COLUMN confirmed_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_jobs ADD COLUMN wait_account_fp TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_jobs ADD COLUMN flag_at BIGINT;
ALTER TABLE keep_jobs ADD COLUMN selection_stop TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_jobs ADD COLUMN wait_provider_id TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_jobs ADD COLUMN found INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_jobs ADD COLUMN rank INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_dispatches ADD COLUMN motion TEXT;
ALTER TABLE keep_dispatches ADD COLUMN motion_progress BIGINT;
ALTER TABLE keep_dispatches ADD COLUMN motion_since BIGINT;
ALTER TABLE keep_dispatches ADD COLUMN motion_readings INTEGER;
ALTER TABLE keep_dispatches ADD COLUMN motion_read_at BIGINT;
`

// dropFirstIndexes are those the first tables have no more: whoever looks for an
// account's copies reads keep_routes_account, and one copy is found by the primary key;
// keep_jobs_keep is the beginning of keep_jobs_latest, and nothing looks for a batch.
const dropFirstIndexes = `
DROP INDEX keep_routes_item;
DROP INDEX keep_jobs_keep;
DROP INDEX keep_jobs_batch;
`

// firstIndexes are the indexes of the first tables that came later.
//
// keep_jobs_latest finds a title's newest job, for one with no active one
// (latestJobsSQL). keep_reasons_show and keep_reasons_listed are a show's episodes, and
// what is listed in keep order. keep_bindings_story finds an episode that is still kept
// under its former number: it is written with a new keep and when a row gets another
// episode, not when a row moves or a copy is bound. The routes of the accounts and those
// of NZBs have an index each, so that neither goes through the other's dates.
const firstIndexes = `
CREATE INDEX keep_titles_look ON keep_titles(look_at,id) WHERE look_at IS NOT NULL;
CREATE INDEX keep_titles_version ON keep_titles(version_of) WHERE version_of IS NOT NULL;
CREATE INDEX keep_reasons_show ON keep_reasons(source,keep_id) WHERE reason='monitor';
CREATE INDEX keep_reasons_listed ON keep_reasons(keep_id) WHERE reason<>'monitor';
CREATE INDEX keep_bindings_attention ON keep_bindings(keep_id,title_key) WHERE job_need<>'';
CREATE INDEX keep_bindings_story ON keep_bindings(story) WHERE story<>'';
CREATE INDEX keep_routes_account ON keep_routes(account_fp,provider_id,hold_id,item_id) WHERE next_due IS NOT NULL;
CREATE INDEX keep_routes_read ON keep_routes(next_due,provider_id,account_fp,hold_id) WHERE next_due IS NOT NULL AND provider_id<>' usenet';
CREATE INDEX keep_routes_nzb_due ON keep_routes(next_due,hold_id,item_id) WHERE next_due IS NOT NULL AND provider_id=' usenet';
CREATE INDEX keep_routes_nzb_set ON keep_routes(checked_set,checked_at,hold_id,item_id) WHERE next_due IS NOT NULL AND provider_id=' usenet';
CREATE INDEX keep_jobs_flag ON keep_jobs(flag_at,id) WHERE flag_at IS NOT NULL AND status='waiting' AND outcome='waiting';
CREATE INDEX keep_jobs_wait_account ON keep_jobs(wait_provider_id,wait_account_fp) WHERE wait_account_fp<>'' AND status='waiting';
CREATE INDEX keep_jobs_latest ON keep_jobs(keep_id,title_key,id DESC);
CREATE INDEX keep_jobs_rank ON keep_jobs(rank,due_at,id) WHERE due_at IS NOT NULL;
CREATE INDEX keep_jobs_failed_pick ON keep_jobs(keep_id,title_key,id) WHERE status='failed' AND reason='picked';
`

// laterIndexes are of tables that other files are about: the episodes of kept shows by
// their own dates (calendar.go), of which one without a date is on no day, and what lets
// a clean-up ask about one torrent (cleanup.go).
const laterIndexes = `
CREATE INDEX keep_members_airs ON keep_members(airs_at,show_id) WHERE dated=1;
CREATE INDEX keep_replaced_content ON keep_replaced(content_key) WHERE protocol='torrent';
`

// keep_copy_turns says when a listed copy was last asked for the files bound to its
// torrent, and since when its answers leave something open: 0 when the last one did not,
// below it when the time counts no more (reads.go).
const accountTables = `
CREATE TABLE keep_identities(
 provider_id TEXT PRIMARY KEY,
 credential_fp TEXT NOT NULL,
 account_fp TEXT NOT NULL
);
CREATE TABLE keep_account_freezes(
 account_fp TEXT PRIMARY KEY,
 frozen_at INTEGER NOT NULL,
 again_at BIGINT
);
CREATE TABLE keep_copy_turns(
 account_fp TEXT NOT NULL,
 item_id TEXT NOT NULL,
 asked_at BIGINT NOT NULL,
 open_at BIGINT NOT NULL,
 PRIMARY KEY(account_fp,item_id)
);
`

// keep_candidates is a title's last candidate review (candidates.go): one row per
// binding, replaced by each review and removed with the binding. candidates holds the
// display rows, choices the tokens and the exact releases they name.
const candidateTables = `
CREATE TABLE keep_candidates(
 keep_id INTEGER NOT NULL,
 title_key INTEGER NOT NULL,
 keep_revision INTEGER NOT NULL,
 binding_revision INTEGER NOT NULL,
 profile TEXT NOT NULL,
 checked_at INTEGER NOT NULL,
 candidates TEXT NOT NULL,
 choices TEXT NOT NULL DEFAULT '[]',
 PRIMARY KEY(keep_id, title_key),
 FOREIGN KEY(keep_id,title_key) REFERENCES keep_bindings(keep_id,title_key) ON DELETE CASCADE ON UPDATE CASCADE
);
`

// keep_grabs is Keep's memory of the NZB downloads it sent (grabs.go): one row per
// identity the release has at the indexer, release_id being its hash, and rows of one
// download sharing grab_id. Rows stay for good, so nothing is downloaded twice.
const grabTables = `
CREATE TABLE keep_grabs(
 indexer_id TEXT NOT NULL,
 release_id TEXT NOT NULL,
 grab_id TEXT NOT NULL,
 outcome TEXT NOT NULL DEFAULT '',
 content_key TEXT NOT NULL DEFAULT '',
 sent_at INTEGER NOT NULL,
 settled_at INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(indexer_id,release_id)
);
CREATE INDEX keep_grabs_download ON keep_grabs(grab_id);
`

// The last season search of a show's season (seasons.go), one row for the season with
// each release once, and one row for each kept episode with what it makes of them.
// started_at is written before the first request goes out. An episode's row goes with its
// binding.
//
// Of a season: person_listed_at is when a person's search made the season's lists, 0 when
// they are another's; automatic says that its last search was one in the background, and
// auto_started_at is when the last of those began.
//
// Of an episode in one version (SeasonWait): searches is how many searches that a source
// answered ranked it, a person's too, and searched_at when the last ended; tries is how
// many in the background ended for it since without such an answer, and tried_at when the
// last did. unasked_until is until when it is not searched for because none of the sources
// of its profile could be asked by the last search with that, -1 for until there is one.
// The versions of an episode can have different sources.
const seasonSearchTables = `
CREATE TABLE keep_season_searches(
 show_key INTEGER NOT NULL,
 season INTEGER NOT NULL,
 search_id TEXT NOT NULL,
 started_at INTEGER NOT NULL,
 state TEXT NOT NULL,
 listed_at INTEGER NOT NULL DEFAULT 0,
 releases TEXT NOT NULL DEFAULT '',
 person_listed_at BIGINT NOT NULL DEFAULT 0,
 auto_started_at BIGINT NOT NULL DEFAULT 0,
 automatic INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(show_key, season)
);
CREATE INDEX keep_season_searches_auto ON keep_season_searches(auto_started_at) WHERE auto_started_at>0;
CREATE TABLE keep_season_candidates(
 keep_id INTEGER NOT NULL,
 title_key INTEGER NOT NULL,
 show_key INTEGER NOT NULL,
 season INTEGER NOT NULL,
 keep_revision INTEGER NOT NULL,
 binding_revision INTEGER NOT NULL,
 profile TEXT NOT NULL,
 ranked TEXT NOT NULL DEFAULT '',
 choices TEXT NOT NULL DEFAULT '[]',
 searches INTEGER NOT NULL DEFAULT 0,
 searched_at BIGINT NOT NULL DEFAULT 0,
 tries INTEGER NOT NULL DEFAULT 0,
 tried_at BIGINT NOT NULL DEFAULT 0,
 unasked_until BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(keep_id, title_key),
 FOREIGN KEY(keep_id,title_key) REFERENCES keep_bindings(keep_id,title_key) ON DELETE CASCADE ON UPDATE CASCADE
);
CREATE INDEX keep_season_candidates_season ON keep_season_candidates(show_key, season);
`
