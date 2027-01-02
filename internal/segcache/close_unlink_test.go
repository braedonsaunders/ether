package segcache

import (
	"errors"
	"os"
	"testing"
)

func TestMaintenancePieceAfterClose(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	c.SetFilePool(&fixedFilePool{})
	mustPut(t, c, "film", 0, []byte("piece"))
	c.mu.Lock()
	e := c.rels["film"].segs[0]
	c.dropLocked(e)
	c.mu.Unlock()
	c.SetFilePool(nil)
	c.Close()
	if err := c.deleteFiles([]*entry{e}, false); !errors.Is(err, ErrClosed) {
		t.Errorf("delete after Close: %v", err)
	}
	if _, err := os.Stat(segPath(c, "film", 0)); err != nil {
		t.Error(err)
	}
}
