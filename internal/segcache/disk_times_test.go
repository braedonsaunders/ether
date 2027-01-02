package segcache

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A slow disk is told once a minute at the ordinary log level, with the slow step.
func TestTheLogNamesTheSlowStepOfTheDisk(t *testing.T) {
	for _, tc := range []struct {
		name string
		took time.Duration
		want bool
	}{{"slow", 120 * time.Millisecond, true}, {"quick", time.Millisecond, false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				c := &Cache{logger: slog.New(slog.NewTextHandler(&log, nil)), writers: make(chan struct{}, maxWriters)}
				for range 1000 {
					began := time.Now()
					time.Sleep(tc.took)
					c.noteDisk(diskRename, began)
					c.noteDisk(diskWrite, time.Now())
				}
				time.Sleep(time.Minute)
				c.noteDisk(diskLook, time.Now())
				lines := strings.Count(log.String(), "\n")
				if (lines > 0) != tc.want || lines > 4 {
					t.Fatalf("%d lines:\n%s", lines, log.String())
				}
				if tc.want && !strings.Contains(log.String(), "renameMs=120 renameMaxMs=120") {
					t.Errorf("the slow step is missing:\n%s", log.String())
				}
			})
		})
	}
}
