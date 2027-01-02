package clusterplayback

import (
	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
	"github.com/braedonsaunders/ether/internal/store"
)

type PlayStore = playstate.PlayStore
type PlayRecord = playstate.PlayRecord

func init() {
	store.RegisterViewerTable("clusterplayback", "clusterplayback_plays", "viewer", store.ViewerMergeDrop)
	store.Register("clusterplayback", 12, `
CREATE TABLE clusterplayback_plays (
 kind TEXT NOT NULL, session TEXT NOT NULL, alias TEXT NOT NULL,
 viewer BIGINT NOT NULL, device TEXT NOT NULL,
 node TEXT NOT NULL, boot TEXT NOT NULL, epoch BIGINT NOT NULL, version BIGINT NOT NULL,
 deadline BIGINT NOT NULL, expires BIGINT NOT NULL, binding TEXT NOT NULL,
 stopped INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(kind,session));
CREATE INDEX clusterplayback_plays_by_alias ON clusterplayback_plays(kind,alias);
CREATE INDEX clusterplayback_plays_by_device ON clusterplayback_plays(kind,viewer,device);
CREATE INDEX clusterplayback_plays_owner ON clusterplayback_plays(node,boot);
CREATE INDEX clusterplayback_plays_expiry ON clusterplayback_plays(expires);
`)
}
