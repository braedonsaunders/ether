package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
)

// The plan can refuse a picked version after its file opened, for example because the
// device needs a video conversion that is off. Nothing of it played: the title keeps the
// copy that did, and Auto goes on with that one from the saved position.
func TestARefusedPickIsNotRememberedAsTheLastCopy(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("PLAYED", 10_000, time.Minute), mkv("REFUSED", 20_000, time.Minute)}, []string{"PLAYED", "REFUSED"}, withPlaybackDB)
	ctx := t.Context()
	caps := defaultCaps("tv")
	caps.Protocol = "jellyfin"
	slot := core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ"
	last := func(want, selector string) {
		t.Helper()
		h.m.waitResumeSaves()
		if _, rel, sel, ok := h.m.ResumedVersion(ctx, owner, movieKey, caps); !ok || rel.ID != want || sel != selector {
			t.Fatalf("last copy = %q under %q (%t), want %s under %q", rel.ID, sel, ok, want, selector)
		}
		if rp, err := h.m.ResumePoint(ctx, owner.ID, movieKey); err != nil || rp == nil || rp.ReleaseID() != want {
			t.Fatalf("stored copy = %+v, %v; want %s", rp, err, want)
		}
	}
	prepare := func(release string) *core.PlaySession {
		t.Helper()
		ps, err := h.m.PrepareSurface(core.WithPickedVersionSlot(ctx, release, slot), owner, movieKey, caps, release, release != "")
		if err != nil {
			t.Fatal(err)
		}
		return ps
	}
	play := func(release string) string {
		t.Helper()
		ps := prepare(release)
		if !h.m.MarkSurfaceOpened(ps.ID) {
			t.Fatal("the source was not opened")
		}
		// The very next request reads it, before anything is written.
		if rp := h.m.resume.livePoint(owner.ID, movieKey); rp == nil || rp.ReleaseID() != ps.Resolution.Release.ID {
			t.Fatalf("right after the open the last copy is %+v, want %s", rp, ps.Resolution.Release.ID)
		}
		h.m.Stop(ps.ID)
		return ps.Resolution.Release.ID
	}

	if got := play(""); got != "PLAYED" {
		t.Fatalf("Auto played %s", got)
	}
	h.state.set(owner.ID, movieKey, 30*time.Second)
	last("PLAYED", "")

	h.m.Stop(prepare("REFUSED").ID) // the plan refused it
	last("PLAYED", "")
	if got := play(""); got != "PLAYED" {
		t.Fatalf("Auto resumed %s, want the copy that played", got)
	}

	// A pick that does open is the last copy, as before.
	if got := play("REFUSED"); got != "REFUSED" {
		t.Fatalf("the pick played %s", got)
	}
	last("REFUSED", slot)
}

// A play that joins a preparation still running takes its source over without a second
// open, so the copy is remembered at that moment.
func TestAPlayThatJoinsAPreparationIsRemembered(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("PLAYED", 10_000, time.Minute)}, []string{"PLAYED"}, withPlaybackDB)
	h.resolver.started, h.resolver.delay = make(chan struct{}), 300*time.Millisecond
	ctx := t.Context()
	caps := defaultCaps("tv")
	prepared := make(chan error, 1)
	go func() {
		_, err := h.m.PrepareSurface(ctx, owner, movieKey, caps, "", false)
		prepared <- err
	}()
	<-h.resolver.started
	ps, err := h.m.Prepare(ctx, owner, movieKey, caps)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-prepared; err != nil || h.resolver.callCount() != 1 {
		t.Fatalf("preparation = %v after %d searches, want one shared search", err, h.resolver.callCount())
	}
	h.m.waitResumeSaves()
	if rp, err := h.m.ResumePoint(ctx, owner.ID, movieKey); err != nil || rp == nil || rp.ReleaseID() != ps.Resolution.Release.ID {
		t.Fatalf("stored copy = %+v, %v; want the joined play's", rp, err)
	}
}

// One evening on a television whose server converts no video. Auto plays the copy the
// device can show. The viewer stops, picks the disc copy, which the device cannot show and
// which stays refused, and goes back to Auto; the app now names the audio track it played.
func TestAutoPlaysOnAfterARefusedPick(t *testing.T) {
	disc, web := mkv("DISC", 10_000, time.Minute), mkv("WEB", 10_000, time.Minute)
	disc.Codec, web.Codec = "vc1", "hevc"
	h := newHarness(t, []*fakeRelease{disc, web}, []string{"DISC", "WEB"}, withPlaybackDB, func(h *harness, _ *Options) {
		h.cfg.Transcode.VideoTranscoding = "off"
		h.testTranscode = realDecideTranscoder{fakeTranscoder: h.tr, videoOff: true}
	})
	ctx := t.Context()
	active := func(context.Context, int64) (*core.Viewer, error) { v := *owner; return &v, nil }
	events := sessions.NewEventBus(nil, active)
	defer events.Close()
	slot := core.ReleaseVariant{ID: core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUifQ", Release: core.Release{ID: "DISC", Name: "Release.DISC"}}
	b, err := sessions.NewBroker(sessions.BrokerDeps{SurfacePolicy: brokerTestPolicy, DB: h.db, Playback: h.m, Transcoder: h.testTranscode, Progress: h.state, ActiveViewer: active, Events: events, Now: h.clock.Now,
		VideoTranscodingOff: func() bool { return true },
		CanPlay:             func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:        func(*core.Viewer) int { return 0 },
		OnTimeline:          func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
			return h.catalog.Get(ctx, k)
		},
		Variants: func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
			return []core.ReleaseVariant{slot}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	// The device decodes VC-1, but its profile takes no VC-1 file: only the full check
	// of the plan sees that.
	caps := defaultCaps("tv")
	caps.Protocol = "jellyfin"
	caps.VideoCodecs = []string{"h264", "hevc", "vc1"}
	caps.Profiles = &core.ClientCapabilityProfiles{
		DirectPlay:  []core.ClientDirectPlayProfile{{MediaType: "video", Containers: []string{"mkv"}, VideoCodecs: []string{"h264", "hevc"}}},
		Transcoding: []core.ClientTranscodeProfile{{MediaType: "video", Delivery: "hls", Containers: []string{"mpegts"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}},
	}
	device := core.Device{ID: "tv"}
	handles, err := sessions.NewVersionHandles(h.db, b, "jellyfin", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	scope := frontend.VersionScope{Viewer: owner, Device: device, Protocol: "jellyfin", Caps: caps}
	handle, err := handles.Issue(ctx, scope, movieKey, "DISC")
	if err != nil {
		t.Fatal(err)
	}
	handles.(frontend.VersionOfferRecorder).RememberVersionOffer(scope, handle, slot)
	press := func(intent frontend.PlayIntent, version string) (string, error) {
		t.Helper()
		intent.ViewerPlay, intent.Options.DirectPlay, intent.Options.DirectStream, intent.Options.SubtitleStream = true, true, true, -1
		if !intent.AudioSet {
			intent.Options.AudioStream = -1
		}
		plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: owner, Device: device, Protocol: "jellyfin", Item: movieKey, Caps: caps, Version: version, Intent: intent})
		if err != nil {
			h.m.waitResumeSaves()
			return "", err
		}
		opened, err := b.Open(ctx, frontend.OpenRequest{Viewer: owner, Device: device, Protocol: "jellyfin", PlanID: plan.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Stop(ctx, frontend.SessionAccess{Viewer: owner, Device: device, Protocol: "jellyfin"}, opened.ID); err != nil {
			t.Fatal(err)
		}
		h.m.waitResumeSaves()
		return plan.ReleaseID, nil
	}
	if got, err := press(frontend.PlayIntent{}, ""); err != nil || got != "WEB" {
		t.Fatalf("the first Auto played %q: %v", got, err)
	}
	h.state.set(owner.ID, movieKey, 30*time.Second)
	if got, err := press(frontend.PlayIntent{ExactVersion: true, AllowVersionFallback: true}, handle); !errors.Is(err, core.ErrVideoTranscodingDisabled) {
		t.Fatalf("the picked disc copy played %q: %v, want it refused", got, err)
	}
	if rp, err := h.m.ResumePoint(ctx, owner.ID, movieKey); err != nil || rp == nil || rp.ReleaseID() != "WEB" {
		t.Errorf("the refused pick replaced WEB as the last copy (%v)", err)
	}
	if got, err := press(frontend.PlayIntent{AudioSet: true, Options: core.DecideOptions{AudioStream: 1}}, ""); err != nil || got != "WEB" {
		t.Errorf("Auto after the refused pick played %q: %v, want WEB", got, err)
	}
}

// A channel programme and a download read their prepared source directly and never open it
// for a viewer. They keep remembering the copy, so the next one finds it without a search.
func TestSourcesReadWithoutOpeningAreRemembered(t *testing.T) {
	for name, prepare := range map[string]func(*harness) (*core.PlaySession, error){
		"channel programme": func(h *harness) (*core.PlaySession, error) {
			caps := defaultCaps("source")
			caps.BroadcastBitrateKbps = 3000 // as every programme source has
			return h.m.PrepareChannelRelease(t.Context(), owner, movieKey, caps, "broadcast-aaaaaaaaaaaaaaaa", "A")
		},
		"download": func(h *harness) (*core.PlaySession, error) {
			caps := defaultCaps("phone")
			caps.Download = true
			return h.m.PrepareSurface(t.Context(), owner, movieKey, caps, "A", true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 10_000, time.Minute)}, []string{"A"}, withPlaybackDB)
			if _, err := prepare(h); err != nil {
				t.Fatal(err)
			}
			h.m.waitResumeSaves()
			if rp, err := h.m.ResumePoint(t.Context(), owner.ID, movieKey); err != nil || rp == nil || rp.ReleaseID() != "A" {
				t.Fatalf("stored copy = %+v, %v", rp, err)
			}
		})
	}
}
