package playback

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
)

// previewAway is a film from the web address of its folder, with what a remote title
// has for thumbnails.
type previewAway struct {
	*awayFilm
	core.PreviewSource
	workerSource
	file  core.FileIdentity
	fills int
}

func (f *previewAway) Name() string                    { return "film" }
func (f *previewAway) ReleaseID() string               { return "local:1" }
func (f *previewAway) Size() int64                     { return f.awayFilm.Size() }
func (f *previewAway) Close() error                    { return nil }
func (f *previewAway) FileIdentity() core.FileIdentity { return f.file }
func (f *previewAway) PreviewService() string          { return "one" }
func (f *previewAway) PreviewReserve(int64, int64) bool {
	return true
}
func (f *previewAway) HeldFrom(int64, int64) int64  { return 0 }
func (f *previewAway) HeldParts() int               { return 1 }
func (f *previewAway) DeliveredToPlay(int64, int64) {}
func (f *previewAway) SourceDelivery() core.SourceDelivery {
	return f.workerSource.SourceDelivery()
}

func (f *previewAway) FillPreview(context.Context, int64, int64) (core.PreviewCost, error) {
	f.fills++
	return core.PreviewCost{Requests: 1, Asked: 100}, nil
}

func (f *previewAway) ReadAt(p []byte, off int64) (int, error) {
	return f.awayFilm.MediaSource.(*mountedSource).Reader.ReadAt(p, off)
}

// awayPlay is a minutePlay of a film from the address.
func awayPlay(t *testing.T) (*Manager, *generation, *previewAway) {
	t.Helper()
	m, g, mount := minutePlay(t, 3, 100<<10)
	info, err := os.Stat(mount.attrs.Name())
	if err != nil {
		t.Fatal(err)
	}
	_, _, remote := previewTestPlay(m.now())
	film := &previewAway{awayFilm: &awayFilm{MediaSource: mount}, workerSource: workerSource{previewTestSource: remote},
		file: core.FileIdentity{Size: info.Size(), MtimeNS: info.ModTime().UnixNano()}}
	g.src, g.res = film, &core.Resolution{Release: core.Release{ID: "local:1"}}
	g.observation.Revision = core.SourceRevision(&core.PlaySession{Key: g.sess.ident.key, Source: film})
	m.ownBacking = func(*os.File) datafs.Backing {
		t.Error("asked what the folder is on")
		return datafs.Disk
	}
	return m, g, film
}

// While a film comes from the address, its thumbnails go by the rules of a remote
// title: the plays of the same service count, and local files with their rests don't.
func TestPreviewsOfAFilmFromAnAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, g, film := awayPlay(t)
		if got := g.previewService(); got != "one" {
			t.Errorf("shares %q", got)
		}
		rest := time.Now().Add(time.Hour)
		m.ownPreviewRest.Store(&rest)
		m.ownPreviewReading.Store(true)
		if has, busy := m.HeldPreviews(previewTestInput); has == nil || busy || has(0) {
			t.Errorf("waits for local files: %v, or has a picture that isn't here", busy)
		}
		if key, _, _ := m.OwnPreviews(previewTestInput); key != "" || m.LocalPreviewLifetime(previewTestInput) != nil {
			t.Error("counts as a local file")
		}
		if reason := m.PreviewFetchReason(previewTestInput); reason != "" {
			t.Errorf("may not ask: %s", reason)
		}
		_, local, _ := ownTestPlay(t, make([]byte, 100))
		_, remote, _ := previewTestPlay(m.now())
		for other, want := range map[*session]string{local: "", remote: "another play"} {
			other.id, other.previewStall = "other", m.now()
			m.sessions[other.id] = other
			if reason := m.PreviewFetchReason(previewTestInput); reason != want {
				t.Errorf("beside a stalled play of %s: %q, want %q", other.current().previewService(), reason, want)
			}
		}
		delete(m.sessions, "other")
		playRange(t, m, g, 0, 1<<20)
		if g.own.passing.started.Load() {
			t.Error("keeps passing bytes")
		}
		g.sess.viewing.watched = 2 * time.Minute
		if sent, _ := m.FetchPreview(t.Context(), previewTestInput, 0); sent != 1 || film.fills != 1 {
			t.Errorf("%d requests, %d fills", sent, film.fills)
		}
	})
}

// Once the film comes from its folder it is a local file on a mount, whatever the
// system says: its pictures are made from passing bytes only, also from those of a
// response that began at the address.
func TestPreviewsOfAFilmBackInItsFolder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed bool // the folder's file, since the play began
	}{{"the same file", false}, {"a changed file", true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, g, film := awayPlay(t)
				if tc.changed {
					film.file.MtimeNS--
					g.observation.Revision = core.SourceRevision(&core.PlaySession{Key: g.sess.ident.key, Source: film})
				}
				w := &leaving{after: 512 << 10, leave: film.LeaveAddress}
				if n, rerr, werr := m.copyFrom(withPlayBytes(t.Context(), g.sess), w, g, 0, 3<<20, nil, false); n != 3<<20 || rerr != nil || werr != nil {
					t.Fatalf("%d bytes: %v, %v", n, rerr, werr)
				}
				caughtUp(g)
				if got := g.previewService(); got != ownPreviewService {
					t.Errorf("shares %q", got)
				}
				g.sess.viewing.watched = 2 * time.Minute
				if sent, err := m.FetchPreview(t.Context(), previewTestInput, 0); sent != 0 || err == nil || film.fills != 0 {
					t.Errorf("%d requests, %d fills: %v", sent, film.fills, err)
				}
				m.OwnPreviews(previewTestInput)
				synctest.Wait()
				key, now, _ := m.OwnPreviews(previewTestInput)
				if tc.changed {
					if key != "" {
						t.Error("previews of another file")
					}
					return
				}
				if key == "" || !now || !g.onService() {
					t.Fatalf("key %q, now %v, on a service %v", key, now, g.onService())
				}
				has, _ := m.HeldPreviews(previewTestInput)
				if has == nil || has(0) || !has(time.Minute) {
					t.Fatal("not what has passed since is offered")
				}
				at := g.tmap.Points[1].Offset
				if data, err := m.readHeldSpan(t.Context(), g, at, 100<<10); err != nil || len(data) != 100<<10 {
					t.Errorf("%d bytes, %v", len(data), err)
				}
			})
		})
	}
}

// leaving sends the film to its folder in the middle of a response.
type leaving struct {
	after int
	leave func()
}

func (w *leaving) Write(p []byte) (int, error) {
	if w.after -= len(p); w.after <= 0 && w.leave != nil {
		w.leave()
		w.leave = nil
	}
	time.Sleep(time.Millisecond) // for the collector
	return len(p), nil
}

// The setup of an MP4 is looked for as for any remote title: in what is here, and
// with one request at most for each play.
func TestPreviewSetupOfAFilmFromAnAddress(t *testing.T) {
	m, g, film := awayPlay(t)
	m.log = slog.New(slog.DiscardHandler)
	g.info.Streams[0].PreviewDecoderConfig = ""
	g.sess.viewing.watched = 2 * time.Minute
	for i, want := range []int{0, 1, 0} {
		sent, err := m.FindPreviewSetup(t.Context(), previewTestInput, i > 0)
		if sent != want || err == nil {
			t.Errorf("try %d sent %d requests, want %d: %v", i, sent, want, err)
		}
	}
	other := &generation{sess: g.sess, src: film, res: g.res, info: g.info, tmap: g.tmap}
	m.tokens["play/one"], g.sess.cur = other, other
	if sent, _ := m.FindPreviewSetup(t.Context(), previewTestInput, true); sent != 1 || film.fills != 2 {
		t.Errorf("another play sent %d, %d in all", sent, film.fills)
	}
	film.LeaveAddress()
	third := &generation{sess: g.sess, src: film, res: g.res, info: g.info, tmap: g.tmap}
	m.tokens["play/one"], g.sess.cur = third, third
	if sent, err := m.FindPreviewSetup(t.Context(), previewTestInput, true); sent != 0 || !errors.Is(err, errors.ErrUnsupported) || film.fills != 2 {
		t.Errorf("from the folder it sent %d: %v", sent, err)
	}
}
