package dvr

import (
	"testing"
	"time"
)

func TestReminderChoice(t *testing.T) {
	now := time.Unix(0, 0)
	original := Programme{ID: "old", ChannelID: "c", Start: now.Add(time.Hour), Title: "Game"}
	next := original
	next.Start = next.Start.Add(time.Minute)
	next.ID = "new"
	check := func(want bool) {
		t.Helper()
		if p, ok := ReminderAiring(original, []Programme{next}, now, nil); ok != want || ok && p.ID != "new" {
			t.Fatal(p, ok)
		}
	}
	check(false)
	original.GUID = "first"
	next.GUID = "other"
	check(false)
	next.GUID = "first"
	check(true)
}
