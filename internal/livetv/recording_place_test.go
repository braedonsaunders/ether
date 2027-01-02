package livetv

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

// recordsNow starts a recording of a channel and returns once something of it is written.
func recordsNow(t *testing.T, s *Service, name string, due ...func(job string)) (written func() int64, session func() string) {
	t.Helper()
	now := time.Now()
	job, err := s.recorder.store.ScheduleOnce(t.Context(), 1, dvr.Programme{ID: "p-" + name, ChannelID: strictChannel(t, s, name), Start: now.Add(-time.Second), End: now.Add(10 * time.Minute), Title: name}, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.recorder.Wake()
	written = func() int64 {
		rec, err := s.recorder.store.RecordingForJob(context.Background(), job.ID)
		if err != nil {
			return 0
		}
		return rec.SizeBytes
	}
	session = func() string {
		s.recorder.mu.Lock()
		defer s.recorder.mu.Unlock()
		if r := s.recorder.active[job.ID]; r != nil {
			if id := r.session.Load(); id != nil {
				return *id
			}
		}
		return ""
	}
	for _, do := range due {
		do(job.ID)
	}
	waitFor(t, "the recording begins", func() bool { return written() > 0 })
	return written, session
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for until := time.Now().Add(time.Minute); !done(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("not within a minute:", what)
		}
	}
}

// A running recording keeps its line, whoever presses, with whatever app, and whoever
// presses is told why. A free line is used, and the recorded channel needs none.
func TestARunningRecordingKeepsItsLine(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	for _, tc := range []struct {
		name         string
		lines, known int
		says         int // the answer of a full provider
		records      []string
		press        string
		limit        int // streams its viewer may have
		app          core.Protocol
		plays        bool
	}{
		{name: "one of one", lines: 1, known: 1, records: []string{"C1"}, press: "C2", app: "plex"},
		{name: "one of one that nobody stated", lines: 1, says: 458, records: []string{"C1"}, press: "C2", app: "plex"},
		{name: "one of one, an app that plays a list", lines: 1, known: 1, records: []string{"C1"}, press: "C2", app: "m3u"},
		{name: "two of two", lines: 2, known: 2, records: []string{"C1", "C3"}, press: "C2", app: "plex"},
		{name: "another line is free", lines: 2, known: 2, records: []string{"C1"}, press: "C2", app: "plex", plays: true},
		{name: "the channel that is recorded", lines: 1, known: 1, records: []string{"C1"}, press: "C1", app: "plex", plays: true},
		{name: "its viewer has no more streams", lines: 2, known: 2, records: []string{"C1"}, press: "C2", limit: 1, app: "plex"},
		{name: "its viewer has no more streams, an app that plays a list", lines: 2, known: 2, records: []string{"C1"}, press: "C2", limit: 1, app: "m3u"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newStrictProvider(t, stream, tc.lines, cmp.Or(tc.says, http.StatusForbidden), 0)
			dir := t.TempDir()
			o := media
			owner := &core.User{ID: 1, IsOwner: true, StreamLimit: tc.limit}
			o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
			o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
			s := strictService(t, o, p, tc.known, false)
			if tc.known == 0 { // a refusal of a channel that never played can have other reasons
				c, err := s.Channel(t.Context(), strictChannel(t, s, tc.press))
				if err == nil {
					err = normalizeStreamSources(&c)
				}
				if err != nil {
					t.Fatal(err)
				}
				s.recordSourceHealth(c.ID, c.StreamSources[0], nil, true)
			}
			var written []func() int64
			var sessions []func() string
			var before []string
			for _, name := range tc.records {
				w, id := recordsNow(t, s, name)
				written, sessions, before = append(written, w), append(sessions, id), append(before, id())
			}
			if tc.known == 1 {
				for _, channel := range []string{"C1", "C2"} {
					if !s.KeepsLiveInput(t.Context(), strictChannel(t, s, channel)) {
						t.Fatalf("%s bypasses the server holding the recording's only line", channel)
					}
				}
			}
			caps := strictCaps
			if tc.app != "plex" {
				caps = iptvCaps(tc.app, tc.press)
			}
			people := 1
			if tc.press == tc.records[0] {
				people = 3
			}
			for n := range people {
				if tc.app == "plex" {
					caps.ClientID = "tv-" + string(rune('a'+n))
				}
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				info, err := s.Tune(ctx, owner, strictChannel(t, s, tc.press), caps)
				cancel()
				if tc.plays != (err == nil) {
					t.Fatalf("pressed: %v", err)
				}
				if err == nil {
					defer s.Stop(context.Background(), info.ID, owner)
				} else if want := map[bool]string{true: "stream", false: "line"}[tc.limit > 0]; !strings.Contains(err.Error(), "a running recording has the "+want) {
					t.Fatalf("the viewer isn't told of the recording: %v", err)
				}
			}
			for i, name := range tc.records {
				size := written[i]()
				waitFor(t, name+" is still recorded", func() bool { return written[i]() > size })
				if got := sessions[i](); got != before[i] {
					t.Errorf("the recording of %s was interrupted", name)
				}
			}
			if p.mu.Lock(); p.asked["/1.ts"] != 1 {
				t.Errorf("the recorded channel was opened %d times", p.asked["/1.ts"])
			}
			p.mu.Unlock()
		})
	}
}

// The provider ends the stream of a recording, or sends nothing for a while. Whoever
// presses then doesn't get its line: the recording goes on once the provider is back.
func TestARecordingKeepsItsLineOverABreak(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	for _, tc := range []struct{ name, does string }{{"ended", "gone"}, {"silent", "mute"}, {"its session is gone", "end"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newStrictProvider(t, stream, 1, http.StatusForbidden, 0)
			var away atomic.Bool
			p.act = func(path string, _ int) string {
				switch {
				case path != "/1.ts" || !away.Load():
					return ""
				case tc.does == "mute":
					return "mute"
				}
				return "cut"
			}
			dir := t.TempDir()
			o := media
			owner := &core.User{ID: 1, IsOwner: true}
			o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
			o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
			s := strictService(t, o, p, 1, false)
			written, recording := recordsNow(t, s, "C1")
			id := recording()
			away.Store(true)
			if tc.does == "mute" {
				waitFor(t, "the provider is silent", func() bool {
					return s.sessionHas(id, func(ss *session) bool { return ss.owned != nil && ss.owned.tl.silentFor() >= iptvStartMax })
				})
			} else {
				waitFor(t, "the recording has lost its stream", func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.asked["/1.ts"] > 1 })
				if tc.does == "end" {
					if err := s.Stop(t.Context(), id, owner); err != nil {
						t.Fatal(err)
					}
					waitFor(t, "the recording has lost its session", func() bool { return recording() != id })
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			if info, err := s.Tune(ctx, owner, strictChannel(t, s, "C2"), strictCaps); err == nil {
				s.Stop(context.Background(), info.ID, owner)
				t.Error("somebody else got its line")
			} else if !strings.Contains(err.Error(), "a running recording has the line") {
				t.Errorf("the viewer isn't told of the recording: %v", err)
			}
			size := written()
			away.Store(false)
			waitFor(t, "the recording goes on", func() bool { return written() > size })
		})
	}
}

// A recording that has to open its channel again counts the hole that leaves, once.
func TestARecordingThatOpensItsChannelAgainCountsOneGap(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	p := newStrictProvider(t, stream, 1, http.StatusForbidden, 0)
	dir := t.TempDir()
	owner := &core.User{ID: 1, IsOwner: true}
	media.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	media.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := strictService(t, media, p, 1, false)
	watching, err := s.Tune(t.Context(), owner, strictChannel(t, s, "C1"), strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	defer playsList(t.Context(), s, watching.ID, owner.ID)()
	written, recording := recordsNow(t, s, "C1")
	id, size := recording(), written()
	if err := s.Stop(t.Context(), id, owner); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the recording opens the channel again", func() bool { now := recording(); return now != "" && now != id })
	waitFor(t, "the recording goes on", func() bool { return written() > size })
	s.recorder.mu.Lock()
	var job string
	for id := range s.recorder.active {
		job = id
	}
	s.recorder.mu.Unlock()
	rec, err := s.recorder.store.RecordingForJob(t.Context(), job)
	if err != nil || rec.Gaps > 1 {
		t.Errorf("one hole, and the recording counts %d (%v)", rec.Gaps, err)
	}
	if asked, _ := p.count("/1.ts"); asked != 1 {
		t.Errorf("the provider was asked %d times", asked)
	}
}

// A viewer may have one stream, and records the channel they watch: that is one stream. It
// is shared once, whichever of the two came first, and stays with the one that goes on.
func TestARecordingAndItsViewerShareOnePlace(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	for _, app := range []core.Protocol{"plex", "jellyfin", "vela", "xtream", "m3u"} {
		for _, first := range []string{"recording", "viewer"} {
			t.Run(string(app)+", first the "+first, func(t *testing.T) {
				t.Parallel()
				p := newStrictProvider(t, stream, 3, http.StatusForbidden, 0)
				dir := t.TempDir()
				o := media
				o.Playback = &oneStream{fakePlayback: &fakePlayback{}}
				owner := &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
				o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
				o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
				s := strictService(t, o, p, 3, false)
				press := func(television, name string) (string, error) {
					caps := strictCaps
					caps.Protocol, caps.ClientID = app, television
					if lookAlike(caps) {
						caps = iptvCaps(app, name)
						caps.ClientIP = television
					}
					info, err := s.Tune(t.Context(), owner, strictChannel(t, s, name), caps)
					return info.ID, err
				}
				var watching string
				var stop func()
				watch := func(television string) {
					t.Helper()
					id, err := press(television, "C1")
					if err != nil {
						t.Fatalf("the channel that is recorded: %v", err)
					}
					if stop != nil {
						stop()
					}
					watching, stop = id, playsList(t.Context(), s, id, owner.ID)
				}
				if first == "viewer" {
					watch("one")
				}
				written, recording := recordsNow(t, s, "C1")
				goesOn := func(when string) {
					t.Helper()
					size := written()
					waitFor(t, "the recording goes on, "+when, func() bool { return written() > size })
				}
				if first == "viewer" {
					if !s.sessionHas(watching, func(*session) bool { return true }) {
						t.Fatal("the recording ended the channel of its viewer")
					}
				} else {
					watch("one")
				}
				id := recording()
				if !lookAlike(core.ClientCaps{Protocol: app}) {
					watch("one") // the app opens it again before it has closed the first one
				}
				if _, err := press("two", "C1"); !errors.Is(err, core.ErrStreamLimit) {
					t.Errorf("a second television: %v", err)
				}
				if !s.sessionHas(watching, func(*session) bool { return true }) {
					t.Error("the first television lost the channel")
				}
				goesOn("two televisions")
				stop()
				if err := s.Stop(t.Context(), watching, owner); err != nil {
					t.Error(err)
				}
				if _, err := press("one", "C2"); !errors.Is(err, core.ErrStreamLimit) || !strings.Contains(err.Error(), "a running recording has the stream") {
					t.Errorf("another channel: %v", err)
				}
				goesOn("the viewer has stopped")
				watch("two")
				if got := recording(); got != id {
					t.Error("the recording was interrupted")
				}
				var job string
				s.recorder.mu.Lock()
				for id, r := range s.recorder.active {
					job = id
					r.requestStop()
				}
				s.recorder.mu.Unlock()
				// Its session goes first. It has ended when the recording says so.
				waitFor(t, "the recording ends", func() bool {
					j, err := s.recorder.store.Job(t.Context(), job)
					return err == nil && j.Status != dvr.JobRecording
				})
				if !s.sessionHas(watching, func(*session) bool { return true }) {
					t.Error("the end of the recording ended the channel of its viewer")
				}
				if app != "plex" {
					// Another television gets nothing for as long as this one plays.
					if _, err := press("three", "C2"); !errors.Is(err, core.ErrStreamLimit) {
						t.Errorf("a second channel after the recording: %v", err)
					}
				}
				stop()
				if err := s.Stop(t.Context(), watching, owner); err != nil {
					t.Error(err)
				}
				if _, err := press("three", "C2"); err != nil {
					t.Errorf("the place is still taken after both have ended: %v", err)
				}
				if asked, _ := p.count("/1.ts"); asked > 1 {
					t.Errorf("the recorded channel was opened %d times", asked)
				}
			})
		}
	}
}

// A recording of another channel falls due while its viewer has the only stream they may
// have. Nobody who watches is ended: it begins once the place is free.
func TestARecordingWaitsForItsViewer(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	p := newStrictProvider(t, stream, 3, http.StatusForbidden, 0)
	dir := t.TempDir()
	o := media
	o.Playback = &oneStream{fakePlayback: &fakePlayback{}}
	owner := &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := strictService(t, o, p, 3, false)
	info, err := s.Tune(t.Context(), owner, strictChannel(t, s, "C2"), strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	stop := playsList(t.Context(), s, info.ID, owner.ID)
	written, _ := recordsNow(t, s, "C1", func(job string) {
		waitFor(t, "the list says why it is late", func() bool {
			got, err := s.recorder.store.Job(t.Context(), job)
			return err == nil && got.Reason != ""
		})
		if !s.sessionHas(info.ID, func(*session) bool { return true }) {
			t.Error("the recording ended the channel of its viewer")
		}
		stop()
		if err := s.Stop(t.Context(), info.ID, owner); err != nil {
			t.Error(err)
		}
	})
	if written() == 0 {
		t.Error("nothing recorded")
	}
}

// The input of a recording is silent and a second one is opened beside it. A press doesn't
// take that: the recording goes on with it, without a gap.
func TestARecordingKeepsTheLineItGoesOnWith(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	p := newStrictProvider(t, stream, 2, http.StatusForbidden, 0)
	var silent, second atomic.Bool
	p.act = func(path string, n int) string {
		if path == "/1.ts" && silent.Load() && (n == 1 || !second.Load()) {
			return "mute"
		}
		return ""
	}
	dir := t.TempDir()
	o := media
	owner := &core.User{ID: 1, IsOwner: true}
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := strictService(t, o, p, 2, false)
	written, recording := recordsNow(t, s, "C1")
	id := recording()
	silent.Store(true)
	waitFor(t, "a second input", func() bool { asked, _ := p.count("/1.ts"); return asked == 2 })
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	go func() {
		sleepCtx(ctx, 2*time.Second)
		second.Store(true)
	}()
	if info, err := s.Tune(ctx, owner, strictChannel(t, s, "C2"), strictCaps); err == nil {
		s.Stop(context.Background(), info.ID, owner)
	} else if !strings.Contains(err.Error(), "a running recording has the line") {
		t.Errorf("the viewer isn't told of the recording: %v", err)
	}
	if asked, ended := p.count("/1.ts"); asked != 2 || ended > 1 {
		t.Errorf("the press took it: the recorded channel was opened %d times and ended %d times", asked, ended)
	}
	size := written()
	waitFor(t, "the recording goes on", func() bool { return written() > size })
	if asked, _ := p.count("/1.ts"); asked != 2 || recording() != id {
		t.Errorf("the recorded channel was opened %d times", asked)
	}
}

// One television watches through two recordings of its channel, one after the other. The
// second shares the place of its viewer as the first did.
func TestTheNextRecordingSharesThePlaceToo(t *testing.T) {
	media, stream := strictMedia(t)
	mockDVRFreeSpace(t)
	dir := t.TempDir()
	o := media
	o.Playback = &oneStream{fakePlayback: &fakePlayback{}}
	owner := &core.User{ID: 1, IsOwner: true, StreamLimit: 1}
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	o.InputUser = func(context.Context) (*core.User, error) { return owner, nil }
	s := strictService(t, o, newStrictProvider(t, stream, 1, http.StatusForbidden, 0), 1, false)
	info, err := s.Tune(t.Context(), owner, strictChannel(t, s, "C1"), strictCaps)
	if err != nil {
		t.Fatal(err)
	}
	defer playsList(t.Context(), s, info.ID, owner.ID)()
	for _, part := range []string{"one", "two"} {
		now := time.Now()
		job, err := s.recorder.store.ScheduleOnce(t.Context(), 1, dvr.Programme{ID: part, ChannelID: strictChannel(t, s, "C1"), Start: now.Add(-time.Second), End: now.Add(10 * time.Minute), Title: part}, 0, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		s.recorder.Wake()
		waitFor(t, "the recording of part "+part, func() bool {
			rec, err := s.recorder.store.RecordingForJob(context.Background(), job.ID)
			return err == nil && rec.SizeBytes > 0
		})
		s.recorder.mu.Lock()
		for _, r := range s.recorder.active {
			r.requestStop()
		}
		s.recorder.mu.Unlock()
		waitFor(t, "its end", func() bool { s.recorder.mu.Lock(); defer s.recorder.mu.Unlock(); return len(s.recorder.active) == 0 })
	}
}
