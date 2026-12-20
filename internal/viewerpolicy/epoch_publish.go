package viewerpolicy

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// PostgreSQL v12 publishes a policy advance at commit instead of taking the
// epoch row lock inside the writer's transaction. Every policy trigger already
// funnels into viewer_policy_advance(), which is armed at most once per
// transaction; it now records the transaction id in viewer_policy_pending
// (no lock on the hot epoch row). A deferred constraint trigger on that row
// updates viewer_policy_epoch during commit, so the exclusive row lock is
// held only for the commit phase rather than for the writer's whole
// transaction. A concurrent fenced reader takes FOR SHARE on the epoch row;
// the deferred publish waits for those short fences to release, so a page
// built under epoch N cannot commit after a policy change publishes N+1.
// A rollback drops the pending row with the transaction and publishes nothing.
const pgPublishEpoch = `
CREATE TABLE IF NOT EXISTS viewer_policy_pending (xid xid8 PRIMARY KEY);
CREATE OR REPLACE FUNCTION viewer_policy_publish() RETURNS trigger LANGUAGE plpgsql AS $f$ BEGIN
 UPDATE viewer_policy_epoch SET generation=generation+1 WHERE id=1;
 DELETE FROM viewer_policy_pending WHERE xid=NEW.xid;
 RETURN NULL;
END $f$;
DROP TRIGGER IF EXISTS viewer_policy_publish ON viewer_policy_pending;
CREATE CONSTRAINT TRIGGER viewer_policy_publish AFTER INSERT ON viewer_policy_pending DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION viewer_policy_publish();
CREATE OR REPLACE FUNCTION viewer_policy_advance() RETURNS void LANGUAGE plpgsql AS $f$ BEGIN
 IF current_setting('ether.viewer_policy_advanced', true) IS DISTINCT FROM 'on' THEN
  INSERT INTO viewer_policy_pending(xid) VALUES (pg_current_xact_id()) ON CONFLICT (xid) DO NOTHING;
  PERFORM set_config('ether.viewer_policy_advanced', 'on', true);
 END IF;
END $f$;
`

func init() {
	store.Register("viewer_policy", 12, "SELECT 1;")
	store.RegisterSQLiteApply("viewer_policy", 12, func(context.Context, *sql.Tx) error { return nil })
	store.RegisterDialect("viewer_policy", 12, store.Postgres, pgPublishEpoch)
}
