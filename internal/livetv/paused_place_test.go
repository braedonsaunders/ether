package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestLivePlaylistResumesAfterSilentPause(t *testing.T) {
	for _, action := range []string{"playlist", "piece", "head", "two requests", "first request cancels", "three refusals", "rejoining", "other device", "stopped", "stopped expires", "stopped during wake", "history", "history expires"} {
		t.Run(action, func(t *testing.T) { testSilentLivePause(t, action) })
	}
}

func testSilentLivePause(t *testing.T, action string) {
	var elapsed atomic.Int64
	var opened, resumed atomic.Int32
	var historyMu sync.Mutex
	var ended []core.PlaySession
	inAdmission, finishAdmission := make(chan struct{}), make(chan struct{})
	start := time.Now()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live.m3u8" {
			opened.Add(1)
			if action == "three refusals" && elapsed.Load() != 0 {
				http.Error(w, "unavailable", http.StatusNotFound)
				return
			}
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\npart.ts\n")
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		fmt.Fprint(w, "live piece")
	}))
	defer up.Close()
	s := testService(t, Options{
		HTTPClient: up.Client(),
		Now:        func() time.Time { return start.Add(time.Duration(elapsed.Load())) },
		ObserveSession: func(p *core.PlaySession, stop bool, _ string) {
			if stop {
				historyMu.Lock()
				ended = append(ended, *p)
				historyMu.Unlock()
			}
		},
		ConfirmAdmission: func(ctx context.Context, u *core.User, _ bool, _ time.Time) (*core.User, error) {
			if elapsed.Load() == 0 {
				return u, nil
			}
			if action == "three refusals" {
				resumed.Add(1)
				return u, nil
			}
			if action != "two requests" && action != "first request cancels" && action != "stopped during wake" {
				return u, nil
			}
			if resumed.Add(1) == 1 {
				close(inAdmission)
			}
			select {
			case <-finishAdmission:
				return u, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	})
	c, err := s.SaveChannel(t.Context(), Channel{
		ID: "pause", Number: "1", Name: "Pause", Kind: "iptv", Enabled: true,
		StreamURL: up.URL + "/live.m3u8",
	})
	if err != nil {
		t.Fatal(err)
	}
	u := &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
	protocol := "plex"
	if action == "piece" || action == "other device" {
		protocol = "xtream"
	} else if action == "head" {
		protocol = ""
	}
	info, err := s.Tune(t.Context(), u, c.ID, core.ClientCaps{ClientID: "tv", Protocol: core.Protocol(protocol)})
	if err != nil {
		t.Fatal(err)
	}
	listWithContext := func(ctx context.Context, id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/index.m3u8", nil), id, u)
		return w
	}
	list := func(id string) *httptest.ResponseRecorder { return listWithContext(t.Context(), id) }
	part := func(id string, n int) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeRelaySegment(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/relay/%d.ts", n), nil), id, n, u)
		return w
	}
	if w := list(info.ID); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTINF:") {
		t.Fatalf("initial manifest = %d %q", w.Code, w.Body.String())
	}
	piece := part(info.ID, 0)
	if piece.Code != http.StatusOK || piece.Body.String() != "live piece" {
		t.Fatalf("initial media = %d %q", piece.Code, piece.Body.String())
	}
	if strings.HasPrefix(action, "history") {
		elapsed.Store(int64(10 * time.Second))
		part(info.ID, 0)
	}
	s.mu.Lock()
	ss := s.sessions[info.ID]
	s.mu.Unlock()
	if ss == nil {
		t.Fatal("tuned play missing")
	}
	if action == "rejoining" {
		ss.mu.Lock()
		ss.rejoinDone = make(chan struct{})
		ss.mu.Unlock()
		elapsed.Store(int64(31 * time.Second))
		s.expireSessions()
		s.mu.Lock()
		kept := s.sessions[info.ID] == ss
		s.mu.Unlock()
		if !kept || ss.parked() {
			t.Fatal("idle sweep ended a play while it was rejoining")
		}
		ss.mu.Lock()
		close(ss.rejoinDone)
		ss.rejoinDone = nil
		ss.mu.Unlock()
	}

	// This player makes no playlist or piece requests while paused.
	if strings.HasPrefix(action, "stopped") {
		ss.activeReads.Add(1)
		if target, err := s.ParkStoppedLive(t.Context(), info.ID, u); err != nil || target != 4*time.Second {
			t.Fatalf("parked playlist target = %v, %v", target, err)
		}
		ss.activeReads.Add(-1)
	} else {
		elapsed.Add(int64(31 * time.Second))
		s.expireSessions()
	}
	if views := s.ViewingSessions(); len(views) != 0 {
		t.Fatalf("silent app still counts as a viewer: %+v", views)
	}
	s.mu.Lock()
	retained := s.sessions[info.ID] == ss
	s.mu.Unlock()
	if !retained {
		t.Fatal("idle sweep removed the live address")
	}
	ss.mu.Lock()
	output, reserved := ss.owned, ss.reserved
	ss.mu.Unlock()
	if output != nil || reserved || s.sessionGrant(ss) != nil {
		t.Fatal("idle sweep kept the output, provider grant, or viewer slot")
	}
	if strings.HasPrefix(action, "history") {
		historyMu.Lock()
		got := append([]core.PlaySession(nil), ended...)
		historyMu.Unlock()
		if len(got) != 1 || got[0].LastActive.Sub(got[0].StartedAt) != 10*time.Second {
			t.Fatalf("idle release history = %+v", got)
		}
		if action == "history expires" {
			elapsed.Add(int64(core.PausedSessionRetention + time.Second))
			s.expireSessions()
			historyMu.Lock()
			defer historyMu.Unlock()
			if len(ended) != 1 {
				t.Fatalf("expired address wrote %d stop observations", len(ended))
			}
			return
		}
	}
	if strings.HasPrefix(action, "stopped") {
		before := opened.Load()
		if w := list(info.ID); w.Code != http.StatusServiceUnavailable || opened.Load() != before {
			t.Fatalf("late poll woke a stopped play: %d", w.Code)
		}
		if action == "stopped expires" {
			elapsed.Store(int64(time.Minute))
			s.expireSessions()
			if w := list(info.ID); w.Code != http.StatusNotFound {
				t.Fatalf("stopped address survived one minute: %d", w.Code)
			}
			return
		}
		if action == "stopped during wake" {
			elapsed.Store(int64(10 * time.Second))
			awake := make(chan error, 1)
			go func() { awake <- s.ResumeStoppedLive(t.Context(), info.ID, u) }()
			select {
			case <-inAdmission:
			case <-time.After(10 * time.Second):
				t.Fatal("stopped wake never reached admission")
			}
			if _, err := s.ParkStoppedLive(t.Context(), info.ID, u); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("second stop = %v", err)
			}
			select {
			case err := <-awake:
				if err == nil {
					t.Fatal("second stop failed to cancel pending admission")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("cancelled wake did not return")
			}
			if w := list(info.ID); w.Code != http.StatusNotFound || opened.Load() != before {
				t.Fatalf("second stop left a wakeable address: %d", w.Code)
			}
			return
		}
		if err := s.ResumeStoppedLive(t.Context(), info.ID, u); err != nil {
			t.Fatal(err)
		}
	} else if action != "playlist" {
		elapsed.Store(int64(5 * time.Minute))
		s.expireSessions()
	}
	if action == "other device" {
		second, err := s.Tune(t.Context(), u, c.ID, core.ClientCaps{ClientID: "second", Protocol: "plex"})
		if err != nil {
			t.Fatal(err)
		}
		if w := part(second.ID, 0); w.Code != http.StatusOK {
			t.Fatalf("second device failed to get media: %d", w.Code)
		}
		if w := part(info.ID, 0); w.Code != http.StatusTooManyRequests {
			t.Fatalf("resume with the only place already occupied: %d", w.Code)
		}
		if w := part(second.ID, 0); w.Code != http.StatusOK {
			t.Fatalf("resuming took the second device's place: %d", w.Code)
		}
		if err := s.Stop(t.Context(), second.ID, u); err != nil {
			t.Fatal(err)
		}
	}
	before := opened.Load()
	switch action {
	case "three refusals":
		for attempt := 1; attempt <= 3; attempt++ {
			w := list(info.ID)
			if w.Code == http.StatusOK || (attempt == 3 && w.Code != http.StatusNotFound) {
				t.Fatalf("refusal %d got %d", attempt, w.Code)
			}
		}
		after := opened.Load()
		for range 150 {
			elapsed.Add(int64(2 * time.Second))
			if w := list(info.ID); w.Code != http.StatusNotFound {
				t.Fatalf("exhausted play got %d", w.Code)
			}
		}
		if resumed.Load() != 3 || after <= before || opened.Load() != after {
			t.Fatalf("resume attempts=%d, provider opens before=%d after=%d final=%d", resumed.Load(), before, after, opened.Load())
		}
		return
	case "piece":
		if w := part(info.ID, 0); w.Code != http.StatusOK || w.Body.String() != "live piece" || w.Header().Get("Location") != "" {
			t.Fatalf("old media address after pause = %d %q", w.Code, w.Body.String())
		}
	case "head":
		w := httptest.NewRecorder()
		s.ServeRelaySegment(w, httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/relay/0.ts", nil), info.ID, 0, u)
		if w.Code != http.StatusOK || w.Body.Len() != 0 {
			t.Fatalf("HEAD after pause = %d %q", w.Code, w.Body.String())
		}
	case "two requests", "first request cancels":
		results := make(chan *httptest.ResponseRecorder, 2)
		first, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { results <- listWithContext(first, info.ID) }()
		select {
		case <-inAdmission:
		case <-time.After(10 * time.Second):
			t.Fatal("resume never reached admission")
		}
		go func() { results <- part(info.ID, 0) }()
		if action == "first request cancels" {
			until(t, "two playback requests are waiting for admission", func() bool {
				ss.mu.Lock()
				defer ss.mu.Unlock()
				keep := ss.paused.parked.Load()
				return keep != nil && keep.resuming != nil && keep.resuming.waiters == 2
			})
			cancel()
			if w := <-results; w.Code == http.StatusOK {
				t.Fatal("cancelled request served media")
			}
		}
		close(finishAdmission)
		count := 2
		if action == "first request cancels" {
			count = 1
		}
		for range count {
			if w := <-results; w.Code != http.StatusOK {
				t.Fatalf("concurrent resume = %d %q", w.Code, w.Body.String())
			}
		}
		if n := resumed.Load(); n != 1 {
			t.Fatalf("admission ran %d times", n)
		}
	}
	playlist := list(info.ID)
	if playlist.Code != http.StatusOK || !strings.Contains(playlist.Body.String(), "#EXTINF:") {
		t.Fatalf("original play's playlist after pause = %d %q", playlist.Code, playlist.Body.String())
	}
	m := regexp.MustCompile("/relay/([0-9]+)[.]ts").FindStringSubmatch(playlist.Body.String())
	if len(m) != 2 {
		t.Fatalf("no numbered piece: %s", playlist.Body.String())
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		t.Fatalf("new output reused the original piece number: %q", m[1])
	}
	piece = part(info.ID, n)
	if piece.Code != http.StatusOK || piece.Body.String() != "live piece" {
		t.Fatalf("resumed media = %d %q", piece.Code, piece.Body.String())
	}
	if action != "other device" && action != "stopped" && opened.Load() <= before {
		t.Fatal("resume did not reopen the provider")
	}
	if action == "history" {
		elapsed.Add(int64(12 * time.Second))
		part(info.ID, n)
		if err := s.Stop(t.Context(), info.ID, u); err != nil {
			t.Fatal(err)
		}
		historyMu.Lock()
		defer historyMu.Unlock()
		if len(ended) != 2 || ended[1].LastActive.Sub(ended[1].StartedAt) != 12*time.Second ||
			ended[1].ID != ended[0].ID || ended[1].LiveHistoryPart == "" {
			t.Fatalf("history after wake = %+v", ended)
		}
	}
}

func TestPausedConvertedChannelReleasesItsOutput(t *testing.T) {
	for _, mode := range []string{"killed app", "shares with a watcher", "polling line", "polling encoder", "init first", "copy preferred"} {
		t.Run(mode, func(t *testing.T) {
			var elapsed atomic.Int64
			start := time.Unix(50_000, 0).UTC()
			opts := Options{Now: func() time.Time { return start.Add(time.Duration(elapsed.Load())) }, Transcoder: &pauseBroadcastTranscoder{}}
			channel, caps := testChannel(), fmp4Caps
			if mode == "copy preferred" {
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/live.m3u8" {
						fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\npart.ts\n")
						return
					}
					w.Header().Set("Content-Type", "video/mp2t")
					fmt.Fprint(w, "direct fallback")
				}))
				defer up.Close()
				opts.HTTPClient = up.Client()
				channel.Kind, channel.StreamURL, caps = "iptv", up.URL+"/live.m3u8", core.ClientCaps{}
			}
			s := testService(t, opts)
			c, err := s.SaveChannel(t.Context(), channel)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := &broadcast{ctx: ctx, cancel: cancel, segment: 2 * time.Second, providerBacked: true, renditions: map[string]*broadcastRendition{}}
			h := &stagedChannel{s: s, c: c, now: start, b: b}
			if len(c.Items) > 0 {
				h.tag = s.programmePolicy(t.Context(), Programme{Item: c.Items[0]})
			}
			index := &stagedIndex{name: "converted"}
			index.run(h.tag, 0, h.now, 3, 720)
			r := h.rendition("converted", 720, index)
			key := broadcastKey{channelID: h.c.ID}
			s.broadcasts.mu.Lock()
			s.broadcasts.outputs = map[broadcastKey]*broadcast{key: h.b}
			s.broadcasts.mu.Unlock()
			attach := func(id string) *session {
				ss := h.viewer(id, r, caps)
				ss.ctx, ss.cancel = context.WithCancel(t.Context())
				ss.info.StartedAt = h.now
				if mode == "polling line" {
					ss.info.Channel.SourceID = "provider"
				}
				ss.broadcast.registry = &s.broadcasts
				h.s.mu.Lock()
				h.s.sessions[id] = ss
				h.s.mu.Unlock()
				return ss
			}
			paused := attach("paused")
			var watching *session
			if mode == "shares with a watcher" {
				watching = attach("watching")
			}
			piece := func(ss *session, n int, want string) {
				t.Helper()
				w := httptest.NewRecorder()
				h.s.ServeRelaySegment(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/relay/0", nil), ss.info.ID, n, &ss.user)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
					t.Fatalf("%s media = %d %q", ss.info.ID, w.Code, w.Body.String())
				}
			}
			list := func() string {
				t.Helper()
				w := httptest.NewRecorder()
				h.s.ServePlaylist(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/index.m3u8", nil), paused.info.ID, &paused.user)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTINF:") {
					t.Fatalf("paused media playlist = %d %q", w.Code, w.Body.String())
				}
				return w.Body.String()
			}
			initial := list()
			converted := "converted m4s"
			if mode == "copy preferred" {
				converted = "converted ts"
			}
			piece(paused, 0, converted)
			if mode == "copy preferred" {
				// The converted play already crossed a handoff before it
				// went silent. Copy must begin at the next discontinuity.
				index.run(h.tag, 3, h.now.Add(6*time.Second), 3, 720)
				before := list()
				if number, ok := effectiveDiscontinuity(before, 3); !ok || number != 1 {
					t.Fatalf("converted handoff did not publish discontinuity 1: %s", before)
				}
				piece(paused, 3, converted)
			}
			for second := 10; second <= 300; second += 10 {
				elapsed.Store(int64(time.Duration(second) * time.Second))
				if watching != nil {
					piece(watching, 0, "converted m4s")
				}
				if strings.HasPrefix(mode, "polling") {
					list()
				}
				s.expireSessions()
				if second == 40 && mode == "killed app" {
					break
				}
			}
			var wantViewers int
			if strings.HasPrefix(mode, "polling") || watching != nil {
				wantViewers = 1
			}
			b.mu.Lock()
			closed, viewers := b.closed, b.viewers
			b.mu.Unlock()
			if closed != (wantViewers == 0) || viewers != wantViewers {
				t.Fatalf("old converted output: closed=%t, viewers=%d", closed, viewers)
			}
			if watching != nil {
				piece(watching, 0, "converted m4s")
				return
			}
			if strings.HasPrefix(mode, "polling") {
				last := paused.lastDeliveryStart.Load()
				init := httptest.NewRecorder()
				s.ServeResource(init, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/resource/init.mp4", nil), paused.info.ID, "init.mp4", &paused.user)
				if init.Code != http.StatusOK || paused.lastDeliveryStart.Load() != last {
					t.Fatalf("ordinary init changed media delivery activity, status %d", init.Code)
				}
				wanted := need{encoder: true}
				if mode == "polling line" {
					wanted = need{account: "provider"}
				}
				if !s.endLongestPaused(t.Context(), wanted, false) || s.broadcasts.running(key) != nil {
					t.Fatal("the polling viewer kept its output when a press needed it")
				}
				return
			}
			if mode == "copy preferred" {
				piece(paused, 0, "direct fallback")
				checkResumePlaylist(t, list(), 6, 1, true, "")
				tl := paused.owned.tl
				tl.mu.Lock()
				moved := *tl.window[0]
				moved.seq++
				moved.start += moved.dur
				moved.disc = false
				tl.window, tl.nextSeq = []*ownedSegment{&moved}, moved.seq+1
				tl.mu.Unlock()
				checkResumePlaylist(t, list(), 7, 2, false, "")
				elapsed.Add(int64(31 * time.Second))
				s.expireSessions()
				checkResumePlaylist(t, list(), 8, 2, true, "")
				if !strings.Contains(list(), "relay/8.ts") {
					t.Fatal("second resume did not publish copied TS")
				}
				return
			}
			if mode != "init first" {
				return
			}
			// A different TV opened this channel meanwhile. The resumed
			// viewer can join its encoder and see the live picture.
			offerOutput := func() (*broadcast, *stagedIndex) {
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				picture, format := s.libraryPictureFor(key, false)
				picture.grant.Release()
				step := picture.ladder().step(paused.caps)
				id := fmt.Sprintf("channel-%s-%d-%d", h.c.ID, step.height, step.kbps)
				fresh := &broadcast{ctx: ctx, cancel: cancel, logger: s.logger(), picture: picture, format: format,
					segment: 2 * time.Second, providerBacked: true, renditions: map[string]*broadcastRendition{}}
				next := &stagedIndex{name: "live edge"}
				next.run(h.tag, 0, s.clockNow(), 3, 720)
				h.b = fresh
				h.rendition(id, step.height, next)
				s.broadcasts.mu.Lock()
				s.broadcasts.outputs[key] = fresh
				s.broadcasts.mu.Unlock()
				return fresh, next
			}
			fresh, next := offerOutput()
			limited := paused.user
			limited.StreamLimit = 1
			s.mu.Lock()
			s.sessions["occupied"] = &session{info: SessionInfo{ID: "occupied", UserID: limited.ID}, ready: true}
			s.mu.Unlock()
			init := httptest.NewRecorder()
			s.ServeResource(init, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/resource/init.mp4", nil), paused.info.ID, "init.mp4", &limited)
			if init.Code != http.StatusTooManyRequests || fresh.viewers != 0 {
				t.Fatalf("old init bypassed admission: status=%d, viewers=%d", init.Code, fresh.viewers)
			}
			if err := s.Stop(t.Context(), "occupied", &limited); err != nil {
				t.Fatal(err)
			}
			init = httptest.NewRecorder()
			s.ServeResource(init, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/resource/init.mp4", nil), paused.info.ID, "init.mp4", &paused.user)
			if init.Code != http.StatusOK || !strings.Contains(init.Body.String(), "live edge init") {
				t.Fatalf("init-first resume = %d %q", init.Code, init.Body.String())
			}
			for n := range 3 {
				piece(paused, n, fmt.Sprintf("live edge m4s %d", n))
			}
			if resumed := list(); resumed == initial || !strings.Contains(resumed, "relay/3.m4s") ||
				!strings.Contains(resumed, "#EXT-X-DISCONTINUITY\n") || !strings.Contains(resumed, "resource/init-2.mp4") {
				t.Fatalf("playlist did not advance beyond the retained pieces: %s", resumed)
			}
			checkResumePlaylist(t, list(), 3, 0, true, "init-2.mp4")
			next.publish(h.tag, next.segments[0].Generation, 3, s.clockNow().Add(6*time.Second), 1)
			next.segments = next.segments[1:]
			checkResumePlaylist(t, list(), 4, 1, false, "init-2.mp4")
			elapsed.Add(int64(31 * time.Second))
			s.expireSessions()
			newest, _ := offerOutput()
			checkResumePlaylist(t, list(), 7, 1, true, "init-3.mp4")
			if err := s.Stop(t.Context(), paused.info.ID, &limited); err != nil {
				t.Fatal(err)
			}
			if newest.viewers != 0 || fresh.viewers != 0 {
				t.Fatalf("stopped play left %d/%d viewers", newest.viewers, fresh.viewers)
			}
		})
	}
}

func checkResumePlaylist(t *testing.T, body string, seq, discontinuity int, tag bool, init string) {
	t.Helper()
	number, found := effectiveDiscontinuity(body, seq)
	want := discontinuity
	if tag {
		want++
	}
	if !strings.Contains(body, fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d\n", seq)) ||
		!strings.Contains(body, fmt.Sprintf("#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", discontinuity)) ||
		(tag && !strings.Contains(body, "#EXT-X-DISCONTINUITY\n")) || !strings.Contains(body, init) ||
		!found || number != want {
		t.Fatalf("bad resumed playlist at %d, discontinuity sequence %d + tag %t: %s", seq, discontinuity, tag, body)
	}
}

func effectiveDiscontinuity(body string, seq int) (int, bool) {
	var number, count int
	for line := range strings.Lines(body) {
		line = strings.TrimSpace(line)
		if first, ok := strings.CutPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"); ok {
			number, _ = strconv.Atoi(first)
		} else if start, ok := strings.CutPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"); ok {
			count, _ = strconv.Atoi(start)
		} else if line == "#EXT-X-DISCONTINUITY" {
			count++
		} else if line != "" && !strings.HasPrefix(line, "#") {
			if number == seq {
				return count, true
			}
			number++
		}
	}
	return 0, false
}

type pauseBroadcastTranscoder struct{ fakeTranscoder }

var _ transcode.ContinuousRunner = (*pauseBroadcastTranscoder)(nil)

func TestWakingLivePlayDoesNotQueueAgainstPollingViewer(t *testing.T) {
	var elapsed atomic.Int64
	var admissions atomic.Int32
	start := time.Now()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.m3u8", "/b.m3u8":
			base := strings.TrimSuffix(r.URL.Path, ".m3u8")
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n%s.ts\n#EXTINF:2,\n%s-next.ts\n", base, base)
		case "/a.ts", "/b.ts", "/a-next.ts", "/b-next.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			fmt.Fprint(w, r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client(), Now: func() time.Time { return start.Add(time.Duration(elapsed.Load())) },
		ConfirmAdmission: func(_ context.Context, u *core.User, _ bool, _ time.Time) (*core.User, error) {
			admissions.Add(1)
			return u, nil
		},
	})
	const account = "limited"
	if _, err := s.ImportSource(t.Context(), Source{ID: account, Name: "One line", MaxConnections: 1, SlotWaitSeconds: 10,
		Playlist: "#EXTM3U\n#EXTINF:-1,A\n" + up.URL + "/a.m3u8\n#EXTINF:-1,B\n" + up.URL + "/b.m3u8\n"}); err != nil {
		t.Fatal(err)
	}
	channels, err := s.Channels(t.Context())
	if err != nil || len(channels) != 2 {
		t.Fatalf("channels = %d, %v", len(channels), err)
	}
	u := &core.User{ID: 1, IsOwner: true}
	list := func(ctx context.Context, id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/index.m3u8", nil), id, u)
		return w
	}
	media := func(id string, n int) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeRelaySegment(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/relay/%d.ts", n), nil), id, n, u)
		return w
	}
	tune := func(c Channel) string {
		t.Helper()
		info, err := s.Tune(t.Context(), u, c.ID, core.ClientCaps{ClientID: c.ID, Protocol: "xtream"})
		if err != nil {
			t.Fatal(err)
		}
		if w := media(info.ID, 0); w.Code != http.StatusOK {
			t.Fatalf("%s did not produce media: %d %q", c.Name, w.Code, w.Body.String())
		}
		return info.ID
	}
	a := tune(channels[0])
	elapsed.Add(int64(31 * time.Second))
	s.expireSessions()
	s.mu.Lock()
	retained := s.sessions[a] != nil && s.sessions[a].parked()
	s.mu.Unlock()
	if !retained {
		t.Fatal("first play did not park")
	}
	b := tune(channels[1])
	for range 15 {
		elapsed.Add(int64(4 * time.Second))
		if w := list(t.Context(), b); w.Code != http.StatusOK {
			t.Fatalf("polling viewer lost its list: %d", w.Code)
		}
		s.expireSessions()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	result := make(chan *httptest.ResponseRecorder, 1)
	before := admissions.Load()
	go func() { result <- list(ctx, a) }()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.expireSessions()
		select {
		case w := <-result:
			if w.Code < 400 {
				t.Errorf("wake got the only occupied line: %d", w.Code)
			}
			if n := admissions.Load() - before; n != 1 {
				t.Errorf("wake made %d admission attempts, want 1", n)
			}
			if piece := media(b, 1); piece.Code != http.StatusOK || !strings.HasSuffix(piece.Body.String(), "-next.ts") {
				t.Fatalf("polling viewer lost its line: %d %q", piece.Code, piece.Body.String())
			}
			return
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("wake did not answer")
		}
	}
}

func TestParkedAddressDoesNotSpendAnotherPresssEnding(t *testing.T) {
	for _, n := range []need{{account: "provider"}, {encoder: true}, {}} {
		t.Run(fmt.Sprintf("account=%s/encoder=%t", n.account, n.encoder), func(t *testing.T) {
			now := time.Now()
			s := testService(t, Options{Now: func() time.Time { return now }})
			caps := core.ClientCaps{Protocol: "xtream", App: "same-login", ClientIP: "192.0.2.5"}
			attach := func(id string, at time.Time) *session {
				ss := &session{
					info: SessionInfo{ID: id, UserID: 1, Channel: Channel{ID: id, SourceID: "provider", Kind: "iptv"}},
					caps: caps, ready: true, readyAt: at, pressed: at,
				}
				if n.encoder {
					ctx, cancel := context.WithCancel(t.Context())
					ss.broadcast = &broadcastLease{broadcast: &broadcast{ctx: ctx, cancel: cancel}}
				}
				s.mu.Lock()
				s.sessions[id] = ss
				s.mu.Unlock()
				return ss
			}
			parked := attach("first", now.Add(-6*time.Minute))
			parked.paused.parked.Store(&parkedLive{expires: parked.pressed.Add(core.PausedSessionRetention)})
			parked.paused.yielded.Store(true)
			left := attach("second", now.Add(-15*time.Second))
			if !n.ofViewer() {
				left.mediaStarted, left.last = true, now.Add(-time.Minute)
				left.paused.asked.Store(now.UnixNano())
				wake := context.WithValue(t.Context(), liveWakeKey{}, true)
				if s.makeRoom(wake, n) {
					t.Fatal("wake reclaimed somebody else's polling play")
				}
				s.mu.Lock()
				kept := s.sessions[left.info.ID] == left
				s.mu.Unlock()
				if !kept {
					t.Fatal("paused viewer lost the address while another play woke")
				}
			}
			left.signs.left.Store(left.pressed.UnixNano())
			tx := &deviceSwitch{s: s, id: "third", userID: 1, caps: caps, pressed: now}
			ctx := context.WithValue(t.Context(), deviceSwitchKey{}, tx)
			if !tx.endLeftFor(ctx, n) {
				t.Fatal("the third press was refused despite a left channel")
			}
			s.mu.Lock()
			kept := s.sessions[parked.info.ID]
			ended := s.sessions[left.info.ID]
			s.mu.Unlock()
			if kept != parked || ended != nil {
				t.Fatal("the third press spent its ending on an address that held nothing")
			}
			usage, err := s.LiveUsage(ctx)
			if err != nil || usage.Sessions != 0 || s.readinessWatched(parked.info.Channel.ID) || s.sourceInUse("provider", now) {
				t.Fatalf("parked address reported as active: %+v, %v", usage, err)
			}
		})
	}
}

// oneStream is a limit of one stream in all, for channels and films alike.
type oneStream struct {
	*fakePlayback
	mu       sync.Mutex
	taken    string
	draining atomic.Bool
}

func (o *oneStream) Draining() bool { return o.draining.Load() }

func (o *oneStream) BeginChannel(_ *core.User, _ core.ClientCaps, id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.draining.Load() || o.taken != "" && o.taken != id {
		return core.ErrStreamLimit
	}
	o.taken = id
	return nil
}

func (o *oneStream) EndChannel(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.taken == id {
		o.taken = ""
	}
}

// A paused player asks for its playlist and for nothing else. It keeps its channel
// for as long as nobody else needs the place, and is the first to give way then.
func TestAPausedChannelGivesWay(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "#EXTM3U\n#EXTINF:4,\npart.ts\n") }))
	defer up.Close()
	for _, limit := range []string{"Silo before first piece", "one connection at the provider", "one connection, Silo reports", "one connection, the app reports", "one stream on the server", "one stream for the viewer"} {
		t.Run(limit, func(t *testing.T) {
			report := func(string, string) {} // Vela says what it does all the time
			var passed atomic.Int64
			start := time.Now()
			o := Options{HTTPClient: up.Client(), Now: func() time.Time { return start.Add(time.Duration(passed.Load())) }}
			connections, viewer := 0, &core.User{ID: 1}
			restarting := func(bool) {}         // Ether waits for its restart
			film := func() error { return nil } // somebody starts a film
			switch limit {
			case "Silo before first piece", "one connection at the provider", "one connection, Silo reports", "one connection, the app reports":
				connections = 1
			case "one stream for the viewer":
				viewer.StreamLimit = 1
				fallthrough // playback counts the viewer's streams as well as the server's
			case "one stream on the server":
				server := &oneStream{fakePlayback: &fakePlayback{}}
				o.Playback = server
				restarting = server.draining.Store
				film = func() error { return server.BeginChannel(nil, core.ClientCaps{}, "film") }
			}
			s := testService(t, o)
			if _, err := s.ImportSource(t.Context(), Source{ID: "provider", Name: "Provider", MaxConnections: connections,
				Playlist: "#EXTM3U\n#EXTINF:-1,One\n" + up.URL + "/one.m3u8\n#EXTINF:-1,Two\n" + up.URL + "/two.m3u8\n"}); err != nil {
				t.Fatal(err)
			}
			channels, err := s.Channels(t.Context())
			if err != nil || len(channels) != 2 {
				t.Fatalf("%d channels, %v", len(channels), err)
			}
			tune := func(device string, channel int) (string, error) {
				caps := core.ClientCaps{ClientID: device}
				if limit == "one connection, Silo reports" || limit == "Silo before first piece" {
					caps.Protocol = "silo"
				}
				info, err := s.Tune(t.Context(), viewer, channels[channel].ID, caps)
				return info.ID, err
			}
			piece := func(id string) error {
				ss, err := s.getSession(t.Context(), id, viewer)
				if err != nil {
					return err
				}
				s.touchMedia(ss)
				_, err = s.getSession(t.Context(), id, viewer)
				return err
			}
			pause := func(id string, d time.Duration) {
				for at := time.Duration(0); at < d; at += 4 * time.Second {
					passed.Add(int64(4 * time.Second))
					if limit != "one connection, Silo reports" {
						s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil), id, viewer)
					}
					report(id, "paused")
					s.expireSessions()
				}
			}
			if limit == "one connection, the app reports" || limit == "one connection, Silo reports" {
				report = func(id, state string) {
					_ = s.TouchLiveSession(core.WithVelaLivePlayback(t.Context(), core.VelaLivePlayback{State: state}), viewer, id)
				}
			}
			watch := func(device string, channel int) string {
				t.Helper()
				id, err := tune(device, channel)
				if err != nil {
					t.Fatalf("%s: %v", device, err)
				}
				if err := piece(id); err != nil {
					t.Fatal(err)
				}
				return id
			}

			if limit == "Silo before first piece" {
				id, err := tune("first", 0)
				if err != nil {
					t.Fatal(err)
				}
				for seq := uint64(1); seq <= 12; seq++ {
					passed.Add(int64(10 * time.Second))
					s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil), id, viewer)
					ctx := core.WithLiveApp(t.Context(), "silo")
					err = s.TouchLiveSession(core.WithVelaLivePlayback(ctx, core.VelaLivePlayback{State: "paused", Sequence: seq}), viewer, id)
					if seq <= 3 && err != nil {
						t.Fatal(err)
					}
					s.expireSessions()
				}
				if _, err = s.getSession(t.Context(), id, viewer); err == nil {
					t.Fatal("pause without a piece held the only line")
				}
				watch("second", 1)
				return
			}
			first := watch("first", 0)
			pause(first, 20*time.Second)
			if _, err := tune("second", 1); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("somebody took the place of a viewer who got a picture 20 seconds ago: %v", err)
			}
			pause(first, 5*time.Minute)
			if err := piece(first); err != nil {
				t.Fatalf("a pause of five minutes ended the channel: %v", err)
			}
			if _, err := tune("second", 1); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("somebody took the place of a viewer who plays on: %v", err)
			}

			if limit == "one connection, the app reports" || limit == "one connection, Silo reports" {
				// It plays, and its next piece is slow to come.
				for range 15 {
					passed.Add(int64(4 * time.Second))
					report(first, "playing")
					s.expireSessions()
				}
				if _, err := tune("second", 1); !errors.Is(err, core.ErrStreamLimit) {
					t.Fatalf("somebody took the place of an app that says it plays: %v", err)
				}
			}

			pause(first, time.Minute)
			restarting(true)
			if err := piece(first); err != nil {
				t.Fatalf("playing on just before a restart ended the channel: %v", err)
			}
			restarting(false)
			pause(first, time.Minute)
			second := watch("second", 1)
			if err := piece(first); err == nil {
				t.Error("the paused channel took its place back from somebody who watches")
			}
			if err := piece(second); err != nil {
				t.Errorf("the second viewer lost the channel: %v", err)
			}

			if connections == 1 {
				// Two on one channel share its connection. While one watches, the
				// other one's end would free nothing.
				third := watch("third", 1)
				for range 15 {
					pause(second, 4*time.Second)
					if err := piece(third); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := tune("fourth", 0); !errors.Is(err, core.ErrStreamLimit) {
					t.Errorf("somebody took the connection of a viewer who watches: %v", err)
				}
				if err := piece(second); err != nil {
					t.Errorf("a pause ended for a connection that did not get free: %v", err)
				}
				for range 15 {
					pause(second, 4*time.Second)
					pause(third, 4*time.Second)
				}
				fourth := watch("fourth", 0)

				// Its provider falls silent. The reconnect screen keeps the
				// channel, but not from somebody who needs the connection.
				ss, err := s.getSession(t.Context(), fourth, viewer)
				if err != nil {
					t.Fatal(err)
				}
				tl := newOwnedTimeline("silent", s.o.Logger, o.Now, 0, nil)
				tl.recoverySince = o.Now()
				ss.mu.Lock()
				ss.owned = &ownedLease{tl: tl, release: ss.owned.close}
				ss.mu.Unlock()
				passed.Add(int64(8 * time.Second))
				if _, err := tune("fifth", 1); !errors.Is(err, core.ErrStreamLimit) {
					t.Errorf("somebody took the connection after 8 seconds of silence: %v", err)
				}
				if s.makeRoom(t.Context(), need{account: "provider"}) {
					t.Error("another channel's recovery took the connection")
				}
				passed.Add(int64(4 * time.Second))
				if err := piece(fourth); err != nil {
					t.Errorf("a silent channel ended although nobody needs its place: %v", err)
				}
				watch("fifth", 1)
				return
			}

			pause(second, time.Minute)
			if err := film(); err != nil {
				t.Errorf("a paused channel kept a film from starting: %v", err)
			}
		})
	}
}
