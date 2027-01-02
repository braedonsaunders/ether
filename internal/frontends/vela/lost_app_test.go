package vela

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// The app is gone and the play can't be stopped in time at first. It is tried again until
// it has stopped, and not when the app has come back meanwhile.
func TestStopOfALostAppIsTriedAgain(t *testing.T) {
	for name, back := range map[string]bool{"gone for good": false, "back meanwhile": true} {
		t.Run(name, func(t *testing.T) { testStopOfALostApp(t, back) })
	}
}

func testStopOfALostApp(t *testing.T, back bool) {
	synctest.Test(t, func(t *testing.T) {
		s := &playSession{viewer: 1, device: "home"}
		calls := 0
		sessions := frontendtest.Sessions{StopFunc: func(ctx context.Context, _ frontend.SessionAccess, _ string) error {
			calls++
			if calls <= 2 {
				<-ctx.Done()
				if back {
					s.mu.Lock()
					s.streamOpen = true
					s.mu.Unlock()
				}
				return ctx.Err()
			}
			return nil
		}}
		i := &instance{ctx: t.Context(), host: frontend.Host{Sessions: sessions}, sessions: map[string]*playSession{"film": s}}
		s.noteActivity()
		s.mu.Lock()
		s.armDisconnectTimerLocked(i.streamDisconnectGrace(), func() { i.checkDisconnectedSession("film", s) })
		s.mu.Unlock()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.clearDisconnectTimerLocked()
		if want := map[bool]int{false: 3, true: 1}[back]; s.ended.IsZero() != back || calls != want {
			t.Fatalf("ended %v after %d stops, want %d", !s.ended.IsZero(), calls, want)
		}
	})
}

// The play went to another server while the app was quiet here. This server
// only forgets it, so that a later request is handed to the other one.
func TestLostAppWhosePlayMovedIsForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &playSession{viewer: 1, device: "home"}
		calls := 0
		sessions := frontendtest.Sessions{StopFunc: func(ctx context.Context, _ frontend.SessionAccess, _ string) error {
			calls++
			if !frontend.IsAppQuiet(ctx) {
				t.Error("this server's clean-up was sent as the viewer's Stop")
			}
			return frontend.ErrPlayMoved
		}}
		i := &instance{ctx: t.Context(), host: frontend.Host{Sessions: sessions}, sessions: map[string]*playSession{"film": s}}
		s.noteActivity()
		s.mu.Lock()
		s.armDisconnectTimerLocked(i.streamDisconnectGrace(), func() { i.checkDisconnectedSession("film", s) })
		s.mu.Unlock()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if calls != 1 || i.holdsSession("film") {
			t.Fatalf("still held after %d stops", calls)
		}
	})
}
