package livetv

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// checkedProvider answers for channels by path, and counts.
type checkedProvider struct {
	*httptest.Server
	mu     sync.Mutex
	asked  map[string]int
	answer map[string]int // a status; 0 sends a stream
	held   chan struct{}  // /held.ts was asked for and doesn't finish
}

func newCheckedProvider(t *testing.T) *checkedProvider {
	p := &checkedProvider{asked: map[string]int{}, answer: map[string]int{}, held: make(chan struct{}, 1)}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.asked[r.URL.Path]++
		status := p.answer[r.URL.Path]
		p.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		switch r.URL.Path {
		case "/held.ts":
			w.Write([]byte{0x47, 0, 0, 0, 0, 0, 0})
			w.(http.Flusher).Flush()
			p.held <- struct{}{}
			<-r.Context().Done()
		case "/variants.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000\nbroken.ts\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nmedia.m3u8\n")
		case "/master.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nmedia.m3u8\n")
		case "/media.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nsegment.ts\n")
		case "/page.ts":
			io.WriteString(w, "<html>channel offline</html>")
		default:
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(bytes.Repeat(append([]byte{0x47}, make([]byte, 187)...), 400))
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *checkedProvider) count(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asked[path]
}

func (p *checkedProvider) total() (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, v := range p.asked {
		n += v
	}
	return n
}

func (p *checkedProvider) say(status int, paths ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, path := range paths {
		p.answer[path] = status
	}
}

type checkFixture struct {
	s     *Service
	p     *checkedProvider
	rest  map[string]time.Time
	later atomic.Int64
	busy  atomic.Bool
}

func newCheckFixture(t *testing.T) *checkFixture {
	f := &checkFixture{p: newCheckedProvider(t), rest: map[string]time.Time{}}
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f.s = testService(t, Options{HTTPClient: f.p.Client(), Busy: f.busy.Load,
		Now: func() time.Time { return start.Add(time.Duration(f.later.Load())) }})
	return f
}

func (f *checkFixture) channel(t *testing.T, id, number string, favorite bool, paths ...string) Channel {
	t.Helper()
	var sources []StreamSource
	for i, path := range paths {
		sources = append(sources, StreamSource{ID: id + string(rune('a'+i)), URL: f.p.URL + path, Enabled: true})
	}
	c, err := f.s.SaveChannel(t.Context(), Channel{ID: id, Name: id, Number: number, Kind: "iptv", Enabled: true, Favorite: favorite, StreamSources: sources})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// run is the check loop over this much time.
func (f *checkFixture) run(t *testing.T, d time.Duration) {
	t.Helper()
	for range int(d / checkEvery) {
		f.later.Add(int64(checkEvery))
		f.s.checkNext(t.Context(), f.rest)
	}
}

// mark is the channel's mark, the same for the console and for apps.
func (f *checkFixture) mark(t *testing.T, id string) string {
	t.Helper()
	summaries, err := f.s.ChannelSummaries(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	apps, err := f.s.Frontend().Channels(t.Context(), &core.Viewer{ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range summaries {
		if c.ID != id {
			continue
		}
		for _, app := range apps {
			if app.ID == id && app.Failing != c.Failing {
				t.Fatalf("apps are told %q, the console %q", app.Failing, c.Failing)
			}
		}
		return c.Failing
	}
	t.Fatal("no channel", id)
	return ""
}

func TestCheckTestsOnlyTriedAndFavouriteChannels(t *testing.T) {
	f := newCheckFixture(t)
	tried := f.channel(t, "tried", "1", false, "/tried.ts", "/tried-backup.ts")
	f.channel(t, "starred", "2", true, "/starred.ts")
	f.channel(t, "theirs", "4", false, "/theirs.ts")
	if _, err := f.s.o.DB.ExecContext(t.Context(), `INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) VALUES(7,'channel','theirs',1)`); err != nil {
		t.Fatal(err)
	}
	f.channel(t, "other", "3", false, "/other.ts")
	f.s.noteTried(tried)

	f.busy.Store(true)
	f.run(t, time.Hour)
	if n := f.p.total(); n != 0 {
		t.Fatalf("asked %d times while somebody waited", n)
	}
	f.busy.Store(false)
	f.run(t, time.Hour)
	for _, path := range []string{"/tried.ts", "/tried-backup.ts", "/starred.ts", "/theirs.ts"} {
		if f.p.count(path) != 1 {
			t.Errorf("%s asked %d times in an hour, want once", path, f.p.count(path))
		}
	}
	if f.p.count("/other.ts") != 0 {
		t.Error("a channel nobody tried or starred was opened")
	}
	// A week without a try ends it.
	f.later.Add(int64(8 * 24 * time.Hour))
	f.run(t, time.Hour)
	if f.p.count("/tried.ts") != 1 || f.p.count("/starred.ts") != 2 {
		t.Errorf("after a week: tried %d, starred %d", f.p.count("/tried.ts"), f.p.count("/starred.ts"))
	}
}

func TestChannelIsMarkedOnceEveryInputStaysDead(t *testing.T) {
	f := newCheckFixture(t)
	f.channel(t, "news", "1", true, "/one.ts", "/page.ts")
	f.p.say(http.StatusNotFound, "/one.ts")

	f.run(t, 2*checkEvery) // each input failed once
	if got := f.mark(t, "news"); got != "" {
		t.Fatalf("marked %q after one failure each", got)
	}
	f.run(t, 30*time.Minute)
	if got := f.mark(t, "news"); got != failingRecently {
		t.Fatalf("mark %q after failing again, want %q", got, failingRecently)
	}
	f.run(t, 30*time.Hour)
	if got := f.mark(t, "news"); got != failingForADay {
		t.Fatalf("mark %q after a day, want %q", got, failingForADay)
	}
	if n := f.p.count("/one.ts"); n > 16 {
		t.Errorf("a dead input was asked %d times in 31 hours", n)
	}
	// One open that works is enough, a viewer's too.
	c, _ := f.s.cachedChannelByID("news")
	f.s.recordSourceHealth("news", c.StreamSources[1], nil, true)
	if got := f.mark(t, "news"); got != "" {
		t.Fatalf("mark %q after it played", got)
	}
}

func TestWorkingBackupLeavesTheChannelUnmarked(t *testing.T) {
	f := newCheckFixture(t)
	f.channel(t, "film", "1", true, "/gone.ts", "/master.m3u8")
	f.p.say(http.StatusNotFound, "/gone.ts")
	f.run(t, 26*time.Hour)
	if got := f.mark(t, "film"); got != "" {
		t.Fatalf("mark %q with a backup that works", got)
	}
	if f.p.count("/media.m3u8") == 0 || f.p.count("/segment.ts") == 0 {
		t.Fatalf("an HLS input was not read to a segment: %v", f.p.asked)
	}
}

func TestRefusingProviderIsAskedSeldomAndMarksNothing(t *testing.T) {
	f := newCheckFixture(t)
	if _, err := f.s.ImportSource(t.Context(), Source{ID: "provider", Name: "Provider", Playlist: "#EXTM3U\n#EXTINF:-1,One\n" + f.p.URL + "/1.ts\n#EXTINF:-1,Two\n" + f.p.URL + "/2.ts\n#EXTINF:-1,Three\n" + f.p.URL + "/3.ts\n"}); err != nil {
		t.Fatal(err)
	}
	channels, err := f.s.Channels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range channels {
		f.s.noteTried(c)
	}
	f.p.say(http.StatusForbidden, "/1.ts", "/2.ts", "/3.ts")
	f.run(t, 10*time.Hour)
	if n := f.p.total(); n == 0 || n > 10 {
		t.Fatalf("a provider that refuses was asked %d times in 10 hours", n)
	}
	for _, c := range channels {
		if got := f.mark(t, c.ID); got != "" {
			t.Fatalf("a refused login marked a channel %q", got)
		}
	}
}

func TestViewerTakesTheLineOfARunningCheck(t *testing.T) {
	f := newCheckFixture(t)
	if _, err := f.s.ImportSource(t.Context(), Source{ID: "provider", Name: "Provider", Playlist: "#EXTM3U\n#EXTINF:-1,One\n" + f.p.URL + "/held.ts\n"}); err != nil {
		t.Fatal(err)
	}
	channels, err := f.s.Channels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c := channels[0]
	f.s.noteTried(c)

	checked := make(chan struct{})
	go func() {
		defer close(checked)
		f.s.checkNext(t.Context(), f.rest)
	}()
	<-f.p.held
	release, err := f.s.acquireProviderInput(t.Context(), providerSourceID(c, c.StreamSources[0]), "viewer", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	<-checked
	if h, _ := f.s.sourceHistory(c.ID, c.StreamSources[0]); h.LastError != "" || !h.DownSince.IsZero() || !h.Answered.IsZero() {
		t.Fatalf("a check that was cut off said something about the channel: %+v", h)
	}
}

// An event slot with nothing on is silent by design: a check leaves it alone and
// a viewer's failed press says nothing about it.
func TestSilentEventSlotIsNeitherCheckedNorMarked(t *testing.T) {
	f := newCheckFixture(t)
	c := f.channel(t, "PPV 03", "1", true, "/ppv.ts")
	f.p.say(http.StatusNotFound, "/ppv.ts")
	f.run(t, 3*time.Hour)
	for range 2 {
		f.s.recordSourceHealth(c.ID, c.StreamSources[0], providerResponseError(http.StatusNotFound), false)
		f.later.Add(int64(time.Hour))
	}
	if n, got := f.p.total(), f.mark(t, c.ID); n != 0 || got != "" {
		t.Fatalf("an empty slot: asked %d times, marked %q", n, got)
	}

	now := f.s.clockNow()
	for start, silent := range map[time.Duration]bool{-time.Hour: false, time.Hour: true, -3 * time.Hour: true} {
		game := Channel{ID: "game", Name: "Game", Tidy: &ChannelTidy{Event: &ChannelEvent{Start: now.Add(start), End: now.Add(start + 2*time.Hour)}}}
		if got := f.s.silentSlot(game, now); got != silent {
			t.Errorf("a game that starts in %s: silent %v", start, got)
		}
	}
}

// A check reads a few seconds: it decides the mark and never which input a
// viewer gets.
func TestCheckLeavesWhatPlaysLearned(t *testing.T) {
	f := newCheckFixture(t)
	c := f.channel(t, "news", "1", true, "/one.ts")
	src := c.StreamSources[0]
	history := func() SourceHistory {
		h, _ := f.s.sourceHistory(c.ID, src)
		return h
	}
	dead := providerResponseError(http.StatusNotFound)

	f.s.noteChecked(c.ID, src, dead)
	if h := history(); h.Failures != 0 || h.LastError != "" || !h.RetryAfter.IsZero() || h.DownSince.IsZero() {
		t.Fatalf("after a failed check: %+v", h)
	}

	// A check that answers ends a mark that a play began: a repaired channel
	// needn't wait for somebody to dare a press.
	f.s.recordSourceHealth(c.ID, src, dead, false)
	before := history()
	f.s.noteChecked(c.ID, src, nil)
	if h := history(); !h.DownSince.IsZero() || h.Failures != before.Failures || h.LastError != before.LastError || !h.RetryAfter.Equal(before.RetryAfter) {
		t.Fatalf("after a check answered: %+v, before %+v", h, before)
	}
}

func TestOneBrokenVariantOrEncryptedSegmentIsNoDeadChannel(t *testing.T) {
	f := newCheckFixture(t)
	f.channel(t, "film", "1", true, "/variants.m3u8")
	f.p.say(http.StatusNotFound, "/broken.ts")
	f.run(t, 26*time.Hour)
	if got := f.mark(t, "film"); got != "" || f.p.count("/segment.ts") == 0 {
		t.Fatalf("mark %q with a variant that works: %v", got, f.p.asked)
	}
	// An encrypted segment may begin with the first byte of a page.
	if errorPage([]byte{'<', 0x00, 0x9f, 0x13, 0xc2, 0x07, 0xee, 0x01}) || !errorPage([]byte("<html>channel offline</html>")) || !errorPage([]byte(`{"error":"offline"}`)) {
		t.Error("a page and encrypted media are told apart wrongly")
	}
}

func TestMarkEndsWithAnAnswerAndNeedsTwoFailuresOfOneOutage(t *testing.T) {
	f := newCheckFixture(t)
	f.s.failing = map[string]failingMark{"gone": {value: failingRecently}}
	f.s.noteChannelFailing("gone", nil) // not among the channels at hand
	if len(f.s.failing) != 0 {
		t.Error("a channel that played kept its mark")
	}

	var h SourceHistory
	now := f.s.clockNow()
	h.noteAnswer(now, "missing")
	now = now.Add(3 * 24 * time.Hour)
	h.noteAnswer(now, "missing")
	if h.dead(now) {
		t.Fatal("two glitches days apart made a dead input")
	}
	now = now.Add(deadApart)
	h.noteAnswer(now, "missing")
	if !h.dead(now) || h.DownAt.Sub(h.DownSince) != deadApart {
		t.Fatalf("two failures of one outage: %+v", h)
	}
}

func TestAnEarlierEventsFailuresAreNotTheNextEvents(t *testing.T) {
	f := newCheckFixture(t)
	c := f.channel(t, "game", "1", false, "/game.ts")
	if _, _, err := f.s.channelSnapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The guide loop reads the channels again after a change of a mark, and
	// that would take away the events set here.
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	kickOff := func() {
		now := f.s.clockNow()
		f.s.tidyIndex.Store(&tidyLookup{byID: map[string]*ChannelTidy{c.ID: {Event: &ChannelEvent{Start: now, End: now.Add(3 * time.Hour)}}}})
	}
	fail := func() {
		f.s.recordSourceHealth(c.ID, c.StreamSources[0], providerResponseError(http.StatusNotFound), false)
		f.later.Add(int64(deadApart))
	}
	kickOff()
	fail()
	fail()
	if got := f.s.channelFailing(c); got != failingRecently {
		t.Fatalf("mark %q during the event that fails", got)
	}
	f.later.Add(int64(48 * time.Hour))
	kickOff()
	f.s.setFailing(c)
	if got := f.s.channelFailing(c); got != "" {
		t.Fatalf("the next event starts marked %q", got)
	}
	fail()
	if got := f.s.channelFailing(c); got != "" {
		t.Fatalf("marked %q after one failure of the new event", got)
	}
	fail()
	if got := f.s.channelFailing(c); got != failingRecently {
		t.Fatalf("mark %q after the new event failed twice", got)
	}
}

// A line may be taken back before borrowLine has returned it.
func TestLineTakenBackBeforeTheReadBegan(t *testing.T) {
	read := &lineRead{cancel: func() {}}
	read.stop() // nothing runs, so there is nothing to wait for
	if read.begin() {
		t.Fatal("a read began on a line that was taken back")
	}
}

// An add-on's address usually leads on to the provider's own server.
func TestCheckFollowsAPluginChannelToAnotherHost(t *testing.T) {
	const edge = "https://edge.example/live.ts"
	var opened atomic.Int64
	s, c, src := pluginFollowupSource(t, nil, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != edge {
			res := followupResponse(req, "")
			res.StatusCode = http.StatusFound
			res.Header.Set("Location", edge)
			return res, nil
		}
		opened.Add(1)
		if got := req.Header.Get("User-Agent"); got != defaultUserAgent() {
			t.Errorf("the other server was asked as %q", got)
		}
		if req.Header.Get("Authorization") != "" || req.Header.Get("Referer") != "" {
			t.Error("the other server was told who asks")
		}
		return followupResponse(req, string(bytes.Repeat([]byte{0x47, 0, 0, 0}, checkEnough/4))), nil
	})
	headers := http.Header{"Authorization": {"Basic c2VjcmV0"}}
	if err := s.readStream(t.Context(), c, src, src.URL, headers); err != nil || opened.Load() != 1 {
		t.Fatalf("opened %d times: %v", opened.Load(), err)
	}
}
