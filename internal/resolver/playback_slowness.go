package resolver

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	store.Register("resolver", 24, `
CREATE TABLE resolver_slow_playback (
  rating_key BIGINT NOT NULL,
  release_id TEXT NOT NULL,
  source_path TEXT NOT NULL,
  expires_at BIGINT NOT NULL,
  PRIMARY KEY (rating_key, release_id, source_path)
);
CREATE INDEX resolver_slow_playback_expires ON resolver_slow_playback(expires_at);`)
}
