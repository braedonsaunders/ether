package schema

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	store.RegisterAfter("identity_links", "auth")
	store.Register("identity_links", 1, `
CREATE TABLE identity_links (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 viewer_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
 provider TEXT NOT NULL,
 subject TEXT NOT NULL,
 display TEXT NOT NULL DEFAULT '',
 verified_at INTEGER NOT NULL DEFAULT 0,
 password_hash TEXT NOT NULL DEFAULT '',
 UNIQUE(provider, subject)
);
CREATE INDEX identity_links_viewer ON identity_links(viewer_id);
`)
	// oidc_auto marks a single sign-on link Ether made by itself (matched by
	// a verified e-mail or created with a new viewer). Such a link signs in
	// to the viewer portal but never to the console, which needs a link the
	// person made while signed in.
	store.Register("identity_links", 2, `ALTER TABLE identity_links ADD COLUMN oidc_auto INTEGER NOT NULL DEFAULT 0;`)
}
