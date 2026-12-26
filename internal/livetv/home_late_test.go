package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Home waits for the live rows while the database is only busy or gone for a moment, not
// when the channels can't be read.
func TestLiveRowsAreLateWhileTheDatabaseIsBusy(t *testing.T) {
	left, leave := context.WithCancel(t.Context())
	leave()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		late bool
	}{
		{"time over", t.Context(), fmt.Errorf("read channels: %w", context.DeadlineExceeded), true},
		{"locked", t.Context(), errors.New("database is locked (5) (SQLITE_BUSY)"), true},
		{"unreadable", t.Context(), fmt.Errorf("read channels: %w", json.Unmarshal([]byte(`{"number":7}`), &struct{ Number string }{})), false},
		{"nobody there", left, context.DeadlineExceeded, false},
		{"nothing", t.Context(), nil, false},
	} {
		if err := homeReadError(tc.ctx, tc.err); errors.Is(err, core.ErrPreparing) != tc.late || !errors.Is(err, tc.err) {
			t.Errorf("%s: %v, late %t", tc.name, err, !tc.late)
		}
	}

	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s := testService(t, Options{DB: db})
	db.Close()
	u, now := &core.User{ID: 7, IsOwner: true}, time.Now()
	for name, read := range map[string]func(context.Context) error{
		"rows": func(ctx context.Context) error {
			_, err := s.HomeLiveRows(ctx, u, now, now.Add(time.Hour), 12)
			return err
		},
		"sample": func(ctx context.Context) error { _, _, err := s.OnNowSample(ctx, u, now, 12); return err },
	} {
		waits := false // said by the reader itself, or by its caller for this error
		err := read(core.WithHomeWorkPending(core.WithLiveApp(t.Context(), "plex"), func() { waits = true }))
		if !waits && !errors.Is(err, core.ErrPreparing) {
			t.Errorf("%s of a closed database: %v", name, err)
		}
	}
}
