package sessions

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestStreamCheckNeedsADatabaseThatAnswers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		away, refused time.Duration // from the start; refused < 0: always
		want          error
	}{
		{name: "allowed"},
		{name: "refused", refused: -1, want: core.ErrUnauthorized},
		{name: "away for a minute", away: time.Minute, refused: time.Minute},
		{name: "away, back before anybody asks", refused: time.Nanosecond},
		{name: "refused after the database was away", away: time.Minute, refused: -1, want: core.ErrUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, asked := time.Now(), 0
				within := func(d time.Duration) bool { return time.Since(start) < d }
				err := answered(t.Context(), func(context.Context) bool { return within(tc.away) }, func(context.Context) error {
					if asked++; tc.refused < 0 || within(tc.refused) {
						time.Sleep(time.Nanosecond)
						return core.ErrUnauthorized
					}
					return nil
				})
				if err != tc.want {
					t.Errorf("answered %v after %d checks, want %v", err, asked, tc.want)
				}
			})
		})
	}
}
