package notify

import (
	_ "github.com/braedonsaunders/ether/internal/auth"     // Registers membership transition events.
	_ "github.com/braedonsaunders/ether/internal/identity" // Registers grant transition events.
	"github.com/braedonsaunders/ether/internal/store"
)

// The subscribers run in the transition transaction, including changes made
// by another cluster node. Only a loss of Plex sharing can suspend a device without removing it.
func init() {
	store.RegisterAfter("viewer_push", "auth", "identity_grants", "viewer_alerts")
	store.Register("viewer_push", 2, `
CREATE TRIGGER viewer_push_on_deactivation AFTER INSERT ON identity_viewer_deactivations BEGIN
 DELETE FROM viewer_push_subscriptions WHERE viewer_id=NEW.viewer_id;
END;
CREATE TRIGGER viewer_push_on_grant_revocation AFTER INSERT ON identity_grant_revocations BEGIN
 DELETE FROM viewer_push_subscriptions WHERE viewer_id=NEW.viewer_id AND grant_hash=NEW.grant_hash;
END;`)
	store.RegisterDialect("viewer_push", 2, store.Postgres, `
CREATE FUNCTION viewer_push_purge_deactivated() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN DELETE FROM viewer_push_subscriptions WHERE viewer_id=NEW.viewer_id; RETURN NEW; END;
$$;
CREATE TRIGGER viewer_push_on_deactivation AFTER INSERT ON identity_viewer_deactivations FOR EACH ROW EXECUTE FUNCTION viewer_push_purge_deactivated();
CREATE FUNCTION viewer_push_purge_revoked_grant() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN DELETE FROM viewer_push_subscriptions WHERE viewer_id=NEW.viewer_id AND grant_hash=NEW.grant_hash; RETURN NEW; END;
$$;
CREATE TRIGGER viewer_push_on_grant_revocation AFTER INSERT ON identity_grant_revocations FOR EACH ROW EXECUTE FUNCTION viewer_push_purge_revoked_grant();`)

	// Keep a device when Plex stops reporting its viewer. An explicit grant
	// revocation still removes the matching endpoint while it is parked.
	store.Register("viewer_push", 4, `
 DROP TRIGGER viewer_push_on_deactivation;
 CREATE TRIGGER viewer_push_on_deactivation AFTER INSERT ON identity_viewer_deactivations
 WHEN NOT EXISTS (SELECT 1 FROM auth_users WHERE id=NEW.viewer_id AND plex_id IS NOT NULL AND owner_enabled=1 AND plex_shared=0)
 BEGIN DELETE FROM viewer_push_subscriptions WHERE viewer_id=NEW.viewer_id; END;`)
	store.RegisterDialect("viewer_push", 4, store.Postgres, `
 CREATE OR REPLACE FUNCTION viewer_push_purge_deactivated() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
 DELETE FROM viewer_push_subscriptions WHERE viewer_id=NEW.viewer_id
 AND NOT EXISTS (SELECT 1 FROM auth_users WHERE id=NEW.viewer_id AND plex_id IS NOT NULL AND owner_enabled=1 AND plex_shared=0);
 RETURN NEW; END;
 $$;`)
}
