package app

import (
	"bytes"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
)

// localPage is a fallbackPage whose film also has files in a library of its own.
type localPage struct {
	*fallbackPage
	files string
	root  int64
}

func newLocalPage(t *testing.T, p core.Protocol, online int64, minSizeMBPerMin float64) *localPage {
	t.Helper()
	f := &localPage{fallbackPage: &fallbackPage{t: t, dir: t.TempDir(), p: p,
		media: &pageMedia{operabilityMedia: &operabilityMedia{tmdb: online, relID: "A", body: make([]byte, 8<<20)}}}, files: t.TempDir()}
	f.open()
	t.Cleanup(func() { f.a.Close() })
	// The limits for copies on the net do not shut out a file the owner has.
	if err := f.a.cfg.Update(func(c *config.Config) error {
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin = minSizeMBPerMin
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lib, err := f.a.libraries.CreateLocalFolders(t.Context(), "Films", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := f.a.localMediaService().CreateRoot(t.Context(), lib.ID, f.files)
	if err != nil {
		t.Fatal(err)
	}
	f.root = created.ID
	return f
}

// open starts the server; again after Close it knows only what it has stored.
func (f *localPage) open() {
	f.t.Helper()
	f.a, f.v, f.c = openPageApp(f.t, f.dir, f.media, f.p)
	if f.p == "plex" {
		// A TV app: its press of Play already prepares the copy.
		for name, value := range map[string]string{"Product": "Plex for Android (TV)", "Version": "2026.24.1", "Platform-Version": "14",
			"Device": "Google TV Streamer", "Model": "kirkwood", "Provides": "client,player,pubsub-player,controller"} {
			f.c.headers["X-Plex-"+name] = value
		}
		f.c.headers["X-Plex-Client-Profile-Extra"] = "add-direct-play-profile(type=videoProfile&container=mkv,mp4&videoCodec=h264,hevc&audioCodec=aac)+add-limitation(scope=videoCodec&scopeName=h264&type=upperBound&name=video.height&value=2160)"
	}
}

func (f *localPage) change(name string, op localmedia.Op) {
	f.t.Helper()
	if err := f.a.localMediaService().ApplyChanges(f.t.Context(), f.root, []localmedia.Change{{Op: op, Entry: localmedia.Entry{
		RelPath: name, Size: int64(len(name) + 8<<20), ModTime: time.Unix(1700000000, 0), Kind: localmedia.KindVideo}}}); err != nil {
		f.t.Fatal(err)
	}
}

// add puts the file into the library, matched and measured.
func (f *localPage) add(name string) {
	f.t.Helper()
	ctx, svc := f.t.Context(), f.a.localMediaService()
	if err := os.WriteFile(filepath.Join(f.files, name), append([]byte(name), bytes.Repeat([]byte("x"), 8<<20)...), 0o644); err != nil {
		f.t.Fatal(err)
	}
	f.change(name, localmedia.OpAdded)
	if err := svc.ApplyProposals(ctx, f.root, []localmedia.Proposal{{RelPath: name, Kind: "movie",
		Candidates: []localmedia.Candidate{{TMDB: 999, Title: "Test Movie", Year: 2000, Kind: "movie", Score: 1}},
		Confidence: 1, Source: "parse+search"}}); err != nil {
		f.t.Fatal(err)
	}
	var id int64
	if err := f.a.db.QueryRowContext(ctx, "SELECT id FROM local_files WHERE relpath=?", name).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	raw, err := localmedia.NewProbe(measured(name)).Marshal()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := svc.SetProbe(ctx, id, raw); err != nil {
		f.t.Fatal(err)
	}
}

func (f *localPage) remove(name string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.files, name)); err != nil {
		f.t.Fatal(err)
	}
	f.change(name, localmedia.OpMissing)
}

// A better file added for a film already watched is the one its page names and
// Play opens, and the other way round when it is removed again. An open page
// compares the copy played last with the others, and an earlier pick by hand is
// stored: neither may bring back the name of the smaller file.
func TestPageNamesTheBetterLocalFileAsPlayOpensIt(t *testing.T) {
	const small, big = "Test Movie (2000) Bluray-1080p REMUX.mp4", "Test Movie (2000) Bluray-2160p REMUX.mp4"
	for _, p := range []core.Protocol{"jellyfin", "emby", "silo", "vela", "plex"} {
		t.Run(string(p), func(t *testing.T) {
			f := newLocalPage(t, p, 999, 1)
			var last *core.PlaySession
			agree := func(when, want string, marks ...string) {
				t.Helper()
				var label string
				for range 4 {
					label, _, _ = f.c.labelAndTracks(p)
					if last != nil {
						f.a.playback.WeighPlayed(f.v, last.Client, pageFilm.Key, core.PlayedPage{})
					}
					time.Sleep(400 * time.Millisecond)
				}
				last = f.play("", when)
				if last.Resolution.Release.Name != want {
					t.Errorf("%s: Play opened %s", when, last.Resolution.Release.Name)
				}
				if !slices.ContainsFunc(marks, func(m string) bool { return strings.Contains(label, m) }) {
					t.Errorf("%s: Play opens %s, the page names %s", when, want, label)
				}
				f.watched(last)
				f.c.labelAndTracks(p) // the page is open when the files change
			}
			f.add(small)
			agree("first", small, "1080")
			title, err := f.a.catalog.Get(t.Context(), pageFilm.Key)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.a.resolver.RecordViewerChoice(t.Context(), f.v.ID, title, last.Resolution.Release.ID, last.Resolution.Release, nil); err != nil {
				t.Fatal(err)
			}
			f.add(big)
			agree("added", big, "=4K", "=4k", "=2160", "· 4K")
			f.remove(big)
			agree("removed", small, "1080")
			if err := os.WriteFile(filepath.Join(f.files, big), append([]byte(big), bytes.Repeat([]byte("x"), 8<<20)...), 0o644); err != nil {
				t.Fatal(err)
			}
			f.change(big, localmedia.OpAdded)
			agree("back", big, "=4K", "=4k", "=2160", "· 4K")
		})
	}
}

// putBack is a file that was gone and is there again.
func (f *localPage) putBack(name string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.files, name), append([]byte(name), bytes.Repeat([]byte("x"), 8<<20)...), 0o644); err != nil {
		f.t.Fatal(err)
	}
	f.change(name, localmedia.OpAdded)
}

// prepared opens the page and gives it the time to prepare a copy, as Jellyfin's and
// Plex's do.
func (f *localPage) prepared() {
	f.t.Helper()
	for range 25 {
		f.c.labelAndTracks(f.p)
		if _, _, ok := f.a.playback.WarmProbeRelease(f.v, f.caps(), pageFilm.Key); ok {
			f.t.Log("the page has prepared a copy")
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// play starts the film as the app does: Plex makes a play queue first, and that press
// already prepares the copy.
func (f *localPage) play(row, session string) *core.PlaySession {
	f.t.Helper()
	if f.p == "plex" {
		uri := url.QueryEscape("server://" + f.a.cfg.Get().Server.MachineIdentifier + "/com.plexapp.plugins.library/library/metadata/" + pageFilm.Key.String())
		f.c.call(http.MethodPost, "/playQueues?type=video&uri="+uri, "")
	}
	return f.fallbackPage.play(row, session)
}

// leave ends the play where the viewer stopped: at the very start, or in the middle of the film.
func (f *localPage) leave(ps *core.PlaySession, at time.Duration) {
	f.t.Helper()
	f.a.playback.Stop(ps.ID)
	if at > 0 {
		if err := f.a.state.Progress(f.t.Context(), f.v.ID, pageFilm.Key, at, 90*time.Minute, "stopped"); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := f.a.state.Flush(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

// A viewer looks into a film and leaves. The copy played last is what the page goes on
// with only where Play does: not when its file is gone, not when the film starts anew,
// and not when the owner's own file takes over a film begun on a copy from the net.
func TestPageNamesWhatPlayOpensAfterTheViewerLeft(t *testing.T) {
	const small, big = "Test Movie (2000) Bluray-1080p REMUX.mp4", "Test Movie (2000) Bluray-2160p REMUX.mp4"
	marks := map[string][]string{small: {"1080"}, big: {"=4K", "=4k", "=2160", "· 4K"}}
	for _, p := range []core.Protocol{"jellyfin", "emby", "silo", "vela", "plex"} {
		t.Run(string(p), func(t *testing.T) {
			f := newLocalPage(t, p, 999, 0)
			agree := func(when, want string) *core.PlaySession {
				t.Helper()
				var label string
				for range 3 {
					label, _, _ = f.c.labelAndTracks(p)
					time.Sleep(200 * time.Millisecond)
				}
				ps := f.play("", strings.ReplaceAll(when, " ", "-"))
				if ps.Resolution.Release.Name != want {
					t.Errorf("%s: Play opened %s, want %s", when, ps.Resolution.Release.Name, want)
				}
				if !slices.ContainsFunc(marks[want], func(m string) bool { return strings.Contains(label, m) }) {
					t.Errorf("%s: Play opens %s, the page names %s", when, ps.Resolution.Release.Name, label)
				}
				// The film arrives at the player.
				if note := f.a.resolver.PrepareDeliveredAutoNote(t.Context(), core.ResolveRequest{Title: &pageFilm, Client: ps.Client, User: f.v}, ps.Resolution); note != nil {
					note()
				}
				return ps
			}
			begun := f.play("", "net")
			f.leave(begun, 10*time.Minute)
			f.c.labelAndTracks(p)
			f.add(big)
			f.watched(agree("the own file takes over", big))
			f.add(small)
			for _, at := range []time.Duration{10 * time.Minute, 0} {
				when := " after " + at.String()
				f.leave(agree("first"+when, big), at)
				f.prepared() // the page is open when the files change
				f.remove(big)
				f.leave(agree("gone"+when, small), at)
				f.prepared()
				f.putBack(big)
				if at > 0 {
					f.watched(agree("half watched on the other file", small))
				}
				f.watched(agree("back"+when, big))
			}
		})
	}
}

// A film half watched on a copy from the net stays on it when the owner's own file is
// another cut. The page says so too, also when nothing is known of the copy's tracks.
func TestPageStaysOnTheCopyOfAHalfWatchedFilm(t *testing.T) {
	const other = "Test Movie (2000) Extended Bluray-2160p REMUX.mp4"
	for _, p := range []core.Protocol{"jellyfin", "emby", "silo", "vela", "plex"} {
		t.Run(string(p), func(t *testing.T) {
			f := newLocalPage(t, p, 999, 0)
			f.leave(f.play("", "net"), 10*time.Minute)
			f.c.labelAndTracks(p)
			f.add(other)
			for _, when := range []string{"known", "unknown"} {
				if when == "unknown" {
					if _, err := f.a.db.ExecContext(t.Context(), "DELETE FROM playback_probe"); err != nil {
						t.Fatal(err)
					}
					f.a.Close()
					f.open()
				}
				var label string
				for range 3 {
					label, _, _ = f.c.labelAndTracks(p)
					time.Sleep(200 * time.Millisecond)
				}
				ps := f.play("", when)
				if ps.Resolution.Release.OwnLocalFile() {
					t.Errorf("%s: Play left the copy for %s", when, ps.Resolution.Release.Name)
				}
				if !strings.Contains(label, "720") {
					t.Errorf("%s: Play goes on with %s, the page names %s", when, ps.Resolution.Release.Name, label)
				}
				f.leave(ps, 12*time.Minute)
			}
		})
	}
}

// measured is what a probe of the file with this name finds.
func measured(name string) core.MediaInfo {
	w, h := 1920, 1080
	if strings.Contains(name, "2160p") {
		w, h = 3840, 2160
	}
	length := 90 * time.Minute
	if strings.Contains(name, "Extended") {
		length = 110 * time.Minute
	}
	return core.MediaInfo{Container: "mp4", Duration: length, Size: int64(len(name) + 8<<20), BitrateKbps: 4000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: w, Height: h, Default: true},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Default: true, Language: "eng"},
		}}
}
