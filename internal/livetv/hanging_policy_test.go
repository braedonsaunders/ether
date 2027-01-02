package livetv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediacheck"
)

// A piece of a converted channel goes by the rules as they were last read while
// the database hangs, and by the new ones as soon as it answers.
func TestAConvertedPieceDoesNotWaitForItsRules(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), time.Minute) // only ends a test that hangs
	defer stop()
	s := testService(t, Options{})
	channel, err := s.SaveChannel(ctx, testChannel())
	if err != nil {
		t.Fatal(err)
	}
	viewer := core.User{ID: 2}
	ss := &session{info: SessionInfo{ID: "converted", Channel: channel}, user: viewer}
	if _, err := s.readBroadcastPolicy(ctx, ss, &viewer, true); err != nil {
		t.Fatal(err)
	}
	var play mediacheck.Play
	keeper := mediacheck.Keeper{Down: func() bool { return false }, Alone: func() bool { return true }, Now: time.Now, Window: time.Hour, Patience: 10 * time.Millisecond}
	piece := func() int {
		w := httptest.NewRecorder()
		keeper.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, err := s.broadcastPolicyContext(r.Context(), ss, &viewer)
			if err != nil || !s.broadcastTagsAllowed(ctx, ss, nil) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
		}), w, httptest.NewRequest(http.MethodGet, "/piece", nil).WithContext(ctx), &play, "grant", false)
		return w.Code
	}
	if code := piece(); code != http.StatusOK {
		t.Fatalf("the first piece got %d", code)
	}
	s.o.DB.SetMaxOpenConns(1)
	held, err := s.o.DB.Conn(ctx) // every question now waits for a connection
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if code := piece(); code != http.StatusOK {
			t.Fatalf("a piece got %d while the database hangs", code)
		}
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChannelViewers(ctx, channel.ID, ChannelViewers{Deny: []int64{viewer.ID}}); err != nil {
		t.Fatal(err)
	}
	for piece() == http.StatusOK && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("a viewer who may not see the channel any more goes on")
	}
}
