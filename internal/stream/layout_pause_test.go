package stream

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
)

// A server that says "later" while a film's layout is read is a passing trouble, and the
// check says so: Play looks once more then (playback.pressAgain). It says nothing about
// the copy, whose names mean nothing either: whether the film is in it, which volume is
// which, or whether one is missing.
func TestLayoutThatCannotBeReadNowIsNoVerdict(t *testing.T) {
	film := mkvBytes(33, 1_200_000)
	volumes := buildRAR(t, []archivetest.RARFile{{Name: "Real.Name.mkv", Data: film}}, archivetest.RAROptions{Version: 4, VolumeSize: 200_000})
	for _, fails := range []string{"every article", "the heads", "one head", "the last articles"} {
		t.Run(fails, func(t *testing.T) {
			gate := &laterFetcher{fakeFetcher: newFakeFetcher(), later: map[string]bool{}}
			const part = 50_000
			var files []postFile
			for i, volume := range volumes {
				name := fmt.Sprintf("%x", randBytes(uint64(i+1), 12))
				articles := (len(volume) + part - 1) / part
				files = append(files, postFile{name: name, data: volume, subject: fmt.Sprintf(`"%s" yEnc (1/%d)`, name, articles)})
				for n := 1; n <= articles; n++ {
					gate.later[postID(name, n)] = fails == "every article" || fails == "the heads" && n == 1 ||
						fails == "one head" && n == 1 && i == 3 || fails == "the last articles" && n == articles && n > 1
				}
			}
			doc := post(t, gate.fakeFetcher, part, files...)
			e := newTestEngine(t, gate, nil, Options{})
			gate.on.Store(true)
			healthy, err := e.CheckRelease(t.Context(), "film", doc)
			if healthy || err == nil || IsRejection(err) || core.SourcePausedUntil(err).IsZero() {
				t.Fatalf("healthy %t, rejected %t, paused until %v: %v", healthy, IsRejection(err), core.SourcePausedUntil(err), err)
			}
			if !core.SourceRetryAt(err).IsZero() {
				t.Fatal("a time that nobody named would be told to the viewer")
			}
			gate.on.Store(false)
			if healthy, err = e.CheckRelease(t.Context(), "film", doc); !healthy || err != nil {
				t.Fatalf("once it is over: healthy %t, %v", healthy, err)
			}
			src, err := e.Open(t.Context(), "film", doc)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			data := make([]byte, len(film))
			if n, err := src.ReadAt(data, 0); n != len(film) || !bytes.Equal(data, film) {
				t.Fatalf("%d bytes (%v), and they are not the film", n, err)
			}
		})
	}
}

// laterFetcher has some articles fail for now, as a paused server does.
type laterFetcher struct {
	*fakeFetcher
	later map[string]bool
	on    atomic.Bool
}

type laterError struct{ until time.Time }

func (laterError) Error() string            { return "400 try again later" }
func (laterError) Unwrap() error            { return core.ErrSourceUnavailable }
func (e laterError) PausedUntil() time.Time { return e.until }

func (f *laterFetcher) BodyPart(ctx context.Context, id string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	if f.on.Load() && f.later[id] {
		return nil, core.ArticlePart{}, fmt.Errorf("primary: %w", laterError{time.Now().Add(time.Second)})
	}
	return f.fakeFetcher.BodyPart(ctx, id, groups, prio)
}
