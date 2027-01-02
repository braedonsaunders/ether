package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
)

// deadFetcher is every news server unreachable.
type deadFetcher struct{ asked atomic.Int64 }

var errServersUnreachable = errors.New("dial tcp: network is unreachable")

func (f *deadFetcher) Body(context.Context, string, []string, core.Priority) ([]byte, error) {
	f.asked.Add(1)
	return nil, errServersUnreachable
}

func (f *deadFetcher) BodyPart(context.Context, string, []string, core.Priority) ([]byte, core.ArticlePart, error) {
	f.asked.Add(1)
	return nil, core.ArticlePart{}, errServersUnreachable
}

func (f *deadFetcher) Stat(context.Context, string) (bool, error) {
	f.asked.Add(1)
	return false, errServersUnreachable
}

// A film whose every article lies on the disk is checked, opened and read with
// no news server reachable, also by an engine that started since.
func TestStoredUsenetFilmPlaysWithoutServers(t *testing.T) {
	film := mkvBytes(7, 3<<20)
	const part = 256 << 10
	rar := archivetest.RAROptions{Version: 5, VolumeSize: 1 << 20, NewNumbering: true}
	inside := []archivetest.RARFile{{Name: "Movie.2024.1080p.mkv", Data: film}}
	for name, posted := range map[string]func(t *testing.T, f *fakeFetcher) ([]byte, []byte){
		"one file": func(t *testing.T, f *fakeFetcher) ([]byte, []byte) {
			return post(t, f, part, postFile{name: "Movie.2024.1080p.mkv", data: film}), film
		},
		"obfuscated name": func(t *testing.T, f *fakeFetcher) ([]byte, []byte) {
			return post(t, f, part, postFile{name: "0f3a9c41d7e28b65", data: film}), film
		},
		"rar volumes": func(t *testing.T, f *fakeFetcher) ([]byte, []byte) {
			return postVolumes(t, f, part, buildRAR(t, inside, rar), newStyle("Movie.2024.1080p")), film
		},
		"shuffled rar volumes named by PAR2": func(t *testing.T, f *fakeFetcher) ([]byte, []byte) {
			video := mkvBytes(43, 1_200_000)
			vols, order := shuffledRAR4(t, video)
			index := par2Index(65_536, rarPar2Files(vols)...)
			return postShuffled(t, f, vols, order, postFile{name: obfName(1), data: index}), video
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeFetcher()
			doc, film := posted(t, f)
			cache := openCache(t, 1<<30)
			play := core.WithExplicitPlay(t.Context())
			read := func(e *Engine, when string) {
				t.Helper()
				if ok, err := e.CheckRelease(play, "rel-stored", doc); !ok || err != nil {
					t.Fatalf("%s: check: %v, %v", when, ok, err)
				}
				src, err := e.Open(play, "rel-stored", doc)
				if err != nil {
					t.Fatalf("%s: open: %v", when, err)
				}
				defer src.Close()
				got, err := io.ReadAll(io.NewSectionReader(src, 0, src.Size()))
				if err != nil || !bytes.Equal(got, film) {
					t.Fatalf("%s: read %d bytes, %v", when, len(got), err)
				}
			}
			first := newTestEngine(t, f, cache, Options{})
			read(first, "first play")
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			dead := &deadFetcher{}
			read(newTestEngine(t, dead, cache, Options{}), "offline")
			if n := dead.asked.Load(); n != 0 {
				t.Fatalf("the servers were asked %d times", n)
			}
			// A check nobody pressed Play for asks what the servers have.
			if ok, err := newTestEngine(t, dead, cache, Options{}).CheckRelease(t.Context(), "rel-stored", doc); ok && err == nil {
				t.Fatal("a check of the servers' copy passed without them")
			}
		})
	}
}
