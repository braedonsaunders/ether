package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Once the owner has put a channel's inputs in order, playback follows it. Only
// an input that is failing now steps back, and it returns to its place.
func TestPlaybackFollowsTheOwnersInputOrder(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC).UnixNano())
	later := func(d time.Duration) { now.Add(int64(d)) }
	ctx := t.Context()
	s := testService(t, Options{Now: func() time.Time { return time.Unix(0, now.Load()) }})
	playlist := func(hd string) Source {
		return Source{ID: "src", Name: "Provider", Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"news.us\" tvg-chno=\"5\",News\n" + hd + "\n"}
	}
	if _, err := s.ImportSource(ctx, playlist("https://a.invalid/hd.ts")); err != nil {
		t.Fatal(err)
	}
	all, err := s.Channels(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("%d channels, %v", len(all), err)
	}
	c := all[0]
	hd := c.StreamSources[0]
	fhd := StreamSource{ID: "fhd", Name: "FHD", URL: "https://b.invalid/fhd.ts", Enabled: true}
	sd := StreamSource{ID: "sd", Name: "SD", URL: "https://b.invalid/sd.ts", Enabled: true}
	order := func(want ...string) {
		t.Helper()
		c, err := s.Channel(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, src := range s.orderedSourceCandidates(c) {
			got = append(got, src.URL)
		}
		if !slices.Equal(got, want) {
			t.Errorf("playback order %v, want %v", got, want)
		}
	}
	s.recordSourceHealth(c.ID, hd, nil, true) // the HD input has played

	c.StreamSources = []StreamSource{fhd, hd, sd}
	for i := range c.StreamSources {
		c.StreamSources[i].Priority = i
	}
	if c, err = s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	order(fhd.URL, hd.URL, sd.URL)
	later(time.Minute)
	s.recordSourceHealth(c.ID, sd, nil, true) // played last
	order(fhd.URL, hd.URL, sd.URL)

	s.recordSourceHealth(c.ID, fhd, errors.New("refused"), false)
	order(hd.URL, sd.URL, fhd.URL)
	later(time.Minute) // its pause is over, but nothing says that it works
	order(hd.URL, sd.URL, fhd.URL)
	s.recordSourceHealth(c.ID, fhd, nil, false)
	order(fhd.URL, hd.URL, sd.URL)

	// Inputs of a provider with a stream limit are not checked in the background.
	// A failure long ago must not keep one back for good.
	s.recordSourceHealth(c.ID, fhd, errors.New("refused"), false)
	later(20 * time.Minute)
	order(fhd.URL, hd.URL, sd.URL)

	for _, url := range []string{hd.URL, "https://a.invalid/hd-new.ts"} {
		if _, err := s.ImportSource(ctx, playlist(url)); err != nil {
			t.Fatal(err)
		}
		order(fhd.URL, url, sd.URL)
	}
}

// The rules of "Merge matching feeds" sort a channel's inputs until the owner
// drags them. From then on they stay, and new feeds go to the end.
func TestDraggedMergedInputsStay(t *testing.T) {
	ctx := t.Context()
	s := testService(t, Options{})
	load := func(feeds ...string) {
		t.Helper()
		playlist := "#EXTM3U\n"
		for _, feed := range feeds {
			playlist += "#EXTINF:-1 tvg-id=\"" + feed + "\",ESPN " + feed + "\nhttps://b.invalid/" + feed + ".ts\n"
		}
		if _, err := s.ImportSource(ctx, Source{ID: "b", Name: "B", Playlist: playlist}); err != nil {
			t.Fatal(err)
		}
	}
	load("HD", "SD", "plain")
	c, err := s.SaveChannel(ctx, Channel{Name: "Sports", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "https://a.invalid/own.ts",
		InputMerge: &ChannelInputMerge{Match: "all", Rules: []OwnerGroupRule{{Field: "name", Op: "matches", Value: "^ESPN"}}}})
	if err != nil {
		t.Fatal(err)
	}
	order := func(when string, want ...string) {
		t.Helper()
		if c, err = s.Channel(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
		var stored, played []string
		for _, src := range c.StreamSources {
			stored = append(stored, strings.TrimSuffix(src.URL[len("https://b.invalid/"):], ".ts"))
		}
		for _, src := range s.orderedSourceCandidates(c) {
			played = append(played, strings.TrimSuffix(src.URL[len("https://b.invalid/"):], ".ts"))
		}
		if !slices.Equal(stored, want) || !slices.Equal(played, want) {
			t.Errorf("%s: list %v, played %v, want %v", when, stored, played, want)
		}
	}
	save := func() {
		t.Helper()
		for i := range c.StreamSources {
			c.StreamSources[i].Priority = i
		}
		if c, err = s.SaveChannel(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	drag := func() {
		c.OwnerInputOrder = nil
		for _, src := range c.StreamSources {
			c.OwnerInputOrder = append(c.OwnerInputOrder, src.ID)
		}
	}
	named := func(name string) *StreamSource {
		return &c.StreamSources[slices.IndexFunc(c.StreamSources, func(src StreamSource) bool { return strings.Contains(src.URL, name) })]
	}
	order("by the rules", "HD", "plain", "SD", "own")

	// Ether has seen that the feed without a tag is 1080p. Its name says nothing.
	plain := *named("plain")
	s.noteSourceHeight(c.ID, plain, 1080)
	s.noteSourceHeight(c.ID, plain, 480) // a phone's variant
	named("SD").Name = "Backup"
	c.OwnerStreamSources = true // what the console sends for a new name
	save()
	order("measured, one renamed", "plain", "HD", "SD", "own")

	c.StreamSources = []StreamSource{*named("SD"), *named("HD"), *named("own"), *named("plain")}
	drag()
	save()
	order("dragged", "SD", "HD", "own", "plain")
	c.OwnerInputOrder = nil // another app that does not know the mark
	save()
	order("saved again", "SD", "HD", "own", "plain")
	load("4K", "HD", "SD", "plain")
	order("a new feed", "SD", "HD", "own", "plain", "4K")
	load("4K", "SD", "plain")
	order("a feed gone", "SD", "own", "plain", "4K")
	c.StreamSources = []StreamSource{*named("SD"), *named("4K"), *named("own"), *named("plain")}
	drag()
	save()
	order("dragged meanwhile", "SD", "4K", "own", "plain")
	load("4K", "HD", "SD", "plain")
	order("the feed is back", "SD", "HD", "4K", "own", "plain")
	load("SD")
	load("4K", "HD", "SD", "plain")
	order("all but one gone and back", "SD", "HD", "4K", "own", "plain")

	rules := c.InputMerge
	c.InputMerge = nil
	save()
	c.InputMerge = rules
	save()
	if order("rules set anew", "4K", "plain", "HD", "SD", "own"); len(c.OwnerInputOrder) > 0 {
		t.Error("the mark outlived the rules")
	}
}

// The first input opens well and stops after twenty seconds, each time. Only the first
// viewer has to see that: until its time is over the others get the next one, however often
// a check in between opens it. The order stays, and an input that stumbles once and plays
// on keeps its place.
func TestAnInputThatStopsStepsBackForAWhile(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC).UnixNano())
	later := func(d time.Duration) { now.Add(int64(d)) }
	s := testService(t, Options{Now: func() time.Time { return time.Unix(0, now.Load()) }})
	first := StreamSource{ID: "one", Name: "First", URL: "https://a.invalid/one.ts", Enabled: true}
	second := StreamSource{ID: "two", Name: "Second", URL: "https://b.invalid/two.ts", Enabled: true, Priority: 1}
	c, err := s.SaveChannel(t.Context(), Channel{ID: "c", Name: "Sports", Number: "1", Kind: "iptv", Enabled: true, StreamURL: first.URL, OwnerStreamSources: true, StreamSources: []StreamSource{first, second}})
	if err != nil {
		t.Fatal(err)
	}
	begins := func(when string, want StreamSource) {
		t.Helper()
		if got := s.orderedSourceCandidates(c); len(got) != 2 || got[0].ID != want.ID {
			t.Errorf("%s: a start tries %v, want %s first", when, got, want.Name)
		}
	}
	stops := func(after time.Duration) {
		s.recordSourceHealth(c.ID, first, nil, false)
		s.recordSourceHealth(c.ID, first, nil, true)
		later(after)
		s.recordSourceHealth(c.ID, first, errOriginStalled, false)
	}
	begins("the first viewer", first)
	stops(20 * time.Second)
	for range 3 {
		later(time.Minute)
		s.recordSourceHealth(c.ID, first, nil, false) // a check opens it
		begins("the next viewer", second)
	}
	later(10 * time.Minute)
	begins("once its time is over", first)
	stops(20 * time.Second)
	later(9 * time.Minute)
	begins("after it stopped again", second)
	later(2 * time.Minute)
	begins("once its time is over again", first)

	stops(5 * time.Hour)
	later(time.Minute)
	begins("after a whole evening", second)
	s.recordSourceHealth(c.ID, first, nil, true)
	later(3 * time.Minute)
	s.recordSourceHealth(c.ID, first, nil, true)
	begins("when it plays on", first)
	// The next one stopping as well leaves both to be tried, in the owner's order.
	stops(20 * time.Second)
	s.recordSourceHealth(c.ID, second, nil, true)
	later(20 * time.Second)
	s.recordSourceHealth(c.ID, second, errOriginStalled, false)
	later(time.Minute)
	begins("when both stop", first)
}

// Those who watch the second input say nothing about the first, which their session was tuned
// with: on a converted channel or a shared copy it stays held back. And one outage counts
// once, however often every input fails in it.
func TestAStoppedInputIsJudgedByItself(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC).UnixNano())
	later := func(d time.Duration) { now.Add(int64(d)) }
	first := StreamSource{ID: "one", Name: "First", URL: "https://a.invalid/one.ts", Enabled: true}
	second := StreamSource{ID: "two", Name: "Second", URL: "https://b.invalid/two.ts", Enabled: true, Priority: 1}
	for name, viewer := range map[string]*session{
		"converted":   {broadcast: &broadcastLease{}},
		"shared copy": {},
		"outage":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			s := testService(t, Options{Now: func() time.Time { return time.Unix(0, now.Load()) }})
			c, err := s.SaveChannel(t.Context(), Channel{ID: "c", Name: "Sports", Number: "1", Kind: "iptv", Enabled: true, StreamURL: first.URL, OwnerStreamSources: true, StreamSources: []StreamSource{first, second}})
			if err != nil {
				t.Fatal(err)
			}
			leads := func(when string, want StreamSource) {
				t.Helper()
				if got := s.orderedSourceCandidates(c); len(got) != 2 || got[0].ID != want.ID {
					t.Errorf("%s: a start tries %v, want %s first", when, got, want.Name)
				}
			}
			stops := func(src StreamSource) {
				s.recordSourceHealth(c.ID, src, nil, true)
				later(5 * time.Second)
				s.recordSourceHealth(c.ID, src, errOriginStalled, false)
			}
			if viewer == nil {
				for range 6 {
					stops(first)
					stops(second)
				}
				leads("both are down", first)
				for range 3 {
					s.recordSourceHealth(c.ID, second, nil, true)
					later(time.Minute)
				}
				s.recordSourceHealth(c.ID, first, nil, false)
				leads("the second is back", second)
				later(8 * time.Minute)
				leads("ten minutes later", first)
				return
			}
			viewer.info.Channel, viewer.inputSource = c, first
			if viewer.broadcast == nil {
				viewer.owned = &ownedLease{relay: &relayProducer{}}
				viewer.sharedInput.Store(&session{inputSource: second})
			}
			stops(first)
			for range 5 {
				later(time.Minute)
				s.touchMedia(viewer)
			}
			s.recordSourceHealth(c.ID, first, nil, false)
			leads("after five minutes of the second", second)
		})
	}
}

// The same through a real start of a copied channel, also with inputs a plugin opens at
// another address each time. A stopped input is still tried when nothing else is there.
func TestAStartTakesTheInputThatDidNotStop(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nmedia.ts\n")
	}))
	defer up.Close()
	for _, tc := range []struct {
		name, base string
	}{{"plain addresses", up.URL}, {"opened by a plugin", "plugin://p"}} {
		t.Run(tc.name, func(t *testing.T) {
			var now, opened atomic.Int64
			now.Store(time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC).UnixNano())
			later := func(d time.Duration) { now.Add(int64(d)) }
			s := testService(t, Options{HTTPClient: up.Client(), Now: func() time.Time { return time.Unix(0, now.Load()) }})
			s.pluginStreamClient = up.Client()
			s.SetPluginStreamURLAuthorizer(func(ctx context.Context, _ string, _ *url.URL, _ func() bool) (context.Context, bool, error) {
				return ctx, true, nil
			})
			s.SetStreamOpener(func(_ context.Context, _ Channel, src StreamSource) (OpenedStream, error) {
				return OpenedStream{URL: fmt.Sprintf("%s/%s/%d", up.URL, src.ID, opened.Add(1))}, nil
			})
			c, err := s.SaveChannel(t.Context(), Channel{ID: "c", Name: "Sports", Number: "1", Kind: "iptv", Enabled: true, OwnerStreamSources: true, StreamSources: []StreamSource{
				{ID: "one", URL: tc.base + "/open/one", Enabled: true}, {ID: "two", URL: tc.base + "/open/two", Enabled: true, Priority: 1}}})
			if err != nil {
				t.Fatal(err)
			}
			u := &core.User{ID: 7}
			starts := func(when, want string) (played StreamSource) {
				t.Helper()
				info, err := s.Tune(t.Context(), u, c.ID, core.ClientCaps{})
				if err != nil || info.ActiveSourceID != want {
					t.Fatalf("%s: a start opened %q, want %q; %v", when, info.ActiveSourceID, want, err)
				}
				ss, err := s.getSession(t.Context(), info.ID, u)
				if err != nil {
					t.Fatal(err)
				}
				played = ss.inputSource
				s.Stop(t.Context(), info.ID, u)
				return played
			}
			first := starts("at first", "one")
			s.recordSourceHealth(c.ID, first, nil, true)
			later(20 * time.Second)
			s.recordSourceHealth(c.ID, c.StreamSources[0], errOriginStalled, false)
			later(38 * time.Second)
			starts("after it stopped", "two")
			later(4 * time.Minute)
			starts("five minutes later", "two")
			if got := s.orderedSourceCandidates(c); got[0].ID != "two" {
				t.Errorf("a converted channel would open %q", got[0].ID)
			}
			s.recordSourceHealth(c.ID, c.StreamSources[1], errors.New("refused"), false)
			starts("while the other one is down", "one")
			later(10 * time.Minute)
			starts("once its time is over", "one")
		})
	}
}

// Somebody watches a channel whose merge rules sort the inputs. Ether has seen that the one
// called HD is larger than the one called FHD, and the next refresh turns them round: for
// the next start. Nobody's picture ends for that, nor for an input more. It ends when an
// input it can be playing is gone.
func TestARefreshThatSortsInputsEndsNobodysPicture(t *testing.T) {
	s := testService(t, Options{})
	ctx := t.Context()
	load := func(feeds ...string) {
		t.Helper()
		playlist := "#EXTM3U\n"
		for _, feed := range feeds {
			playlist += "#EXTINF:-1 tvg-id=\"" + feed + "\",ESPN " + feed + "\nhttps://a.invalid/" + feed + ".ts\n"
		}
		if _, err := s.ImportSource(ctx, Source{ID: "a", Name: "a", Playlist: playlist}); err != nil {
			t.Fatal(err)
		}
	}
	load("FHD", "HD")
	merge := func(id, own string) Channel {
		t.Helper()
		c, err := s.SaveChannel(ctx, Channel{ID: id, Name: id, Number: id, Kind: "iptv", Enabled: true, StreamURL: own,
			InputMerge: &ChannelInputMerge{Match: "all", Rules: []OwnerGroupRule{{Field: "name", Op: "matches", Value: "^ESPN"}}}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := merge("sports", "https://own.invalid/480p.ts")
	names := func() (out string) {
		t.Helper()
		var err error
		if c, err = s.Channel(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
		for _, src := range c.StreamSources {
			out += src.URL[strings.LastIndex(src.URL, "/")+1:strings.LastIndex(src.URL, ".")] + " "
		}
		return out
	}
	ends := make(chan struct{})
	watch := func() {
		ends = make(chan struct{})
		s.mu.Lock()
		s.sessions["viewer"] = &session{ctx: ctx, cancel: func() { close(ends) }, info: SessionInfo{ID: "viewer", Channel: Channel{ID: c.ID}}}
		s.mu.Unlock()
	}
	watching := func(when string, want bool) {
		t.Helper()
		s.mu.Lock()
		_, on := s.sessions["viewer"]
		s.mu.Unlock()
		if on != want {
			t.Errorf("%s: watching %t, want %t", when, on, want)
		}
	}
	if got := names(); got != "FHD HD 480p " {
		t.Fatalf("by their names: %q", got)
	}
	watch()
	for _, src := range c.StreamSources {
		s.noteSourceHeight(c.ID, src, map[bool]int{true: 720, false: 1080}[strings.HasSuffix(src.URL, "/FHD.ts")])
	}
	before := names()
	load("FHD", "HD")
	if got := names(); got == before {
		t.Fatalf("the refresh left the order %q", got)
	}
	watching("another order", true)
	load("FHD", "HD", "4K")
	if got := names(); !strings.Contains(got, "4K") {
		t.Fatalf("the new feed is missing: %q", got)
	}
	watching("one input more", true)
	load("HD", "4K")
	watching("one is gone", false)
}

// An input that stumbles beside backups that refuse asks them once in 15 seconds at
// most: leaving it for them costs the viewer more than the stumble does.
func TestAStumblingInputDoesNotPesterRefusingBackups(t *testing.T) {
	start := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
	var rest backupRest
	var asked []int
	for second := 0; second < 60; second += 5 {
		if now := start.Add(time.Duration(second) * time.Second); rest.ready(now) {
			asked = append(asked, second)
			rest.asked(now, false)
		}
	}
	if want := []int{0, 15, 30, 45}; !slices.Equal(asked, want) {
		t.Errorf("the backups were asked at second %v, want %v", asked, want)
	}
	if rest.asked(start.Add(time.Hour), true); !rest.ready(start.Add(time.Hour)) {
		t.Error("a backup that opened waits")
	}
}
