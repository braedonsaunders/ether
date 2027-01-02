package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// movingProvider sends one channel at whatever address it is asked for, and notes which.
type movingProvider struct {
	*httptest.Server
	mu    sync.Mutex
	asked []string
	login []string // the Authorization of each request, or the account in an Xtream address
}

func newMovingProvider(t *testing.T) *movingProvider {
	t.Helper()
	p := &movingProvider{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/player_api.php" { // the panel of an Xtream account
			fmt.Fprint(w, map[string]string{
				"":                    `{"user_info":{"auth":1,"status":"Active","max_connections":"1","allowed_output_formats":["ts"]}}`,
				"get_live_categories": `[{"category_id":"1","category_name":"News"}]`,
				"get_live_streams":    `[{"num":1,"name":"News","stream_type":"live","stream_id":1,"category_id":"1"}]`,
			}[r.URL.Query().Get("action")])
			return
		}
		if r.URL.Path == "/xmltv.php" {
			fmt.Fprint(w, "<tv></tv>")
			return
		}
		login := r.Header.Get("Authorization")
		if in, ok := strings.CutPrefix(r.URL.Path, "/live/"); ok {
			login, _, _ = strings.Cut(in, "/")
		}
		p.mu.Lock()
		p.asked = append(p.asked, r.URL.Path)
		p.login = append(p.login, login)
		p.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\ncut.ts\n")
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		for g := (&tsGen{cc: map[int]byte{}, dts: 90000, gop: 25}); ; { // like a live channel, until Ether hangs up
			if _, err := w.Write(g.next()); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *movingProvider) last() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.asked) == 0 {
		return ""
	}
	return p.asked[len(p.asked)-1]
}

// carries loads a source whose one channel is at path, as its refresh does.
func (p *movingProvider) carries(t *testing.T, s *Service, path string) Channel {
	t.Helper()
	if _, err := s.ImportSource(t.Context(), Source{ID: "a", Name: "a", MaxConnections: 1,
		Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"news\",News\n" + p.URL + path + "\n"}); err != nil {
		t.Fatal(err)
	}
	all, err := s.Channels(t.Context())
	if err != nil || len(all) != 1 {
		t.Fatalf("channels: %d, %v", len(all), err)
	}
	return all[0]
}

// A source gives a channel a new address at a refresh. Who watches goes on with the old
// one, and whoever joins shares it, on an account for one line too. Once the old one
// ends, the new one is opened. The owner's own new address counts at once.
func TestViewersStayOnAChannelThatMoves(t *testing.T) {
	provider := newMovingProvider(t)
	tc := &stagedIPTVTranscoder{info: stagedIPTVInfo()}
	s := testService(t, Options{DB: store.OpenTest(t), HTTPClient: provider.Client(), Transcoder: tc})
	ctx := t.Context()
	c := provider.carries(t, s, "/one")
	u := &core.User{ID: 1}
	app := func(id string) core.ClientCaps {
		return core.ClientCaps{Product: "Vela", Protocol: "vela", ClientID: id, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts"}}
	}
	watching, err := s.Tune(ctx, u, c.ID, app("one"))
	if err != nil {
		t.Fatal(err)
	}
	viewer := liveSessionByID(s, watching.ID)
	input, grant := onlyGrant(t, s)

	moved := provider.carries(t, s, "/two")
	if moved.ID != c.ID || !strings.HasSuffix(moved.StreamURL, "/two") {
		t.Fatalf("the refresh left %s at %s", moved.ID, moved.StreamURL)
	}
	if viewer.isClosed() || grant.ctx.Err() != nil || grant.moved.Load() {
		t.Fatal("a refresh took the picture away")
	}
	if _, err := s.getSession(ctx, watching.ID, u); err != nil {
		t.Fatalf("the next piece: %v", err)
	}

	joined, err := s.Tune(ctx, &core.User{ID: 2}, c.ID, app("two"))
	if err != nil {
		t.Fatalf("joining a running channel after the refresh: %v", err)
	}
	if got := provider.last(); got != "/one" {
		t.Fatalf("whoever joined opened %s", got)
	}

	p := viewer.owned.relay
	p.recover(ctx, "relay ended")
	if got := input.inputURL; !strings.HasSuffix(got, "/two") {
		t.Fatalf("once the old address ended, %s was opened", got)
	}

	c, err = s.Channel(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	c.OwnerStreamSources = true
	c.StreamSources[0].URL = provider.URL + "/three"
	c.StreamURL = c.StreamSources[0].URL
	converter := func() core.HLSSession {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.hls
	}
	before, old := converter(), grantOf(s, input)
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	// Asked of the grant from before the save: the relay may have replaced it.
	if old == nil || !old.needsStreamRenewal(s.clockNow()) {
		t.Fatal("the owner's new address waits")
	}
	if viewer.isClosed() || liveSessionByID(s, joined.ID) == nil {
		t.Fatal("a save took the picture away")
	}
	// The relay renews its input by itself. A switch from here would run beside
	// that one, and each would take the other's grant away.
	waitFor(t, "the owner's address is opened", func() bool {
		input.mu.Lock()
		at := input.inputURL
		input.mu.Unlock()
		grant, now := grantOf(s, input), converter()
		return strings.HasSuffix(at, "/three") && grant != nil && !grant.needsStreamRenewal(s.clockNow()) && now != nil && now != before
	})

	c.Enabled = false
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	if !viewer.isClosed() {
		t.Fatal("a channel that is off still runs")
	}
}

// The two other ways to a picture take the stored address as well.
func TestEveryPathOpensTheStoredAddress(t *testing.T) {
	provider := newMovingProvider(t)
	s := testService(t, Options{DB: store.OpenTest(t), HTTPClient: provider.Client()})
	ctx := t.Context()
	c := provider.carries(t, s, "/one.m3u8")
	if err := normalizeStreamSources(&c); err != nil {
		t.Fatal(err)
	}

	untouched := &passthroughProducer{s: s, c: c, src: c.StreamSources[0], log: s.logger(), tl: newOwnedTimeline(c.ID, s.logger(), nil, 0, nil)}
	if err := untouched.open(ctx, untouched.src, untouched.src.URL, nil, false); err != nil {
		t.Fatal(err)
	}
	provider.carries(t, s, "/two.m3u8")
	if !untouched.failover(ctx) || !strings.HasSuffix(untouched.raw, "/two.m3u8") || !strings.HasSuffix(provider.last(), "/two.m3u8") {
		t.Fatalf("passthrough opened %s", provider.last())
	}
	untouched.releaseInput()

	converted := &providerBroadcastPlanner{s: s, channel: c, format: transcode.RawFormat{Width: 64, Height: 36, FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"},
		ladder: newSteadyLadder(), runner: &broadcastFakeRunner{decoder: func(_ context.Context, req transcode.DecoderRequest) (transcode.Decoder, error) {
			return &broadcastFakeDecoder{origin: time.Now(), format: req.Format, closed: make(chan struct{})}, nil
		}}}
	decoder, release, err := converted.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	converted.mu.Lock()
	at := converted.attempt.src.URL
	converted.mu.Unlock()
	_ = decoder.Close()
	release()
	converted.link.close(s)
	if !strings.HasSuffix(at, "/two.m3u8") {
		t.Fatalf("converted opened %s", at)
	}
}

// loggedIn loads provider id, whose one channel is at path, with its login, and is what the
// server saved of it.
func (p *movingProvider) loggedIn(t *testing.T, s *Service, id, path, login string) Channel {
	t.Helper()
	return imported(t, s, Source{ID: id, Name: id, MaxConnections: 1, Auth: &SourceAuth{Headers: map[string]string{"Authorization": login}},
		Playlist: "#EXTM3U\n#EXTINF:-1 tvg-id=\"" + id + "\"," + id + "\n" + p.URL + path + "\n"})
}

// account is loggedIn for an Xtream account.
func (p *movingProvider) account(t *testing.T, s *Service, id, user string) Channel {
	t.Helper()
	return imported(t, s, Source{ID: id, Name: id, MaxConnections: 1, Auth: &SourceAuth{Type: "xtream", Server: p.URL, Username: user, Password: "secret"}})
}

func imported(t *testing.T, s *Service, src Source) Channel {
	t.Helper()
	id := src.ID
	if _, err := s.ImportSource(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	all, err := s.Channels(t.Context())
	i := slices.IndexFunc(all, func(c Channel) bool { return c.SourceID == id })
	if err != nil || i < 0 {
		t.Fatalf("no channel of %s among %d, %v", id, len(all), err)
	}
	if err := normalizeStreamSources(&all[i]); err != nil {
		t.Fatal(err)
	}
	return all[i]
}

// seen is how often the provider was asked. Each request after the first from ones must
// have brought login.
func (p *movingProvider) seen(t *testing.T, from int, login string) int {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := from; i < len(p.asked); i++ {
		if p.login[i] != login {
			t.Errorf("%s got the login %q, want %q", p.asked[i], p.login[i], login)
		}
	}
	return len(p.asked)
}

// moveTo saves c with its input, under the same ID, at another provider.
func moveTo(t *testing.T, s *Service, c Channel, source, address string) Channel {
	t.Helper()
	was := c.StreamSources[0].ID
	c.SourceID, c.StreamURL, c.StreamSources = source, address, slices.Clone(c.StreamSources)
	c.StreamSources[0].URL = address
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	c, err := s.Channel(t.Context(), c.ID)
	if err != nil || c.SourceID != source || c.StreamSources[0].ID != was {
		t.Fatalf("the move left %q with %+v, %v", c.SourceID, c.StreamSources, err)
	}
	return c
}

// Whoever watches or has paused stays on while the channel is with the same provider under
// the same login. With another provider or login the play ends, and the next press brings
// the new login to the new address and nothing else.
func TestAPlayEndsWithItsLogin(t *testing.T) {
	for _, change := range []string{"another provider", "address and login", "address, then login", "another Xtream account", "a token in the address"} {
		for _, state := range []string{"playing", "paused"} {
			t.Run(change+"/"+state, func(t *testing.T) {
				t.Parallel()
				one, two := newMovingProvider(t), newMovingProvider(t)
				s := testService(t, Options{DB: store.OpenTest(t), HTTPClient: one.Client(), Transcoder: &stagedIPTVTranscoder{info: stagedIPTVInfo()}})
				ctx := t.Context()
				var c Channel
				if change == "another Xtream account" {
					c = one.account(t, s, "one", "old")
				} else {
					c = one.loggedIn(t, s, "one", "/old?token=1", "old")
				}
				tune := func(user int64) *session {
					t.Helper()
					info, err := s.Tune(ctx, &core.User{ID: user}, c.ID, core.ClientCaps{Product: "Vela", Protocol: "vela", ClientID: fmt.Sprint(user), VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts"}})
					if err != nil {
						t.Fatal(err)
					}
					return liveSessionByID(s, info.ID)
				}
				viewer := tune(1)
				input, _ := onlyGrant(t, s)
				if state == "paused" {
					viewer.mu.Lock()
					viewer.mediaStarted, viewer.last = true, viewer.last.Add(-5*time.Minute)
					viewer.paused.asked.Store(s.o.Now().UnixNano())
					paused := s.pausedLocked(viewer, s.o.Now())
					viewer.mu.Unlock()
					if !paused {
						t.Fatal("the viewer has not paused")
					}
				}
				asked := one.seen(t, 0, "old")

				next, login, opens := one, "new", "/new"
				switch change {
				case "another provider":
					next = two
					two.loggedIn(t, s, "two", "/other", "new")
					moveTo(t, s, c, "two", two.URL+"/new")
				case "address and login":
					one.loggedIn(t, s, "one", "/new", "new")
				case "address, then login":
					one.loggedIn(t, s, "one", "/new", "old")
					if viewer.isClosed() {
						t.Fatal("a new address under the same login took the picture away")
					}
					one.loggedIn(t, s, "one", "/new", "new")
				case "another Xtream account":
					opens = "/live/new/secret/1.ts"
					one.account(t, s, "one", "new")
				case "a token in the address":
					login, opens = "old", "/old"
					one.loggedIn(t, s, "one", "/new?token=2", "old")
				}
				stays := login == "old"
				if viewer.isClosed() == stays {
					t.Errorf("the play goes on: %t, want %t", !viewer.isClosed(), stays)
				}
				if n := one.seen(t, 0, "old"); n != asked || two.last() != "" {
					t.Errorf("the save alone opened something: %d times, %q", n-asked, two.last())
				}

				from := next.seen(t, len(next.asked), login)
				if tune(2).isClosed() {
					t.Fatal("a new press got nothing")
				}
				if next.last() != opens {
					t.Errorf("a new press opened %s, want %s", next.last(), opens)
				}
				if stays {
					if viewer.owned.relay.recover(ctx, "relay ended"); !strings.HasSuffix(input.inputURL, "/new?token=2") {
						t.Errorf("once the old address ended, %s was opened", input.inputURL)
					}
				} else if next == two && one.seen(t, 0, "old") != asked {
					t.Error("the old provider was asked once more")
				}
				next.seen(t, from, login)
			})
		}
	}
}

// Another server of the cluster saves the move. The play here does not hear of it: until it
// ends it stays with its provider, at every way to a picture, and nobody mixes the two.
func TestAMoveOnAnotherServerMixesNoLogins(t *testing.T) {
	for _, path := range []string{"copied", "passed on", "converted"} {
		t.Run(path, func(t *testing.T) {
			one, two := newMovingProvider(t), newMovingProvider(t)
			ext := map[bool]string{true: ".ts", false: ".m3u8"}[path == "copied"]
			db := store.OpenTest(t)
			s := testService(t, Options{DB: db, HTTPClient: one.Client(), Transcoder: &stagedIPTVTranscoder{info: stagedIPTVInfo()}})
			peer := testService(t, Options{DB: db, HTTPClient: one.Client()})
			ctx := t.Context()
			c := one.loggedIn(t, s, "one", "/one"+ext, "old")
			two.loggedIn(t, s, "two", "/other"+ext, "new")
			opened := func(at string) {
				t.Helper()
				if !strings.HasPrefix(at, one.URL) {
					t.Errorf("opened %s", at)
				}
			}
			switch path {
			case "copied":
				info, err := s.Tune(ctx, &core.User{ID: 1}, c.ID, core.ClientCaps{Product: "Vela", Protocol: "vela", ClientID: "1", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts"}})
				if err != nil {
					t.Fatal(err)
				}
				input, _ := onlyGrant(t, s)
				now := moveTo(t, peer, c, "two", two.URL+"/new"+ext)
				if got := s.runningInput(now, now.StreamSources[0]); got.URL != two.URL+"/new"+ext {
					t.Errorf("a new press opens %s", got.URL)
				}
				if got := s.runningInput(c, now.StreamSources[0]); got.URL != one.URL+"/one"+ext {
					t.Errorf("whoever joins the old provider opens %s", got.URL)
				}
				lent := now.StreamSources[0] // the channel stays, its input takes the login of another entry
				lent.AuthSourceID = "two"
				if got := s.runningInput(c, lent); got.URL != lent.URL {
					t.Errorf("an input with a login of its own opens %s", got.URL)
				}
				liveSessionByID(s, info.ID).owned.relay.recover(ctx, "relay ended")
				opened(input.inputURL)
			case "passed on":
				p := &passthroughProducer{s: s, c: c, src: c.StreamSources[0], log: s.logger(), tl: newOwnedTimeline(c.ID, s.logger(), nil, 0, nil)}
				login, err := s.upstreamHeaders(ctx, c, p.src)
				if err != nil {
					t.Fatal(err)
				}
				if err := p.open(ctx, p.src, p.src.URL, login, false); err != nil {
					t.Fatal(err)
				}
				moveTo(t, peer, c, "two", two.URL+"/new"+ext)
				if !p.failover(ctx) {
					t.Error("nothing was opened")
				}
				opened(p.raw)
				p.releaseInput()
			case "converted":
				moveTo(t, peer, c, "two", two.URL+"/new"+ext)
				p := &providerBroadcastPlanner{s: s, channel: c, format: transcode.RawFormat{Width: 64, Height: 36, FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"},
					ladder: newSteadyLadder(), runner: &broadcastFakeRunner{decoder: func(_ context.Context, req transcode.DecoderRequest) (transcode.Decoder, error) {
						return &broadcastFakeDecoder{origin: time.Now(), format: req.Format, closed: make(chan struct{})}, nil
					}}}
				decoder, release, err := p.open(ctx)
				if err != nil {
					t.Fatal(err)
				}
				p.mu.Lock()
				at := p.attempt.src.URL
				p.mu.Unlock()
				_ = decoder.Close()
				release()
				p.link.close(s)
				opened(at)
			}
			one.seen(t, 0, "old")
			two.seen(t, 0, "new")
		})
	}
}

// Who watches a channel that the owner merges into another one stays on it. Nobody new
// gets there.
func TestAMergedChannelKeepsItsViewers(t *testing.T) {
	s := testService(t, Options{DB: store.OpenTest(t)})
	ctx := t.Context()
	save := func(c Channel) Channel {
		t.Helper()
		c, err := s.SaveChannel(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	hd := save(Channel{ID: "hd", Name: "News HD", Number: "1", Kind: "iptv", Enabled: true, StreamURL: "https://a.invalid/hd.ts"})
	u := core.User{ID: 1}
	viewer := &session{ctx: ctx, user: u, ready: true, info: SessionInfo{ID: "viewer", UserID: 1, Channel: hd}}
	s.mu.Lock()
	s.sessions["viewer"] = viewer
	s.mu.Unlock()
	save(Channel{ID: "news", Name: "News", Number: "2", Kind: "iptv", Enabled: true, StreamURL: "https://a.invalid/sd.ts",
		InputMerge: &ChannelInputMerge{Match: "all", Rules: []OwnerGroupRule{{Field: "name", Op: "is", Value: "News HD"}}}})
	hd, err := s.Channel(ctx, hd.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hd.MergedInto == "" {
		t.Fatal("the rule merged nothing")
	}
	if viewer.isClosed() {
		t.Fatal("merging took the picture away")
	}
	if _, err := s.getSession(ctx, "viewer", &u); err != nil {
		t.Fatalf("the next piece: %v", err)
	}
	if s.audienceAllowed(ctx, &u, hd) {
		t.Fatal("a merged channel is still offered")
	}
}

// The owner turns the films of a channel round. The one that is on runs to its end, and
// the new order counts from there.
func TestANewOrderWaitsForTheNextProgramme(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	s := testService(t, Options{DB: store.OpenTest(t), Now: clock.Now})
	ctx := t.Context()
	c := Channel{ID: "films", Name: "Films", Number: "7", Kind: "virtual", Enabled: true, Epoch: now.Add(-10 * time.Minute),
		Items: []Item{{Key: core.MovieKey(1), Title: "One", DurationMS: time.Hour.Milliseconds()}, {Key: core.MovieKey(2), Title: "Two", DurationMS: time.Hour.Milliseconds()}}}
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	plan := func() []Programme {
		return s.snapshotBroadcastSchedule(ctx, c, now, now.Add(2*time.Hour), true)
	}
	s.noteVirtualGuideDemand(c.ID, true)
	if err := s.refreshVirtualGuide(ctx); err != nil {
		t.Fatal(err)
	}
	p := &scheduleBroadcastPlanner{s: s, channel: c, window: plan()}
	if len(p.window) == 0 || p.window[0].Item.Key != core.MovieKey(1) {
		t.Fatalf("on now: %+v", p.window)
	}
	on := p.window[0]
	s.broadcasts.mu.Lock()
	s.broadcasts.outputs = map[broadcastKey]*broadcast{{channelID: c.ID}: {planner: p}}
	s.broadcasts.mu.Unlock()
	defer func() {
		s.broadcasts.mu.Lock()
		s.broadcasts.outputs = nil
		s.broadcasts.mu.Unlock()
	}()

	c.Items = slices.Clone(c.Items)
	c.Items[0], c.Items[1] = c.Items[1], c.Items[0]
	if _, err := s.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshVirtualGuide(ctx); err != nil {
		t.Fatal(err)
	}
	fresh := plan()
	if len(fresh) == 0 || fresh[0].Item.Key != core.MovieKey(2) {
		t.Fatalf("the guide after the save: %+v", fresh)
	}
	if got := p.air(); got.Items[0].Key != core.MovieKey(2) {
		t.Fatal("the running channel did not hear of the save")
	}
	held := p.afterHeld(ctx, fresh, now, now.Add(2*time.Hour))
	if len(held) < 2 || broadcastProgrammeID(held[0]) != broadcastProgrammeID(on) || held[1].Start.After(on.End) || !held[1].End.After(on.End) {
		t.Fatalf("after the save: %+v", held)
	}
	now = on.End
	clock.Set(now)
	if later := p.afterHeld(ctx, plan(), now, now.Add(2*time.Hour)); len(later) == 0 || later[0].Item.Key != plan()[0].Item.Key || p.held != nil {
		t.Fatalf("after its end: %+v", later)
	}
}

// An input that an add-on opened is still the stored one, whatever address and headers
// the add-on gave. Only another reference is another input.
func TestAnAddOnsInputStaysWithItsReference(t *testing.T) {
	stored := StreamSource{ID: "a", URL: "plugin://p/one", Enabled: true}
	opened := stored
	opened.URL, opened.streamOpenURL, opened.Headers = "https://a.invalid/today.ts", stored.URL, map[string]string{"Referer": "https://a.invalid/"}
	c := Channel{ID: "c", Name: "Another name", StreamSources: []StreamSource{stored}}
	if inputMoved(c, opened) {
		t.Fatal("a new name moved the input")
	}
	c.StreamSources[0].URL = "plugin://p/two"
	if !inputMoved(c, opened) {
		t.Fatal("another reference is not opened")
	}
}
