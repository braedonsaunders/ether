package livetv

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// Background work borrows a line that isn't the last one, and whoever needs it has it back.
func TestABorrowedLineIsNeverTheLastAndComesBack(t *testing.T) {
	for limit, lends := range map[int]bool{0: true, 1: false, 2: true} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			s := &Service{ctx: t.Context(), o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
			s.authCache.m = map[string]authEntry{"login": {limit: limit}}
			c := Channel{SourceID: "login"}
			src := StreamSource{ID: "one", URL: "http://provider.test/a", AuthSourceID: "login"}
			var stopped atomic.Bool
			_, _, done, err := s.borrowLine(t.Context(), c, src, func() { stopped.Store(true) })
			if !lends {
				if !errors.Is(err, ErrProviderBusy) {
					t.Fatalf("the only line was lent: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			if _, _, _, err := s.borrowLine(t.Context(), c, src, func() {}); !errors.Is(err, ErrProviderBusy) {
				t.Fatalf("lent twice: %v", err)
			}
			// Viewers take what the account has: with two lines the second of them gets
			// the borrowed one back, and with no stated number the first.
			for _, channel := range []string{"a", "b"} {
				release, err := s.acquireProviderInput(t.Context(), "login", channel, limit)
				if err != nil {
					t.Fatalf("viewer of %s: %v", channel, err)
				}
				defer release()
			}
			if !stopped.Load() {
				t.Fatal("the borrowed line was not taken back")
			}
		})
	}
}

// A recording that starts beside a borrowed line has it back, lines to spare or not.
func TestARecordingTakesABorrowedLineBack(t *testing.T) {
	s := &Service{ctx: t.Context(), o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
	s.authCache.m = map[string]authEntry{"login": {limit: 3}}
	var stopped atomic.Bool
	src := StreamSource{ID: "one", URL: "http://provider.test/a", AuthSourceID: "login"}
	_, _, done, err := s.borrowLine(t.Context(), Channel{SourceID: "login"}, src, func() { stopped.Store(true) })
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	release, err := s.acquireProviderInput(context.WithValue(t.Context(), dvrTuneKey{}, &dvrRecorder{}), "login", "a", 3)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !stopped.Load() {
		t.Fatal("the background look ran on beside the recording")
	}
}
