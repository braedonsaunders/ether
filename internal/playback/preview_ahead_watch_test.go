package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlaybackReservationCancelsAheadPreviewImmediately(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	ctx, stop := h.m.WatchPreviewAhead(t.Context())
	defer stop()
	caps := defaultCaps("fixture")
	id := h.m.prepareIdentity(friend.ID, movieKey, caps, "", false, false)
	if err := h.m.reserve(t.Context(), friend, caps, id); err != nil {
		t.Fatal(err)
	}
	defer h.m.releaseReservation(t.Context(), id)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("ahead work is still live after playback admission: %v", ctx.Err())
	}

	during, stopDuring := h.m.WatchPreviewAhead(t.Context())
	defer stopDuring()
	if !errors.Is(during.Err(), context.Canceled) {
		t.Fatalf("ahead work starts during admission: %v", during.Err())
	}
}

func TestPreviewSourceVersionTracksGenerationAndIndex(t *testing.T) {
	s := &session{id: "play"}
	first := &generation{sess: s, token: "first"}
	s.cur = first
	m := &Manager{baseURL: "http://127.0.0.1:1", sessions: map[string]*session{s.id: s}}
	initialURL, initialVersion := m.PreviewSourceVersion(s.id)
	if initialURL != m.urlFor(first) {
		t.Fatalf("initial input URL = %q", initialURL)
	}
	first.setIndex([]IndexPoint{{Time: time.Second}}, core.KeyframeIndexMKVCues)
	afterIndex, indexedVersion := m.PreviewSourceVersion(s.id)
	if afterIndex != initialURL || indexedVersion == initialVersion {
		t.Fatalf("after index update: URL %q, version %d", afterIndex, indexedVersion)
	}
	s.cur = &generation{sess: s, token: "second"}
	if input, _ := m.PreviewSourceVersion(s.id); input != m.urlFor(s.cur) || input == afterIndex {
		t.Fatalf("replacement input URL = %q", input)
	}
}
