package newznab

import (
	"strconv"
	"testing"
	"time"
)

func TestRateHeaderResetUnits(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	at := now.Add(time.Minute)
	for _, raw := range []string{"60", strconv.FormatInt(at.Unix(), 10), strconv.FormatInt(at.UnixMilli(), 10)} {
		if got := rateHeaderReset(raw, now); got != time.Minute {
			t.Errorf("rateHeaderReset(%q) = %v, want %v", raw, got, time.Minute)
		}
	}
}
