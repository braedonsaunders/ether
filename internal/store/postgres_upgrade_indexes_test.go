package store

import (
	"slices"
	"testing"
)

// Debrid step 12 (Keep's removing-record and queued-entry partial indexes)
// is built after readiness on PostgreSQL; the steps around it are not.
func TestDeferredPostgresIndexesDebridStep12(t *testing.T) {
	step := func(version int, sql string) migration {
		return migration{component: "debrid", version: version, sql: sql, registered: true}
	}
	indexes := deferredPostgresIndexes(step(12, `CREATE INDEX debrid_claims_removing ON debrid_claims(claim_id) WHERE remove_state='removing' AND removed_at=0;
CREATE INDEX debrid_claims_queued ON debrid_claims(account_fp, alt_id, item_kind, item_id) WHERE item_kind='queued' AND item_id='';`))
	if len(indexes) != 2 || indexes[0].name != "debrid_claims_removing" || indexes[1].name != "debrid_claims_queued" {
		t.Fatalf("debrid 12 deferred as %+v, want both indexes", indexes)
	}
	for _, m := range []migration{
		step(11, `CREATE INDEX debrid_claims_account_sent ON debrid_claims(account_fp, sent_at);`),
		step(13, `ALTER TABLE debrid_claims ADD COLUMN remove_lookup_at INTEGER NOT NULL DEFAULT 0;`),
	} {
		if got := deferredPostgresIndexes(m); got != nil {
			t.Errorf("debrid %d deferred as %+v, want built at upgrade", m.version, got)
		}
	}
}

func TestDeferredPostgresCleanupIndex(t *testing.T) {
	for _, tc := range []struct {
		version int
		sql     string
		names   []string
	}{
		{14, `CREATE INDEX debrid_claims_kind ON debrid_claims(provider_kind, account_fp);`, []string{"debrid_claims_kind"}},
		{15, `CREATE INDEX debrid_claimed_hash ON debrid_torrents(info_hash) WHERE claimed_by<>'';
CREATE INDEX debrid_claimed_item ON debrid_torrents(torrent_id) WHERE claimed_by<>'';
CREATE INDEX debrid_claims_open_hash ON debrid_claims(info_hash) WHERE removed_at=0 AND (state IN ('sent','unclear') OR (state='acked' AND outcome='') OR remove_state IN ('due','removing'));
CREATE INDEX debrid_answers_pending_item ON debrid_answers(torrent_id) WHERE file_key='' AND verdict IN ('pending','reconcile','reconcile_wait');
CREATE INDEX debrid_leases_torrent ON debrid_leases(torrent_id);`,
			[]string{"debrid_claimed_hash", "debrid_claimed_item", "debrid_claims_open_hash", "debrid_answers_pending_item", "debrid_leases_torrent"}},
	} {
		var names []string
		for _, index := range deferredPostgresIndexes(migration{component: "debrid", version: tc.version, sql: tc.sql, registered: true}) {
			names = append(names, index.name)
		}
		if !slices.Equal(names, tc.names) {
			t.Errorf("debrid %d deferred as %v, want %v", tc.version, names, tc.names)
		}
	}
}
