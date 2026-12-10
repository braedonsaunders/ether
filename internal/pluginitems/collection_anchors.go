package pluginitems

import (
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("pluginitems", 37, `
CREATE TABLE IF NOT EXISTS plugin_collection_anchors (
    collection_id BIGINT NOT NULL,
    library_id BIGINT NOT NULL,
    scope TEXT NOT NULL,
    ordering TEXT NOT NULL,
    ordinal BIGINT NOT NULL,
    item_ref TEXT NOT NULL,
    sort_title TEXT NOT NULL,
    sort_int BIGINT NOT NULL,
    sort_float DOUBLE PRECISION NOT NULL,
    PRIMARY KEY(collection_id,library_id,scope,ordering,ordinal)
);
CREATE TABLE IF NOT EXISTS plugin_collection_anchor_state (
    collection_id BIGINT PRIMARY KEY,
    valid INTEGER NOT NULL
);
`)
}
