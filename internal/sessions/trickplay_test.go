package sessions

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/trickplay"
)

type memTrickplay struct {
	ensured  []core.TrickplaySource
	canceled []string
	frames   map[string][]byte
	interval time.Duration
	width    int
	closed   bool
}

func (m *memTrickplay) EnsureTrickplay(_ context.Context, src core.TrickplaySource) {
	m.ensured = append(m.ensured, src)
}
func (m *memTrickplay) TrickplayAvailable(id string) bool  { _, ok := m.frames[id]; return ok }
func (m *memTrickplay) TrickplayBIF(string) ([]byte, bool) { return nil, false }
func (m *memTrickplay) TrickplayFrame(id string, _ time.Duration) ([]byte, bool) {
	frame, ok := m.frames[id]
	return frame, ok && len(frame) > 0
}
func (m *memTrickplay) SetTrickplayFallback(string, []byte) {}
func (m *memTrickplay) CancelTrickplay(id string)           { m.canceled = append(m.canceled, id) }
func (m *memTrickplay) PreviewInterval() time.Duration      { return m.interval }
func (m *memTrickplay) PreviewWidth() int                   { return m.width }
func (m *memTrickplay) Close() error {
	m.closed = true
	return nil
}

type pendingSheetTrickplay struct {
	memTrickplay
	jpeg       []byte
	reads      int
	emptyFirst bool
}

func (p *pendingSheetTrickplay) TrickplayEnabled() bool                                 { return true }
func (p *pendingSheetTrickplay) RequestTrickplay(context.Context, core.TrickplaySource) {}
func (p *pendingSheetTrickplay) TrickplayState(string, time.Duration) (core.TrickplayState, bool) {
	return core.TrickplayState{SampleJPEG: p.jpeg}, true
}

func (p *pendingSheetTrickplay) TrickplaySheetSnapshot(_ string, _ time.Duration, _, count int) (core.TrickplaySheetSnapshot, bool) {
	p.reads++
	if p.reads == 1 {
		return core.TrickplaySheetSnapshot{State: core.TrickplayState{Generating: !p.emptyFirst}}, false
	}
	cells := make([][]byte, count)
	for index := range cells {
		cells[index] = p.jpeg
	}
	return core.TrickplaySheetSnapshot{State: core.TrickplayState{SampleJPEG: p.jpeg}, Cells: cells, Drawn: true}, true
}

func TestFindroidColdSheetRespondsWithRequestedTile(t *testing.T) {
	key := core.RatingKey(5)
	viewer := &core.Viewer{ID: 7}
	device := core.Device{ID: "phone", Client: "Findroid"}
	provider := &pendingSheetTrickplay{jpeg: tinyJPEG(t)}
	play := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "avc-dts"}}, Info: core.MediaInfo{
		Duration: time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}, {Type: "audio", Codec: "dts"}},
	}}
	b := &Broker{
		deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Trickplay: provider,
			Playback:     &fakePlayback{sessions: map[string]*core.PlaySession{"play": play}},
			ActiveViewer: func(context.Context, int64) (*core.Viewer, error) { return viewer, nil },
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: key}, nil
			}, Now: time.Now,
		},
		sessions: map[string]*brokerSession{"s": {
			public: frontend.Session{ID: "s", ViewerID: viewer.ID, Item: key, Protocol: "jellyfin", Device: device}, playID: play.ID,
		}},
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "jellyfin"}
	for _, tc := range []struct {
		name       string
		emptyFirst bool
		requests   int
	}{
		{name: "wait for the first attempt", requests: 1},
		{name: "retry a completed empty attempt", emptyFirst: true, requests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider.emptyFirst, provider.reads, provider.ensured = tc.emptyFirst, 0, nil
			body, err := b.TrickplaySheet(t.Context(), access, key, 2)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := jpeg.Decode(bytes.NewReader(body)); err != nil {
				t.Fatal(err)
			}
			if len(provider.ensured) != tc.requests {
				t.Fatalf("requested %d windows, want %d", len(provider.ensured), tc.requests)
			}
			for _, src := range provider.ensured {
				if *src.Request != (core.TrickplayRequest{Start: 2000 * time.Second, Slots: 100, EarlyFrame: true}) {
					t.Fatalf("thumbnail generation should request only the requested far sheet: %+v", src.Request)
				}
			}
		})
	}
}

// A sheet has its missing thumbnails made, except for a reader who wants only
// what is there. That one costs the title's source nothing.
func TestSessionSheetWithoutARequest(t *testing.T) {
	viewer := &core.Viewer{ID: 7}
	device := core.Device{ID: "phone"}
	provider := &pendingSheetTrickplay{jpeg: tinyJPEG(t)}
	provider.interval, provider.width = 10*time.Second, 8
	play := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "film"}}, Info: core.MediaInfo{
		Duration: time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}},
	}}
	b := &Broker{
		deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Trickplay: provider,
			Playback:     &fakePlayback{sessions: map[string]*core.PlaySession{"play": play}},
			ActiveViewer: func(context.Context, int64) (*core.Viewer, error) { return viewer, nil },
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: 5}, nil
			}, Now: time.Now,
		},
		sessions: map[string]*brokerSession{"s": {
			public: frontend.Session{ID: "s", ViewerID: viewer.ID, Item: 5, Protocol: "vela", Device: device}, playID: play.ID, grant: "grant",
		}},
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "vela"}
	pointed := func(at time.Duration) []core.TrickplayRequest {
		return []core.TrickplayRequest{{Start: at * time.Second, Slots: 1, Pointed: true}, {Start: 200 * time.Second, Slots: 10, Pointed: true}}
	}
	for _, c := range []struct {
		name    string
		empty   bool
		made    bool
		slot    int
		err     error
		windows []core.TrickplayRequest
	}{
		{"nothing there", true, false, -1, core.ErrNotAvailable, []core.TrickplayRequest{{Start: 200 * time.Second, Slots: 10}}},
		{"nothing there, only what is", true, true, 25, core.ErrNotFound, nil},
		{"some there", false, false, -1, nil, []core.TrickplayRequest{{Start: 200 * time.Second, Slots: 10}}},
		{"some there, only what is", false, true, -1, nil, nil},
		{"somebody points at the first", true, false, 20, core.ErrNotAvailable, pointed(200)},
		{"somebody points at the last", true, false, 29, core.ErrNotAvailable, pointed(290)},
		{"a place before the sheet", true, false, 19, core.ErrNotAvailable, []core.TrickplayRequest{{Start: 200 * time.Second, Slots: 10}}},
		{"a place after the sheet", true, false, 30, core.ErrNotAvailable, []core.TrickplayRequest{{Start: 200 * time.Second, Slots: 10}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			provider.ensured, provider.reads = nil, 1
			if c.empty {
				provider.reads = 0
			}
			sheet, err := b.SessionTrickplaySheet(t.Context(), access, "s", 8, 2, c.made, c.slot, nil)
			if !errors.Is(err, c.err) || err == nil && len(sheet.Body) == 0 {
				t.Fatalf("%d bytes, %v, want %v", len(sheet.Body), err, c.err)
			}
			var windows []core.TrickplayRequest
			for _, src := range provider.ensured {
				windows = append(windows, *src.Request)
			}
			if !slices.Equal(windows, c.windows) {
				t.Fatalf("asked for %+v, want %+v", windows, c.windows)
			}
		})
	}
	provider.ensured = nil
	if offer, err := b.SessionTrickplayOffer(t.Context(), access, "s"); err != nil || !offer.OnDemand || len(provider.ensured) != 0 {
		t.Fatalf("offer %+v, %v, %d windows", offer, err, len(provider.ensured))
	}
}

type storedSheetTrickplay struct {
	pendingSheetTrickplay
	index string
}

func (p *storedSheetTrickplay) StoredTrickplayIndex(core.TrickplaySource) string { return p.index }

// Which index a client that reads one gets is decided once for a playback. The
// sheets and the places in them are the same ones whatever was decided, and
// when a stored index turns up or goes away later.
func TestStoredIndexLeavesTheSheets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index-sd.bif")
	if err := os.WriteFile(path, []byte("index"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, later := range map[string]string{path: "", "": path} {
		viewer, device := &core.Viewer{ID: 7}, core.Device{ID: "phone"}
		provider := &storedSheetTrickplay{pendingSheetTrickplay: pendingSheetTrickplay{jpeg: tinyJPEG(t), reads: 1}, index: name}
		provider.interval, provider.width = 10*time.Second, 8
		play := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "film"}}, Info: core.MediaInfo{
			Duration: time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}},
		}}
		b := &Broker{
			deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Trickplay: provider,
				Playback:     &fakePlayback{sessions: map[string]*core.PlaySession{"play": play}},
				ActiveViewer: func(context.Context, int64) (*core.Viewer, error) { return viewer, nil },
				Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: 5}, nil
				}, Now: time.Now,
			},
			sessions: map[string]*brokerSession{"s": {
				public: frontend.Session{ID: "s", ViewerID: viewer.ID, Item: 5, Protocol: "vela", Device: device}, playID: play.ID, grant: "grant",
			}},
		}
		access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "vela"}
		for _, index := range []string{name, later, name} {
			provider.index, provider.ensured = index, nil
			file, err := b.SourceStoredTrickplay(play)
			if err != nil || (file != nil) != (name != "") {
				t.Fatalf("began with %q, now %q: stored index %v, %v", name, index, file != nil, err)
			}
			if file != nil {
				_ = file.Close()
			}
			offer, err := b.SessionTrickplayOffer(t.Context(), access, "s")
			if err != nil || offer.Interval != 10*time.Second || offer.Columns != 5 || offer.Rows != 2 || offer.Count != 360 || !offer.OnDemand {
				t.Fatalf("began with %q, now %q: offer %+v, %v", name, index, offer, err)
			}
			if _, err := b.SessionTrickplaySheet(t.Context(), access, "s", 8, 2, false, 25, nil); err != nil {
				t.Fatal(err)
			}
			if len(provider.ensured) != 2 || provider.ensured[0].Request.Start != 250*time.Second || provider.ensured[1].Request.Start != 200*time.Second || provider.ensured[1].Request.Slots != 10 {
				t.Fatalf("began with %q, now %q: asked for %+v", name, index, provider.ensured)
			}
		}
	}
}

func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 4))
	img.Set(0, 0, color.RGBA{R: 20, G: 40, B: 60, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBorrowedTrickplayRevalidatesBeforeTiles(t *testing.T) {
	frame := tinyJPEG(t)
	provider := &memTrickplay{frames: map[string][]byte{logicalPreviewKey("rel-1"): frame}, interval: 10 * time.Second, width: 8}
	item := core.RatingKey(5)
	viewer := &core.Viewer{ID: 7}
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	play := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "rel-1"}}, Info: core.MediaInfo{Duration: 15 * time.Second}}
	b := &Broker{
		deps: BrokerDeps{SurfacePolicy: testSessionPolicy,
			Trickplay: provider,
			Playback:  &fakePlayback{sessions: map[string]*core.PlaySession{"play": play}},
			ActiveViewer: func(context.Context, int64) (*core.Viewer, error) {
				return viewer, nil
			},
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: item}, nil
			},
			Now: func() time.Time { return now },
		},
		sessions: map[string]*brokerSession{
			"s": {public: frontend.Session{ID: "s", Protocol: "jellyfin", ViewerID: 7, Device: core.Device{ID: "dev"}, Item: item, StartedAt: now}, playID: "play", exactRelease: "rel-1"},
		},
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "dev"}, Protocol: "jellyfin"}
	offer, ok := b.TrickplayOffer(context.Background(), access, item)
	if !ok || offer.Width != 8 || offer.Height != 4 || offer.Columns != 5 || offer.Rows != 2 || offer.Count != 2 || offer.Interval != 10*time.Second {
		t.Fatalf("%+v %v", offer, ok)
	}
	sheet, err := b.TrickplaySheet(context.Background(), access, item, 0)
	if err != nil || len(sheet) == 0 {
		t.Fatal(err, len(sheet))
	}
	if _, err := jpeg.Decode(bytes.NewReader(sheet)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.TrickplaySheet(context.Background(), access, item, 1); err == nil {
		t.Fatal("sheet past the thumbnail count")
	}
	if _, ok := b.TrickplayOffer(context.Background(), frontend.SessionAccess{Viewer: &core.Viewer{ID: 9}, Device: access.Device, Protocol: access.Protocol}, item); ok {
		t.Fatal("other viewer received tiles")
	}
	b.sessions["s"].exactRelease = "other"
	if _, ok := b.TrickplayOffer(context.Background(), access, item); ok {
		t.Fatal("stale release received tiles")
	}
	b.sessions["s"].exactRelease = ""
	b.sessions["s"].versionHandle = "version"
	if _, ok := b.TrickplayOffer(context.Background(), access, item); ok {
		t.Fatal("unpinned version received tiles")
	}
	b.sessions["s"].versionHandle = ""
	b.sessions["s"].exactRelease = "rel-1"
	b.sessions["s"].sourcePinned = true
	b.sessions["s"].sourceETag = "src-current"
	if _, ok := b.TrickplayOffer(context.Background(), access, item); ok {
		t.Fatal("stale source generation received tiles")
	}
	b.ensureTrickplay(context.Background(), b.sessions["s"], time.Second)
	if len(provider.ensured) != 0 {
		t.Fatal("stale generation started thumbnail work")
	}
	b.sessions["s"].sourcePinned = false
	b.ensureTrickplay(context.Background(), b.sessions["s"], 5*time.Second)
	if len(provider.ensured) != 1 || provider.ensured[0].ReleaseID != logicalPreviewKey("rel-1") || provider.ensured[0].InputURL == "" {
		t.Fatal(provider.ensured)
	}
	if provider.closed {
		t.Fatal("broker closed the shared provider")
	}
}

func TestBrokerDoesNotCancelSharedTrickplay(t *testing.T) {
	provider := &memTrickplay{frames: map[string][]byte{logicalPreviewKey("rel-1"): tinyJPEG(t)}}
	item := core.RatingKey(5)
	viewer := &core.Viewer{ID: 7}
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	play := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "rel-1"}}, Info: core.MediaInfo{Duration: 15 * time.Second}}
	b := &Broker{
		deps: BrokerDeps{SurfacePolicy: testSessionPolicy,
			Trickplay: provider,
			Playback:  &fakePlayback{sessions: map[string]*core.PlaySession{"play": play, "plex": {ID: "plex", Resolution: &core.Resolution{Release: core.Release{ID: "rel-1"}}}}},
			ActiveViewer: func(context.Context, int64) (*core.Viewer, error) {
				return viewer, nil
			},
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: item}, nil
			},
			Now: func() time.Time { return now },
		},
		sessions: map[string]*brokerSession{
			"s": {public: frontend.Session{ID: "s", Protocol: "jellyfin", ViewerID: 7, Device: core.Device{ID: "dev"}, Item: item, StartedAt: now}, playID: "play", exactRelease: "rel-1"},
		},
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "dev"}, Protocol: "jellyfin"}
	if _, ok := b.TrickplayOffer(context.Background(), access, item); !ok {
		t.Fatal("offer")
	}
	b.ensureTrickplay(context.Background(), b.sessions["s"], time.Second)
	delete(b.sessions, "s")
	if len(provider.canceled) != 0 || provider.closed {
		t.Fatal("broker canceled or closed the shared provider", provider.canceled, provider.closed)
	}
}

func TestBrokerTrickplayLeasesReleaseAndFenceLateEnsure(t *testing.T) {
	ctx := context.Background()
	raw := &memTrickplay{}
	owner := trickplay.New(raw)
	defer owner.Close()
	provider := owner.Borrow()
	play := &fakePlayback{sessions: map[string]*core.PlaySession{"play": {ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "rel-1"}}}}}
	active := func(context.Context, int64) (*core.Viewer, error) { return &core.Viewer{ID: 7}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Playback: play, Trickplay: provider, ActiveViewer: active, Events: events, Progress: &fakeProgress{}, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
		return &core.Title{}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(ctx)
	s := &brokerSession{public: frontend.Session{ID: "s", ViewerID: 7}, playID: "play"}
	b.sessions["s"] = s
	plex, err := provider.(core.TrickplayLeaser).AcquireTrickplay(ctx, core.TrickplaySource{ReleaseID: logicalPreviewKey("rel-1"), InputURL: "plex"})
	if err != nil {
		t.Fatal(err)
	}
	b.ensureTrickplay(ctx, s, time.Second)
	// A source change must acquire the replacement before retiring the old hold.
	play.mu.Lock()
	play.sessions["play"] = &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "rel-2"}}}
	play.mu.Unlock()
	b.ensureTrickplay(ctx, s, time.Second)
	if len(raw.canceled) != 0 {
		t.Fatal("swap canceled Plex")
	}
	if err := b.stopLocked(ctx, s); err != nil {
		t.Fatal(err)
	}
	if len(raw.canceled) != 1 || raw.canceled[0] != logicalPreviewKey("rel-2") {
		t.Fatal("stop failed to release current lease", raw.canceled)
	}
	n := len(raw.ensured)
	b.ensureTrickplay(ctx, s, time.Second)
	if len(raw.ensured) != n {
		t.Fatal("late Ensure resurrected stopped session")
	}
	plex.Release(true)
	if len(raw.canceled) != 2 || raw.canceled[1] != logicalPreviewKey("rel-1") {
		t.Fatal("old release leaked", raw.canceled)
	}
	if raw.closed {
		t.Fatal("broker closed owner")
	}
}

// The filesystem revision seam blocks before Stat. Stop must not wait for it.
type blockedRevisionSource struct {
	core.MediaSource
	entered, unblock chan struct{}
}

func (*blockedRevisionSource) ReleaseID() string     { return "rel-1" }
func (s *blockedRevisionSource) LocalFile() *os.File { close(s.entered); <-s.unblock; return nil }
func TestTrickplayBlockedRevisionDoesNotBlockStop(t *testing.T) {
	ctx := context.Background()
	src := &blockedRevisionSource{entered: make(chan struct{}), unblock: make(chan struct{})}
	raw := &memTrickplay{}
	owner := trickplay.New(raw)
	defer owner.Close()
	play := &fakePlayback{sessions: map[string]*core.PlaySession{"play": {ID: "play", Source: src, Resolution: &core.Resolution{Release: core.Release{ID: "rel-1"}}}}}
	events := NewEventBus(nil, func(context.Context, int64) (*core.Viewer, error) { return &core.Viewer{ID: 7}, nil })
	defer events.Close()
	s := &brokerSession{public: frontend.Session{ID: "s", ViewerID: 7}, playID: "play", sourcePinned: true, sourceETag: "expected"}
	b := &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Trickplay: owner.Borrow(), Playback: play, Now: time.Now, Events: events}, sessions: map[string]*brokerSession{"s": s}, retired: make(map[string]retiredSession), owners: NewPlaybackOwners(), bindings: NewBindingTable[frontend.PlayIntent]()}
	ensured := make(chan struct{})
	go func() { b.ensureTrickplay(ctx, s, time.Second); close(ensured) }()
	<-src.entered
	stopped := make(chan error, 1)
	go func() { stopped <- b.stopLocked(ctx, s) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(mustCome):
		close(src.unblock)
		<-ensured
		t.Fatal("Stop waited for filesystem revision")
	}
	close(src.unblock)
	<-ensured
	if len(raw.ensured) != 0 {
		t.Fatal("blocked revision published after stop")
	}
}

type aheadTrickplay struct {
	memTrickplay
	on   bool
	left []string
}

func (m *aheadTrickplay) TrickplayAhead() bool           { return m.on }
func (m *aheadTrickplay) LeaveTrickplayAhead(key string) { m.left = append(m.left, key) }

type localPreviewPlayback struct {
	*fakePlayback
	local context.Context
}

func (p localPreviewPlayback) LocalPreviewLifetime(string) context.Context { return p.local }

// A provider that makes previews ahead of time hears where each viewer is and
// when the last one leaves, for every protocol. With that off it hears nothing.
func TestTimelineFollowsPlayForPreviewsAhead(t *testing.T) {
	for _, protocol := range []frontend.Protocol{"plex", "jellyfin", "vela"} {
		t.Run(string(protocol), func(t *testing.T) {
			ctx := t.Context()
			raw := &aheadTrickplay{}
			owner := trickplay.New(raw)
			defer owner.Close()
			source := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "rel-1"}}}
			play := localPreviewPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{"play": source}}}
			active := func(context.Context, int64) (*core.Viewer, error) { return &core.Viewer{ID: 7}, nil }
			events := NewEventBus(nil, active)
			defer events.Close()
			s := &brokerSession{public: frontend.Session{ID: "s", ViewerID: 7, Protocol: protocol}, playID: "play"}
			b := &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Trickplay: owner.Borrow(), Playback: play, Now: time.Now, Events: events}, sessions: map[string]*brokerSession{"s": s},
				retired: make(map[string]retiredSession), owners: NewPlaybackOwners(), bindings: NewBindingTable[frontend.PlayIntent]()}
			report := func(state string, at time.Duration) {
				b.applyTimelineEffects(ctx, s, &core.Viewer{ID: 7}, frontend.Timeline{State: state, Position: at})
			}
			report("playing", 10*time.Second)
			if len(raw.ensured) != 0 || s.trickplay != nil {
				t.Fatal("followed a play with previews ahead of time off")
			}
			raw.on = true
			report("playing", 20*time.Second)
			report("paused", 30*time.Second)
			if len(raw.ensured) != 2 || raw.ensured[1].AvailableUntil != 30*time.Second || raw.ensured[1].Request != nil ||
				raw.ensured[1].ReleaseID != logicalPreviewKey("rel-1") || !raw.ensured[1].Current() {
				t.Fatalf("reports: %+v", raw.ensured)
			}
			report("stopped", 40*time.Second)
			if len(raw.ensured) != 2 {
				t.Error("followed a play that has stopped")
			}
			if err := b.stopLocked(ctx, s); err != nil {
				t.Fatal(err)
			}
			if raw.ensured[1].Current() {
				t.Error("the source still counts as playing")
			}
			// Plex applies its own idle rule to the frames somebody asked for.
			// Without a "stopped" that never comes.
			if want := map[bool]int{true: 1}; len(raw.canceled) != want[protocol != "plex"] || len(raw.left) != want[protocol == "plex"] {
				t.Errorf("ended %v, left %v", raw.canceled, raw.left)
			}
			s.trickplay = nil
			play.sessions["play"], b.sessions["s"] = source, s
			report("playing", 45*time.Second)
			if len(raw.ensured) != 3 {
				t.Fatal("a new play is not followed")
			}
			play.local = ctx
			b.deps.Playback = play
			report("playing", 50*time.Second)
			if len(raw.ensured) != 3 {
				t.Error("followed a local file")
			}
		})
	}
}

func logicalPreviewKey(id string) string {
	return core.TrickplayCacheKey(&core.PlaySession{Resolution: &core.Resolution{Release: core.Release{ID: id}}})
}

// coarseFirstTrickplay publishes a coarse stand-in before the exact frame.
type coarseFirstTrickplay struct {
	pendingSheetTrickplay
	looks      atomic.Int32
	exactAfter int32
	dropped    bool // nobody makes the frame
}

func (p *coarseFirstTrickplay) TrickplayPending(string, int) bool { return !p.dropped }

func (p *coarseFirstTrickplay) TrickplaySheetSnapshot(string, time.Duration, int, int) (core.TrickplaySheetSnapshot, bool) {
	return core.TrickplaySheetSnapshot{Cells: [][]byte{p.jpeg}, Fallback: p.looks.Add(1) < p.exactAfter, Drawn: true}, true
}

func streamedPreviewBroker(provider core.TrickplayProvider) (*Broker, *core.PlaySession) {
	play := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "streamed"}},
		Info: core.MediaInfo{Duration: time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}}
	return &Broker{deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Trickplay: provider, Now: time.Now,
		Playback: &fakePlayback{sessions: map[string]*core.PlaySession{"play": play}}}}, play
}

func TestStreamedFrameRequestWaitsForExactFrame(t *testing.T) {
	at := 95 * time.Second
	// The server lends its provider, which must not lose the wait.
	lent := &coarseFirstTrickplay{exactAfter: 3}
	owner := trickplay.New(lent)
	defer owner.Close()
	b, play := streamedPreviewBroker(owner.Borrow())
	if !b.SourceTrickplay(t.Context(), play, true, &at) || lent.looks.Load() != 3 {
		t.Errorf("a lent provider: returned after %d looks, want the exact frame at look 3", lent.looks.Load())
	}
	provider := &coarseFirstTrickplay{exactAfter: 3}
	b, play = streamedPreviewBroker(provider)
	if !b.SourceTrickplay(t.Context(), play, true, &at) || provider.looks.Load() != 3 {
		t.Fatalf("returned after %d looks, want the exact frame at look 3", provider.looks.Load())
	}
	// Advertising never waits, and neither does a frame that was dropped from a
	// full queue.
	provider = &coarseFirstTrickplay{exactAfter: 1 << 30, dropped: true}
	b, play = streamedPreviewBroker(provider)
	if !b.SourceTrickplay(t.Context(), play, false, nil) || provider.looks.Load() != 0 {
		t.Fatalf("advertising looked %d times", provider.looks.Load())
	}
	if b.SourceTrickplay(t.Context(), play, true, &at); provider.looks.Load() != 1 {
		t.Fatalf("a dropped frame was looked for %d times", provider.looks.Load())
	}
}

// One playback holds two requests at most, for eight seconds at most, and each
// ends the moment its app closes it.
func TestStreamedFrameRequestsHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, play := streamedPreviewBroker(&coarseFirstTrickplay{exactAfter: 1 << 30})
		at := 95 * time.Second
		began := time.Now()
		ask := func(ctx context.Context) <-chan time.Duration {
			done := make(chan time.Duration, 1)
			go func() {
				b.SourceTrickplay(ctx, play, true, &at)
				done <- time.Since(began)
			}()
			synctest.Wait()
			return done
		}
		closing, closed := context.WithCancel(t.Context())
		first, second := ask(closing), ask(t.Context())
		if took := <-ask(t.Context()); took != 0 {
			t.Errorf("a third request was held for %s", took)
		}
		time.Sleep(time.Second)
		closed()
		if took := <-first; took != time.Second {
			t.Errorf("a request closed after a second ended after %s", took)
		}
		third := ask(t.Context()) // takes the free place
		if took := <-second; took != streamedPreviewWait {
			t.Errorf("the second request was held for %s, want %s", took, streamedPreviewWait)
		}
		if took := <-third; took != time.Second+streamedPreviewWait {
			t.Errorf("the request in the free place ended after %s", took)
		}
		if len(b.previewWaits) != 0 {
			t.Errorf("places left behind: %v", b.previewWaits)
		}
	})
}

type previewProgressPlayback struct {
	*fakePlayback
	input     string
	revision  uint64
	snapshots int
}

func (p *previewProgressPlayback) InputURL(string) string { return p.input }
func (p *previewProgressPlayback) PreviewSourceVersion(string) (string, uint64) {
	return p.input, p.revision
}
func (p *previewProgressPlayback) Session(id string) (*core.PlaySession, bool) {
	p.snapshots++
	return p.fakePlayback.Session(id)
}

func (m *aheadTrickplay) TrickplayAheadFollowing(key, input string, position time.Duration) bool {
	if len(m.ensured) == 0 {
		return false
	}
	last := m.ensured[len(m.ensured)-1]
	return last.ReleaseID == key && last.InputURL == input && last.AvailableUntil == position
}

func TestRepeatedPreviewProgressDoesNotCopyTheIndex(t *testing.T) {
	p := &previewProgressPlayback{
		input: "fixture/first",
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{
			"play": {ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "first"}},
				Info: core.MediaInfo{Duration: time.Hour}},
		}},
	}
	raw := &aheadTrickplay{on: true}
	owner := trickplay.New(raw)
	defer owner.Close()
	s := &brokerSession{public: frontend.Session{ID: "s"}, playID: "play"}
	b := &Broker{deps: BrokerDeps{Playback: p, Trickplay: owner.Borrow()}, sessions: map[string]*brokerSession{"s": s}}
	pos := time.Minute
	report := func(wantCopies, wantReports int) {
		t.Helper()
		p.snapshots = 0
		before := len(raw.ensured)
		b.followTrickplay(t.Context(), s, pos)
		if p.snapshots != wantCopies || len(raw.ensured)-before != wantReports {
			t.Errorf("progress at %v on %s version %d: %d snapshots and %d reports, want %d and %d",
				pos, p.input, p.revision, p.snapshots, len(raw.ensured)-before, wantCopies, wantReports)
		}
	}
	report(1, 1)
	for range 3 {
		report(0, 0)
	}
	pos += time.Second
	report(1, 1)
	report(0, 0)
	p.revision++ // late index on the same playback
	report(1, 1)
	report(0, 0)
	p.input = "fixture/second"
	p.sessions["play"].Resolution = &core.Resolution{Release: core.Release{ID: "second"}}
	report(1, 1)
	report(0, 0)
	raw.ensured = nil // the provider forgot the follow, e.g. after a settings change
	report(1, 1)
}

type ownPreviewPlayback struct {
	*previewProgressPlayback
	local context.Context
}

func (p ownPreviewPlayback) LocalPreviewLifetime(string) context.Context { return p.local }

type ownTrickplay struct {
	aheadTrickplay
	key string
}

func (m *ownTrickplay) TrickplayAheadOwn(string) string { return m.key }

// unreachableFile is a local file on a mount that hangs.
type unreachableFile struct {
	core.MediaSource
	t *testing.T
}

func (s unreachableFile) LocalFile() *os.File {
	s.t.Error("a report of the play looked at the file")
	return nil
}
func (unreachableFile) ReleaseID() string { return "first" }

// A local file is followed with the key that the provider gives, and no report
// touches the file or its path: they would hang with the mount, and the next
// episode with them.
func TestPreviewsAheadFollowOwnFiles(t *testing.T) {
	p := ownPreviewPlayback{&previewProgressPlayback{input: "fixture/first",
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{"play": {ID: "play", Source: unreachableFile{t: t},
			Resolution: &core.Resolution{Release: core.Release{ID: "first"}}, Info: core.MediaInfo{Duration: time.Hour}}}}}, t.Context()}
	raw := &ownTrickplay{aheadTrickplay: aheadTrickplay{on: true}}
	owner := trickplay.New(raw)
	defer owner.Close()
	s := &brokerSession{public: frontend.Session{ID: "s"}, playID: "play", sourcePinned: true, sourceETag: "pinned"}
	b := &Broker{deps: BrokerDeps{Playback: p, Trickplay: owner.Borrow()}, sessions: map[string]*brokerSession{"s": s}}
	b.followTrickplay(t.Context(), s, time.Minute)
	if len(raw.ensured) != 0 {
		t.Fatalf("followed without a key: %+v", raw.ensured)
	}
	raw.key = core.LocalTrickplayCachePrefix + "film"
	for range 2 {
		b.followTrickplay(t.Context(), s, time.Minute)
	}
	if len(raw.ensured) != 1 || raw.ensured[0].ReleaseID != raw.key || raw.ensured[0].LocalLifetime == nil || raw.ensured[0].AvailableUntil != time.Minute || !raw.ensured[0].Current() {
		t.Fatalf("reports: %+v", raw.ensured)
	}
	p.input = "fixture/second"
	if raw.ensured[0].Current() {
		t.Error("the file of an earlier source still counts")
	}
}

type roughSheet struct {
	pendingSheetTrickplay
	drawn bool
}

func (p *roughSheet) TrickplaySheetSnapshot(_ string, _ time.Duration, _, count int) (core.TrickplaySheetSnapshot, bool) {
	cells := make([][]byte, count)
	cells[6] = p.jpeg
	return core.TrickplaySheetSnapshot{State: core.TrickplayState{SampleJPEG: p.jpeg}, Cells: cells, Fallback: true, Drawn: p.drawn}, true
}

// A sheet with only pictures made ahead from a local file answers whoever
// points at one of them or asks for what is there. Anybody else waits for the
// sheet to be made.
func TestSheetOfRoughPictures(t *testing.T) {
	viewer := &core.Viewer{ID: 7}
	device := core.Device{ID: "phone"}
	raw := &roughSheet{pendingSheetTrickplay: pendingSheetTrickplay{jpeg: tinyJPEG(t)}}
	play := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "film"}}, Info: core.MediaInfo{Duration: time.Hour}}
	b := &Broker{
		deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Trickplay: raw, Now: time.Now,
			Playback:     &fakePlayback{sessions: map[string]*core.PlaySession{"play": play}},
			ActiveViewer: func(context.Context, int64) (*core.Viewer, error) { return viewer, nil },
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: 5}, nil
			}},
		sessions: map[string]*brokerSession{"s": {grant: "grant", playID: "play",
			public: frontend.Session{ID: "s", ViewerID: 7, Item: 5, Protocol: "vela", Device: device}}},
	}
	for _, tc := range []struct {
		name  string
		made  bool
		slot  int
		drawn bool
		want  error
	}{
		{"nobody points", false, -1, false, core.ErrNotAvailable},
		{"at another mark", false, 7, false, core.ErrNotAvailable},
		{"at this mark", false, 6, false, nil},
		{"what is there", true, -1, false, nil},
		{"drawn", false, -1, true, nil},
	} {
		raw.drawn = tc.drawn
		_, err := b.SessionTrickplaySheet(t.Context(), frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "vela"}, "s", 0, 0, tc.made, tc.slot, nil)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}

// pointedAtFile hangs in the second look at the file.
type pointedAtFile struct {
	core.MediaSource
	file             *os.File
	looks            atomic.Int32
	entered, release chan struct{}
}

func (*pointedAtFile) ReleaseID() string { return "first" }
func (s *pointedAtFile) LocalFile() *os.File {
	if s.looks.Add(1) == 2 {
		close(s.entered)
		<-s.release
	}
	return s.file
}

// Whoever points looks at the file before the session's holder is taken, never
// with it: a mount that hangs would keep the session from ending, and the
// timeline worker, which serves every viewer, from following it.
func TestPointingLooksAtTheFileWithoutTheHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "film")
	if err := os.WriteFile(path, []byte("film"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	src := &pointedAtFile{file: file, entered: make(chan struct{}), release: make(chan struct{})}
	p := ownPreviewPlayback{&previewProgressPlayback{input: "fixture/first",
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{"play": {ID: "play", Source: src,
			Resolution: &core.Resolution{Release: core.Release{ID: "first"}}, Info: core.MediaInfo{Duration: time.Hour}}}}}, t.Context()}
	raw := &ownTrickplay{aheadTrickplay: aheadTrickplay{on: true}, key: core.LocalTrickplayCachePrefix + "film"}
	owner := trickplay.New(raw)
	defer owner.Close()
	s := &brokerSession{public: frontend.Session{ID: "s"}, playID: "play"}
	b := &Broker{deps: BrokerDeps{Playback: p, Trickplay: owner.Borrow()}, sessions: map[string]*brokerSession{"s": s}}
	pointed := make(chan struct{})
	go func() {
		defer close(pointed)
		b.ensureTrickplay(t.Context(), s, 0, core.TrickplayRequest{Coarse: true})
	}()
	select {
	case <-src.entered:
		t.Error("looked at the file with the holder taken")
	case <-pointed:
	}
	close(src.release)
	<-pointed
	b.followTrickplay(t.Context(), s, time.Minute)
	if len(raw.ensured) != 2 || raw.ensured[0].Request == nil || raw.ensured[1].Request != nil {
		t.Errorf("a pointing and a report: %+v", raw.ensured)
	}
}

// Findroid gets a picture in every cell, never a black one. A rough picture
// stands only in its own cell and in the padding. Without any other the sheet
// has failed, and the app shows artwork.
func TestFindroidSheetKeepsRoughPicturesInPlace(t *testing.T) {
	picture := func(shade uint8) []byte {
		img := image.NewGray(image.Rect(0, 0, core.TrickplayDefaultWidth, core.TrickplayPreviewHeight))
		for i := range img.Pix {
			img.Pix[i] = shade
		}
		var out bytes.Buffer
		if err := jpeg.Encode(&out, img, nil); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	rough, exact := picture(250), picture(120)
	viewer := &core.Viewer{ID: 7}
	device := core.Device{ID: "phone", Client: "Findroid"}
	play := &core.PlaySession{ID: "play", Resolution: &core.Resolution{Release: core.Release{ID: "film"}}, Info: core.MediaInfo{Duration: time.Hour}}
	raw := &findroidRough{pendingSheetTrickplay: pendingSheetTrickplay{jpeg: rough}, exact: exact}
	b := &Broker{
		deps: BrokerDeps{SurfacePolicy: testSessionPolicy, Trickplay: raw, Now: time.Now,
			Playback:     &fakePlayback{sessions: map[string]*core.PlaySession{"play": play}},
			ActiveViewer: func(context.Context, int64) (*core.Viewer, error) { return viewer, nil },
			Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
				return &core.Title{Key: 5}, nil
			}},
		sessions: map[string]*brokerSession{"s": {playID: "play",
			public: frontend.Session{ID: "s", ViewerID: 7, Item: 5, Protocol: "jellyfin", Device: device}}},
	}
	offer := frontend.FindroidSheetOffer(frontend.TrickplayOffer{Width: core.TrickplayDefaultWidth})
	for _, tc := range []struct {
		name     string
		duration time.Duration
		exact    int // the cell of an exact picture
		bright   func(cell int) bool
	}{
		{"one exact picture", time.Hour, 5, func(cell int) bool { return cell == 0 }},
		{"only the padding is missing", 5 * time.Second, -1, func(int) bool { return true }},
		{"nothing for the other moments", time.Hour, -1, nil},
	} {
		play.Info.Duration, raw.at = tc.duration, tc.exact
		body, err := b.TrickplaySheet(t.Context(), frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: "jellyfin"}, 5, 0)
		if tc.bright == nil {
			if !errors.Is(err, frontend.ErrSeekPreviewFailed) {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		sheet, err := jpeg.Decode(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for cell := range offer.Columns * offer.Rows {
			width, height := sheet.Bounds().Dx()/offer.Columns, sheet.Bounds().Dy()/offer.Rows
			shade, _, _, _ := sheet.At(cell%offer.Columns*width+width/2, cell/offer.Columns*height+height/2).RGBA()
			if bright := shade>>8 > 200; bright != tc.bright(cell) || shade>>8 < 60 {
				t.Errorf("%s: cell %d has shade %d", tc.name, cell, shade>>8)
			}
		}
	}
}

type findroidRough struct {
	pendingSheetTrickplay
	exact []byte
	at    int
}

func (p *findroidRough) TrickplaySheetSnapshot(_ string, _ time.Duration, _, count int) (core.TrickplaySheetSnapshot, bool) {
	cells, rough := make([][]byte, count), make([]bool, count)
	cells[0], rough[0] = p.jpeg, true
	if p.at >= 0 {
		cells[p.at] = p.exact
	}
	return core.TrickplaySheetSnapshot{State: core.TrickplayState{SampleJPEG: p.jpeg}, Cells: cells, Rough: rough, Fallback: true, Drawn: true}, true
}
