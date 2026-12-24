package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A kept title's copy can be replaced by a better one. keep_bindings
// says by which name its copy was chosen: that of the hold is the last one that any
// title or list called the content. keep_replaced has the copies that a title let go
// for a better one. It goes back to none of them by itself, whatever the settings
// are by then; a repair and a person may.
const upgradeStep = 52

// UpgradeStep is the version of Keep's schema a server has to know before a copy is
// replaced by a better one.
const UpgradeStep = upgradeStep

func init() {
	// named_hold is the hold that release_name is of: a server from before this step
	// changes the choice and leaves both. A name of another hold is none.
	store.Register("keep", upgradeStep, `
ALTER TABLE keep_bindings ADD COLUMN release_name TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN named_hold BIGINT NOT NULL DEFAULT 0;
CREATE TABLE keep_replaced(
 keep_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 protocol TEXT NOT NULL,
 content_key TEXT NOT NULL,
 name TEXT NOT NULL DEFAULT '',
 why TEXT NOT NULL,
 at BIGINT NOT NULL,
 PRIMARY KEY(keep_id,protocol,content_key)
);`)
}

// BoundCopy is the copy a title is bound to.
type BoundCopy struct {
	Hold     Hold
	Name     string // the name it was chosen by
	File     string
	FileSize int64
	BoundBy  BoundBy
	Revision int64 // of the binding
}

// Copy is it as a comparison sees it.
func (c BoundCopy) Copy() core.KeepCopy {
	return core.KeepCopy{Name: c.Name, File: c.File, Size: c.FileSize}
}

// BoundCopy reads the copy a title is bound to, whether it is still there or not;
// ErrNotFound for a title without one.
func (s *Store) BoundCopy(ctx context.Context, keepID int64, title core.RatingKey) (c BoundCopy, err error) {
	named := `''`
	if ok, err := s.applied(ctx, "keep", upgradeStep); err != nil {
		return c, err
	} else if ok {
		named = `CASE WHEN b.named_hold=b.hold_id THEN b.release_name ELSE '' END`
	}
	err = s.db.QueryRowContext(ctx, `SELECT `+named+`,b.file_path,b.file_size,b.bound_by,b.revision,b.hold_id FROM keep_bindings b WHERE b.keep_id=? AND b.title_key=? AND b.hold_id IS NOT NULL`, keepID, int64(title)).
		Scan(&c.Name, &c.File, &c.FileSize, &c.BoundBy, &c.Revision, &c.Hold.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return BoundCopy{}, ErrNotFound
	}
	if err == nil {
		c.Hold, err = s.Hold(ctx, c.Hold.ID)
	}
	c.Name = cmp.Or(c.Name, c.Hold.Name)
	return c, err
}
