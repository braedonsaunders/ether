package playback

import (
	"bytes"
	"errors"
	"log/slog"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// A play from a news server, opened the way the server opens one, gets the bytes for
// every whole minute, within its allowance and while no other play or download needs
// Usenet.
func TestPreviewsFromUsenet(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	const minutes = 8
	file := previewFixture(t, ffmpeg, "film.mkv", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=1:duration=480,noise=alls=40:allf=t", "-c:v", "libx264", "-preset", "ultrafast", "-g", "5", "-sc_threshold", "0")
	size := int64(len(file))
	info, err := transcode.ProbeSource(t.Context(), bytes.NewReader(file), size)
	if err != nil {
		t.Fatal(err)
	}
	points, index := containerIndexWithSource(t.Context(), bytes.NewReader(file), size)
	info.Keyframes, info.KeyframesSource = keyframesOf(points), index

	synctest.Test(t, func(t *testing.T) {
		log := slog.New(slog.DiscardHandler)
		srv := nntptest.Start(t, nntptest.Options{Pipe: true, Latency: 20 * time.Millisecond})
		posted, err := srv.Post(map[string][]byte{"film.mkv": file}, 64<<10, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		fetcher := usenet.New([]config.UsenetProvider{srv.Provider("news", 8)}, usenet.Options{Logger: log, DialContext: srv.Dial})
		defer fetcher.Close()
		disk, err := segcache.Open(t.TempDir(), 4<<30, log)
		if err != nil {
			t.Fatal(err)
		}
		defer disk.Close()
		if err := disk.Account(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := disk.Pin("A", "playback:live"); err != nil {
			t.Fatal(err)
		}
		news := stream.New(fetcher, disk, stream.Options{HotBufferBytes: 1, ReadAheadMin: 1, ReadAheadMax: 1, FillPreviews: true}, log)
		defer news.Close()
		eng := debrid.NewEngine(debrid.NewService(config.Debrid{}, debrid.Options{}), debrid.EngineOptions{Inner: news, Cache: disk, Logger: log})
		defer eng.Close()
		open := func() core.MediaSource {
			src, err := eng.Open(t.Context(), "A", posted.NZB)
			if err != nil {
				t.Fatal(err)
			}
			return src
		}
		src := open()
		defer src.Close()

		// The beginning, and what lies ahead of the viewer from five minutes on.
		for _, span := range [][2]int64{{0, points[1].Offset}, {points[60].Offset, points[78].Offset}} {
			if _, err := src.(core.MetadataReaderAt).ReadMetadataAtContext(t.Context(), make([]byte, span[1]-span[0]), span[0]); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		m, s, _ := previewTestPlay(time.Now())
		m.log, m.ctx, m.now, m.baseURL = log, t.Context(), time.Now, "http://server"
		g := s.cur
		g.src, g.info, g.ctx, g.token = src, *info, t.Context(), "token"
		g.res = &core.Resolution{Release: core.Release{ID: "A"}}
		g.tmap = TimeMap{Size: size, Duration: info.Duration, Points: points}
		m.tokens = map[string]*generation{"play/token": g}
		input := m.urlFor(g)
		report := func() {
			time.Sleep(10 * time.Second)
			s.mu.Lock()
			previewReport(s, time.Now(), s.viewerPosition+10*time.Second, "playing")
			s.mu.Unlock()
		}
		for s.viewerPosition < 5*time.Minute {
			report()
		}
		held := func() (n int) {
			has, busy := m.HeldPreviews(input)
			if has == nil || busy {
				t.Fatal("no answer")
			}
			for i := range minutes {
				if has(time.Duration(i) * time.Minute) {
					n++
				}
			}
			return n
		}
		before, bodies := held(), srv.Stats().Commands["BODY"]
		no := func(what string) {
			t.Helper()
			if sent, err := m.FetchPreview(t.Context(), input, 3*time.Minute); sent != 0 || !errors.Is(err, core.ErrNotAvailable) {
				t.Errorf("%s: %d sent, %v", what, sent, err)
			}
			if why := m.PreviewFetchReason(input); (why != "") != (what == "another play stalls") {
				t.Errorf("%s: reason %q", what, why)
			}
			report()
		}

		// A download of the same film has a generation, but is no play.
		opened := open()
		down := newSession("down", identity{key: movieKey, clientID: "down"}, owner, core.ClientCaps{Download: true}, &core.Title{}, "", time.Now())
		defer down.stopCancel()
		load := &generation{sess: down, src: opened, endDownload: core.CountDownload(opened)}
		no("a download runs")
		load.retire()

		other := newSession("other", identity{key: movieKey, clientID: "other"}, owner, defaultCaps("other"), &core.Title{}, "", time.Now())
		defer other.stopCancel()
		beside := open()
		defer beside.Close()
		other.cur = &generation{sess: other, src: beside}
		other.viewerState, other.viewerAt = "buffering", time.Now()
		m.mu.Lock()
		m.sessions["other"] = other
		m.mu.Unlock()
		no("another play stalls")
		m.mu.Lock()
		delete(m.sessions, "other")
		m.mu.Unlock()
		if n := srv.Stats().Commands["BODY"] - bodies; n != 0 {
			t.Errorf("%d articles asked for", n)
		}

		spent := 0
		for i := range minutes {
			at := time.Duration(i) * time.Minute
			has, _ := m.HeldPreviews(input)
			if has(at) {
				continue
			}
			sent, err := m.FetchPreview(t.Context(), input, at)
			if err != nil || sent == 0 {
				t.Errorf("minute %d: %d sent, %v", i, sent, err)
			}
			spent += sent
			report()
		}
		if n := srv.Stats().Commands["BODY"] - bodies; n != spent || spent == 0 {
			t.Errorf("%d articles asked for, %d reported", n, spent)
		}
		if n := held(); n != minutes || before == minutes {
			t.Errorf("%d of %d minutes are here, %d before", n, minutes, before)
		}
		s.mu.Lock()
		cost, charged := s.previewCost, s.previewSpent
		s.mu.Unlock()
		if cost.Requests != spent || cost.Received == 0 || charged != cost.Received {
			t.Errorf("cost %+v, charged %d", cost, charged)
		}
	})
}
