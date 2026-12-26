package playback

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// awaitedSource tells how its background reads are marked.
type awaitedSource struct {
	core.MediaSource
	awaited chan bool
}

func (s awaitedSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	select {
	case s.awaited <- core.IsAwaitedTextRun(ctx) && core.IsAwaitedText(ctx):
	default:
	}
	return s.ReadAt(p, off)
}

// The reader of a place's text says in its address that a viewer waits. Previews and
// other reading in the background say nothing of the kind.
func TestOnlyTheTextOfAPlaceIsAwaited(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 200_000, 100*time.Second)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "text")
	g := h.m.lookup(ps.ID).current()
	<-g.indexReady
	src := awaitedSource{g.src, make(chan bool, 1)}
	g.src = src
	for query, want := range map[string]bool{"?background=text": true, "?background=1": false} {
		res, err := http.Get(h.m.urlFor(g) + query)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err != nil || n != 200_000 {
			t.Fatalf("%s: %d bytes, %v", query, n, err)
		}
		if got := <-src.awaited; got != want {
			t.Errorf("%s: awaited %v", query, got)
		}
		for len(src.awaited) > 0 {
			<-src.awaited
		}
	}
}
