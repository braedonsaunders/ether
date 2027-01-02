package livetv

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// An Apple TV begins with the first piece a list holds. One that tunes a channel which runs
// already is given what a fresh tune holds, not the half minute and more the list keeps: it
// went back through all of it. Its list then grows like any other.
func TestAViewerWhoStartsAtTheHeadOfTheListGetsNoOldPieces(t *testing.T) {
	now := time.Now()
	tl := newOwnedTimeline("join", slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0, nil)
	tl.target, tl.windowSpan, tl.startBehind = 6*time.Second, 40*time.Second, 12*time.Second
	add := func(disc bool) {
		tl.mu.Lock()
		defer tl.mu.Unlock()
		now = now.Add(2 * time.Second)
		tl.appendLocked(&ownedSegment{dur: 2 * time.Second, ext: "ts", disc: disc}, now)
	}
	for i := range 30 {
		add(i == 12)
	}
	s := testService(t, Options{})
	viewer := func(caps core.ClientCaps) *session {
		return &session{ctx: t.Context(), info: SessionInfo{ID: "v"}, caps: caps, owned: &ownedLease{tl: tl}}
	}
	list := func(ss *session) (pieces int, head string) {
		t.Helper()
		w := httptest.NewRecorder()
		s.serveOwnedPlaylist(w, httptest.NewRequest("GET", "/index.m3u8", nil), ss)
		body := w.Body.String()
		head, _, _ = strings.Cut(body, "#EXT-X-PROGRAM-DATE-TIME")
		return strings.Count(body, "#EXTINF:"), head
	}
	other, apple := viewer(core.ClientCaps{}), viewer(core.ClientCaps{Protocol: "plex", Product: "Plex for Apple TV", Platform: "tvOS"})
	all, _ := list(other)
	fresh, head := list(apple)
	if want := int((plexAppleOpening + 2*time.Second - 1) / (2 * time.Second)); all < 15 || fresh != want {
		t.Fatalf("the list holds %d pieces, the Apple TV's %d, want %d", all, fresh, want)
	}
	// The splice that is not listed is still counted.
	if !strings.Contains(head, "#EXT-X-DISCONTINUITY-SEQUENCE:1\n") || !strings.Contains(head, "#EXT-X-MEDIA-SEQUENCE:26\n") {
		t.Fatalf("the list begins:\n%s", head)
	}
	add(false)
	if grown, head := list(apple); grown != fresh+1 || !strings.Contains(head, "#EXT-X-MEDIA-SEQUENCE:26\n") {
		t.Fatalf("the list holds %d pieces and begins:\n%s", grown, head)
	}
	// The relay starts again for the same viewer and numbers its pieces from the start.
	tl = newOwnedTimeline("again", slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0, nil)
	tl.target, tl.windowSpan = 6*time.Second, 40*time.Second
	for range 3 {
		add(false)
	}
	apple.owned = &ownedLease{tl: tl}
	if again, head := list(apple); again != 3 || !strings.Contains(head, "#EXT-X-MEDIA-SEQUENCE:0\n") {
		t.Fatalf("the new timeline's list holds %d pieces and begins:\n%s", again, head)
	}
}
