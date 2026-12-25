package sessions

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// startRule counts how often it is asked, and refuses once it is told to.
type startRule struct {
	asked  int
	refuse bool
}

func (r *startRule) allowed(context.Context, *core.Viewer, *core.Title) error {
	r.asked++
	if r.refuse {
		return core.ErrNotFound
	}
	return nil
}

// Each start asks once whether the rules allow it, before anything is prepared. What plays
// already goes on, a page of details starts nothing, and a request that opened the title
// for this viewer is not asked again.
func TestStartAllowed(t *testing.T) {
	ctx := t.Context()
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 9}
	find := func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}
	rule, trailers := &startRule{}, 0
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: events, Playback: pb, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
		CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: find, MediaLookup: find, CurrentMediaLookup: find, StartAllowed: rule.allowed,
		PreviewSource: func(context.Context, *core.Viewer, *core.Title, string) (PreviewSource, error) {
			trailers++
			return PreviewSource{}, core.ErrNotAvailable
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	lazy, err := NewLazyStreams(store.OpenTest(t), b, "stremio", &fakeLazyGrants{}, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	plan := func(item core.RatingKey) frontend.PlanRequest {
		return frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "stremio", Item: item, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}}
	}
	open := func(path string) int {
		out, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Range", "bytes=0-2")
		lazy.ServeHTTP(out, r)
		return out.Code
	}
	opened, err := lazy.Issue(ctx, "account-credential-secret", plan(core.MovieKey(1)))
	if err != nil {
		t.Fatal(err)
	}
	unopened, err := lazy.Issue(ctx, "account-credential-secret", plan(core.MovieKey(2)))
	if err != nil {
		t.Fatal(err)
	}
	if code := open(opened); code != http.StatusOK {
		t.Fatal("the link does not play:", code)
	}

	rule.refuse, rule.asked = true, 0
	prepared := pb.prepares
	if code := open(opened); code != http.StatusOK || rule.asked != 0 {
		t.Errorf("what plays: %d, asked %d times", code, rule.asked)
	}
	for name, start := range map[string]func() error{
		"a plan": func() error { _, err := b.Plan(ctx, plan(core.MovieKey(3))); return err },
		"a link": func() error {
			_, err := lazy.Issue(ctx, "account-credential-secret", plan(core.MovieKey(3)))
			return err
		},
		"a trailer": func() error {
			_, err := b.TrailerPreview(ctx, PreviewRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Protocol: "vela", Item: core.MovieKey(3), IdempotencyKey: "one"})
			return err
		},
	} {
		rule.asked = 0
		if err := start(); !errors.Is(err, core.ErrNotFound) || rule.asked != 1 {
			t.Errorf("%s: %v, asked %d times", name, err, rule.asked)
		}
	}
	if code := open(unopened); code != http.StatusNotFound {
		t.Error("a link from before:", code)
	}
	if pb.prepares != prepared || trailers != 0 {
		t.Errorf("prepared %d and %d trailers", pb.prepares-prepared, trailers)
	}

	rule.asked = 0
	if _, err := b.DetailPlan(ctx, plan(core.MovieKey(3))); errors.Is(err, core.ErrNotFound) || rule.asked != 0 {
		t.Errorf("details: %v, asked %d times", err, rule.asked)
	}
	admitted := core.WithTitleAdmissions(ctx)
	core.AdmitTitle(admitted, &core.Viewer{ID: 1}, core.MovieKey(3))
	if _, err := b.Plan(admitted, plan(core.MovieKey(3))); err != nil || rule.asked != 0 {
		t.Errorf("opened by this request: %v, asked %d times", err, rule.asked)
	}
	other := plan(core.MovieKey(3))
	other.Viewer = &core.Viewer{ID: 2}
	if _, err := b.Plan(admitted, other); !errors.Is(err, core.ErrNotFound) {
		t.Error("opened for somebody else:", err)
	}
	if _, err := b.Plan(admitted, plan(core.MovieKey(4))); !errors.Is(err, core.ErrNotFound) {
		t.Error("another title was opened:", err)
	}
}

// The menu of a disc is a start, and what is chosen in it is not.
func TestStartAllowedForDisc(t *testing.T) {
	b, _ := newTestDiscBroker(t, core.MediaInfo{Container: "mpegts", Duration: time.Minute,
		Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}, false)
	rule := &startRule{}
	b.deps.StartAllowed = rule.allowed
	req := frontend.PlanRequest{Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Item: core.MovieKey(1), Caps: testDiscClientCaps()}
	opened, err := b.OpenDisc(t.Context(), t.Context(), req, "topMenu")
	if err != nil || rule.asked != 1 {
		t.Fatalf("%v, asked %d times", err, rule.asked)
	}
	defer opened.Close()
	rule.refuse, rule.asked = true, 0
	playlist := 100
	if _, err := opened.Plan(t.Context(), disc.PlaybackTarget{Playlist: &playlist}, req.Intent); err != nil || rule.asked != 0 {
		t.Errorf("a choice in the menu: %v, asked %d times", err, rule.asked)
	}
	if _, err := b.OpenDisc(t.Context(), t.Context(), req, "topMenu"); !errors.Is(err, core.ErrNotFound) {
		t.Error("the menu:", err)
	}
}

// One request asks once, however many steps its start has, and the next one asks anew.
func TestStartAsksOnceInOneRequest(t *testing.T) {
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	find := func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}
	rule, db := &startRule{}, store.OpenTest(t)
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: events, Playback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 9}, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
		CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		DB: db, VersionIDKey: testVersionKey, Lookup: find, MediaLookup: find, StartAllowed: rule.allowed})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	lazy, err := NewLazyStreams(store.OpenTest(t), b, "stremio", &fakeLazyGrants{}, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	offers, err := NewSourceOffers(db, b, "silo")
	if err != nil {
		t.Fatal(err)
	}
	discs, _ := newTestDiscBroker(t, core.MediaInfo{Container: "mpegts", Duration: time.Minute,
		Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}, false)
	discs.deps.StartAllowed = rule.allowed
	viewer, tv, play := &core.Viewer{ID: 1}, core.Device{ID: "tv"}, frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}
	var links []string
	for _, id := range []int64{1, 2} {
		link, err := lazy.Issue(t.Context(), "account-credential-secret", frontend.PlanRequest{Viewer: viewer, Device: tv, Protocol: "stremio", Item: core.MovieKey(id), Intent: play})
		if err != nil {
			t.Fatal(err)
		}
		links = append(links, link)
	}
	scope := frontend.VersionScope{Viewer: viewer, Device: tv, Protocol: "silo"}
	detail := seedLegacySiloDetailSource(t, db, scope, core.MovieKey(1), "release", "revision", time.Now().Add(time.Hour))
	offer, err := offers.Issue(t.Context(), scope, frontend.SourceOfferTarget{Item: core.MovieKey(1), DetailSource: detail, ETag: "revision"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		start func(ctx context.Context, n int) error
	}{
		{"a link", func(ctx context.Context, n int) error {
			out, r := httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, links[n], nil)
			lazy.ServeHTTP(out, r)
			if out.Code != http.StatusOK {
				return core.ErrNotFound
			}
			return nil
		}},
		{"Silo", func(ctx context.Context, _ int) error {
			if _, err := offers.Resolve(ctx, scope, offer.ID); err != nil {
				return err
			}
			if _, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: tv, Protocol: "silo", Item: core.MovieKey(1), Intent: play}); err != nil {
				return err
			}
			_, err := offers.Resolve(ctx, scope, offer.ID)
			return err
		}},
		{"the menu of a disc", func(ctx context.Context, _ int) error {
			req := frontend.PlanRequest{Protocol: "vela", Viewer: viewer, Device: tv, Item: core.MovieKey(1), Caps: testDiscClientCaps()}
			if err := discs.AuthorizeDiscStart(ctx, req); err != nil {
				return err
			}
			// The menu is prepared after the answer, for this request still.
			opened, err := discs.OpenDisc(context.WithoutCancel(ctx), t.Context(), req, "topMenu")
			if err == nil {
				opened.Close()
			}
			return err
		}},
	} {
		rule.refuse, rule.asked = false, 0
		if err := tc.start(core.WithTitleAdmissions(t.Context()), 0); err != nil || rule.asked != 1 {
			t.Errorf("%s: %v, asked %d times", tc.name, err, rule.asked)
		}
		rule.refuse, rule.asked = true, 0
		if err := tc.start(core.WithTitleAdmissions(t.Context()), 1); !errors.Is(err, core.ErrNotFound) || rule.asked != 1 {
			t.Errorf("%s, the next request: %v, asked %d times", tc.name, err, rule.asked)
		}
	}
}

// The menu of a disc asks as a plan does: details that are missing are fetched, the
// question names the app, and a disc that was opened ahead is asked for too.
func TestDiscAsksAsAPlanDoes(t *testing.T) {
	b, _ := newTestDiscBroker(t, core.MediaInfo{Container: "mpegts", Duration: time.Minute,
		Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}, false)
	unknown := func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
		return nil, core.ErrNotFound
	}
	b.deps.MediaLookup, b.deps.CurrentMediaLookup = unknown, unknown // they read what is stored
	refuse, apps := false, map[string]int{}
	b.deps.StartAllowed = func(ctx context.Context, _ *core.Viewer, _ *core.Title) error {
		if apps[core.LiveApp(ctx)]++; refuse {
			return core.ErrNotFound
		}
		return nil
	}
	req := frontend.PlanRequest{Protocol: "vela", Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "tv"}, Item: core.MovieKey(1), Caps: testDiscClientCaps()}
	if err := b.AuthorizeDiscStart(t.Context(), req); err != nil {
		t.Error("details are missing:", err)
	}
	opened, err := b.OpenDisc(t.Context(), t.Context(), req, "topMenu")
	if err != nil {
		t.Fatal(err)
	}
	opened.Close()
	if len(apps) != 1 || apps["vela"] != 2 {
		t.Errorf("asked for %v", apps)
	}
	for _, refuse = range []bool{false, true} {
		media := &trackedDiscMedia{}
		b.discPrewarms[1] = &discPrewarm{request: copyRequest(req), start: "topMenu", source: frontend.DiscSource{Binding: disc.Binding{Source: media, Close: func() { _ = media.Close() }}}}
		opened, err := b.OpenDisc(t.Context(), t.Context(), req, "topMenu")
		if refuse != errors.Is(err, core.ErrNotFound) || refuse && media.closes != 1 || !refuse && (err != nil || opened.Source != media) {
			t.Errorf("opened ahead, refused %t: %v, closed %d times", refuse, err, media.closes)
		}
	}
}
