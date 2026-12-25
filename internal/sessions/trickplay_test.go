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
	"testing"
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
	return core.TrickplayState{SampleJPEG: p.jpeg, Reach: 10 * time.Minute}, true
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
	if offer, err := b.SessionTrickplayOffer(t.Context(), access, "s"); err != nil || !offer.OnDemand || offer.Reach != 10*time.Minute || len(provider.ensured) != 0 {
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
	case <-time.After(time.Second):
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
