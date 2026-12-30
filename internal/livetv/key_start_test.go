package livetv

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func keyStartTap() (*upstreamTap, func([]byte)) {
	tap := &upstreamTap{ring: make([]byte, 1<<20), ts: newTSSplicer(), active: map[*tapReader]struct{}{}, readers: 1}
	tap.cond = sync.NewCond(&tap.mu)
	return tap, func(b []byte) {
		tap.mu.Lock()
		defer tap.mu.Unlock()
		out, marks := tap.ts.feed(b, nil, tap.written)
		tap.writeLocked(out)
		tap.indexLocked(marks)
	}
}

// A connection joins between two keyframes. FFmpeg finds no picture size before
// the next one, so everybody who opens the input starts there, also the reader
// that comes after a sniff of the first bytes.
func TestATuneOpensAtTheFirstKeyframe(t *testing.T) {
	gen := &tsGen{cc: map[int]byte{}, gop: 50, dts: 900000}
	gen.next()
	tap, feed := keyStartTap()
	feed(gen.psi())
	for gen.frame < 50 {
		feed(gen.next())
	}
	if tap.opened(time.Hour) {
		t.Fatal("opened without a keyframe")
	}
	sniff := &inputGrant{steady: true}
	tap.resume = map[*inputGrant]tapResume{sniff: {}}
	key := tap.written
	for range 5 {
		feed(gen.next())
	}
	if !tap.opened(0) {
		t.Fatal("does not see the keyframe")
	}
	for name, g := range map[string]*inputGrant{"first reader": {}, "reader after the sniff": sniff} {
		tap.mu.Lock()
		at := tap.joinLocked(g, "")
		tap.mu.Unlock()
		// The packets of the frame before are still held when key is read.
		if at < key || at > key+4*tsPacket {
			t.Errorf("%s starts at %d, the keyframe is at %d", name, at, key)
		}
	}
}

func TestATuneDoesNotWaitForKeyframesThatCannotCome(t *testing.T) {
	video := func(kind int) func(*upstreamTap) {
		return func(tap *upstreamTap) {
			tap.ts.pmtSig, tap.ts.videoPID, tap.ts.videoType = "pmt", 0x100, byte(kind)
		}
	}
	for name, tc := range map[string]struct {
		set    func(*upstreamTap)
		waited time.Duration
		want   bool
	}{
		"H.264":                {video(0x1b), time.Hour, false},
		"HEVC":                 {video(0x24), time.Hour, false},
		"MPEG-2":               {video(0x02), time.Hour, false},
		"AVS2":                 {video(0xd2), 0, true},
		"VC-1":                 {video(0xea), 0, true},
		"radio":                {func(tap *upstreamTap) { tap.ts.pmtSig = "pmt" }, 0, true},
		"program not here yet": {func(*upstreamTap) {}, 0, false},
		"no program":           {func(*upstreamTap) {}, 2 * time.Second, true},
		"playlist":             {func(tap *upstreamTap) { tap.ts = nil }, 0, true},
		"file":                 {func(tap *upstreamTap) { tap.finite = true }, 0, true},
		"silent":               {func(tap *upstreamTap) { video(0x1b)(tap); tap.stalled = true }, 0, true},
		"broke off":            {func(tap *upstreamTap) { video(0x1b)(tap); tap.reconnects = 1 }, 0, true},
		"given up":             {func(tap *upstreamTap) { video(0x1b)(tap); tap.failed = true }, 0, true},
		"closed":               {func(tap *upstreamTap) { video(0x1b)(tap); tap.closed = true }, 0, true},
	} {
		tap, _ := keyStartTap()
		tc.set(tap)
		if got := tap.opened(tc.waited); got != tc.want {
			t.Errorf("%s: opened = %t, want %t", name, got, tc.want)
		}
	}
}

// Nobody reads the connection while the tune waits. It must not close as idle,
// and a provider that never sends a keyframe does not hold the tune for good.
func TestTheWaitForAKeyframeKeepsTheConnectionAndEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tap, _ := keyStartTap()
		tap.readers = 0
		tap.ts.pmtSig, tap.ts.videoPID, tap.ts.videoType = "pmt", 0x100, 0x1b
		s, ss := &Service{}, &session{}
		s.inputRelay.bySess = map[*session]*inputGrant{ss: {ctx: t.Context(), tap: tap}}
		done := make(chan bool, 1)
		go func() { done <- s.awaitOpeningKey(t.Context(), ss, copyCutWait) }()
		time.Sleep(copyCutWait - time.Second)
		synctest.Wait()
		tap.mu.Lock()
		closed, readers := tap.closed, tap.readers
		tap.mu.Unlock()
		if closed || readers != 1 || len(done) != 0 {
			t.Fatalf("closed %t, readers %d, ended %d", closed, readers, len(done))
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(done) != 1 || <-done {
			t.Fatal("the wait has no end")
		}
		tap.mu.Lock()
		defer tap.mu.Unlock()
		if tap.readers != 0 {
			t.Fatalf("readers %d after the wait", tap.readers)
		}
		tap.idle.Stop()
	})
}

type probedAdmission struct {
	admissionTranscoder
	probed chan struct{}
}

func (p probedAdmission) ProbeLive(ctx context.Context, input string) (*core.MediaInfo, error) {
	select {
	case p.probed <- struct{}{}:
	default:
	}
	return p.admissionTranscoder.ProbeLive(ctx, input)
}

// A channel whose viewers share one encoder waits for the keyframe as well.
// Its decoder would spend the whole time for the first picture without one.
func TestASharedOutputOpensAtTheFirstKeyframe(t *testing.T) {
	probed := make(chan struct{}, 1)
	early := make(chan bool, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		gen := &tsGen{cc: map[int]byte{}, gop: 50, dts: 900000}
		gen.next()
		w.Write(gen.psi())
		for gen.frame < 50 {
			w.Write(gen.next())
		}
		w.(http.Flusher).Flush()
		select {
		case <-probed:
			early <- true
		case <-time.After(time.Second):
			early <- false
		case <-r.Context().Done():
		}
		for range 10 {
			w.Write(gen.next())
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer up.Close()
	s := testService(t, Options{Transcoder: probedAdmission{probed: probed}, HTTPClient: up.Client()})
	c, err := s.SaveChannel(t.Context(), Channel{Name: "A", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/a.ts"})
	if err != nil {
		t.Fatal(err)
	}
	admitted, code, _, err := s.admitSteady(t.Context(), c)
	if err != nil || code != "" || admitted == nil || admitted.link == nil {
		t.Fatalf("not admitted: %v %s", err, code)
	}
	defer admitted.link.close(s)
	if <-early {
		t.Fatal("looked at the input before its first keyframe")
	}
}

type startingTranscoder struct{ decisionTranscoder }

func (startingTranscoder) ProbeLive(ctx context.Context, input string) (*core.MediaInfo, error) {
	return admissionTranscoder{}.ProbeLive(ctx, input)
}

func (startingTranscoder) StartHLS(context.Context, core.HLSRequest) (core.HLSSession, error) {
	now := time.Now()
	return &timedRelayHLS{seg1At: now, seg2At: now.Add(time.Second)}, nil
}

// pacedInputs are channels that send 25 pictures a second. Only good has
// keyframes.
type pacedInputs struct {
	mu            sync.Mutex
	opened, ended map[string]time.Time
	openings      map[string]int
	again         func(path string, opening int) (status, gop int) // from the second opening on
}

func (p *pacedInputs) RoundTrip(r *http.Request) (*http.Response, error) {
	path := r.URL.Path
	p.mu.Lock()
	p.opened[path] = time.Now()
	if p.openings == nil {
		p.openings = map[string]int{}
	}
	p.openings[path]++
	opening := p.openings[path]
	p.mu.Unlock()
	status, gop := http.StatusOK, 1<<30
	if p.again != nil && opening > 1 {
		status, gop = p.again(path, opening)
	}
	if path == "/late.ts" && !sleepCtx(r.Context(), 2*time.Second) { // all the others have given way by then
		return nil, r.Context().Err()
	}
	if path == "/gone.ts" || path == "/late.ts" {
		status = http.StatusNotFound
	}
	if path == "/refused.ts" {
		return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	}
	if path == "/full.ts" {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("Too many connections")), Request: r}, nil
	}
	if status != http.StatusOK {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	}
	body, feed := io.Pipe()
	go func() {
		gen := &tsGen{cc: map[int]byte{}, gop: gop, dts: 900000}
		if path == "/good.ts" {
			gen.gop = 25
		}
		gen.next()
		feed.Write(gen.psi())
		for {
			if _, err := feed.Write(gen.next()); err != nil || !sleepCtx(r.Context(), 40*time.Millisecond) {
				break
			}
		}
		feed.CloseWithError(io.ErrUnexpectedEOF)
		p.mu.Lock()
		p.ended[path] = time.Now()
		p.mu.Unlock()
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"video/mp2t"}}, Body: body, Request: r}, nil
}

// An input that sends and never brings a keyframe gives way to its backup
// within 15 s. Whoever leaves while it is waited for frees the connection at
// that moment.
func TestTheWaitForAKeyframeEndsForTheBackupAndTheViewer(t *testing.T) {
	for name, leaves := range map[string]time.Duration{"backup": 0, "the viewer leaves": 5 * time.Second} {
		t.Run(name, func(t *testing.T) {
			db, err := store.OpenPath(context.Background(), filepath.Join(t.TempDir(), "ether.db")) // a bubble cannot own a PostgreSQL connection
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			synctest.Test(t, func(t *testing.T) {
				inputs := &pacedInputs{opened: map[string]time.Time{}, ended: map[string]time.Time{}}
				s := testService(t, Options{DB: db, HTTPClient: &http.Client{Transport: inputs}, Transcoder: &startingTranscoder{}, Now: time.Now})
				defer func() {
					s.Close()
					time.Sleep(time.Minute) // a stand-in that could not be made sleeps before the next try
				}()
				s.inputRelay.host = "127.0.0.1:1"
				s.inputRelay.grants = map[[sha256.Size]byte]*inputGrant{}
				s.inputRelay.bySess = map[*session]*inputGrant{}
				c, err := s.SaveChannel(context.Background(), Channel{Name: "A", Number: "1", Kind: "iptv", Enabled: true, PlaybackMode: PlaybackCopyFirst, StreamSources: []StreamSource{
					{ID: "none", URL: "http://p.invalid/none.ts", Enabled: true}, {ID: "good", URL: "http://p.invalid/good.ts", Enabled: true}}})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if leaves > 0 {
					time.AfterFunc(leaves, cancel)
				}
				began := time.Now()
				u := &core.User{ID: 1, IsOwner: true}
				info, err := s.Tune(ctx, u, c.ID, core.ClientCaps{ClientID: "x", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}})
				took := time.Since(began)
				synctest.Wait()
				inputs.mu.Lock()
				defer inputs.mu.Unlock()
				if leaves > 0 {
					if !errors.Is(err, context.Canceled) || took != leaves {
						t.Fatalf("left at %s: %v after %s", leaves, err, took)
					}
					if inputs.ended["/none.ts"].Sub(began) != leaves || !inputs.opened["/good.ts"].IsZero() {
						t.Fatalf("connection ended at %s, backup opened at %s", inputs.ended["/none.ts"].Sub(began), inputs.opened["/good.ts"])
					}
					return
				}
				if err != nil || info.ActiveSourceID != "good" {
					t.Fatalf("no picture from the backup: %v, input %q", err, info.ActiveSourceID)
				}
				if at := inputs.opened["/good.ts"].Sub(began); at > 15*time.Second {
					t.Fatalf("the backup was asked after %s", at)
				}
				if took > 17*time.Second {
					t.Fatalf("started after %s", took)
				}
			})
		})
	}
}

func namedInputs(url string, names []string) (out []StreamSource) {
	for _, name := range names {
		out = append(out, StreamSource{ID: name, URL: fmt.Sprintf(url, name), Enabled: true})
	}
	return out
}

// A channel can keep its keyframes in a way that Ether does not see, on every one of
// its inputs. FFmpeg may play it all the same, so the last input that works is not
// given up, wherever it stands in the list.
func TestTheLastInputIsTriedWithoutAKeyframe(t *testing.T) {
	for name, tc := range map[string]struct {
		shared bool
		inputs []string
	}{
		"own output":                              {inputs: []string{"none", "none2"}},
		"own output, the second is gone":          {inputs: []string{"none", "gone"}},
		"own output, the first is gone":           {inputs: []string{"gone", "none"}},
		"shared output":                           {shared: true, inputs: []string{"none", "none2"}},
		"shared output, the second is gone":       {shared: true, inputs: []string{"none", "gone"}},
		"shared output, the first is gone":        {shared: true, inputs: []string{"gone", "none"}},
		"shared output, the last of four is gone": {shared: true, inputs: []string{"none", "none2", "none3", "late"}},
	} {
		t.Run(name, func(t *testing.T) {
			db, err := store.OpenPath(context.Background(), filepath.Join(t.TempDir(), "ether.db")) // a bubble cannot own a PostgreSQL connection
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			synctest.Test(t, func(t *testing.T) {
				inputs := &pacedInputs{opened: map[string]time.Time{}, ended: map[string]time.Time{}}
				o := Options{DB: db, HTTPClient: &http.Client{Transport: inputs}, Transcoder: &startingTranscoder{}, Now: time.Now}
				if tc.shared {
					o.Transcoder = probedAdmission{probed: make(chan struct{}, 9)}
				}
				s := testService(t, o)
				defer func() {
					s.Close()
					time.Sleep(time.Minute)
				}()
				s.inputRelay.host = "127.0.0.1:1"
				s.inputRelay.grants = map[[sha256.Size]byte]*inputGrant{}
				s.inputRelay.bySess = map[*session]*inputGrant{}
				c, err := s.SaveChannel(context.Background(), Channel{Name: name, Number: "1", Kind: "iptv", Enabled: true, PlaybackMode: PlaybackCopyFirst, StreamSources: namedInputs("http://p.invalid/%s.ts", tc.inputs)})
				if err != nil {
					t.Fatal(err)
				}
				if tc.shared {
					admitted, code, _, err := s.admitSteady(context.Background(), c)
					if err != nil || code != "" || admitted == nil || admitted.link == nil {
						t.Fatalf("does not start: %v %s", err, code)
					}
					admitted.link.close(s)
					return
				}
				if _, err := s.Tune(context.Background(), &core.User{ID: 1, IsOwner: true}, c.ID, core.ClientCaps{ClientID: "x", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}); err != nil {
					t.Fatalf("does not start: %v", err)
				}
			})
		})
	}
}

// noOutput probes an input, but its output does not begin.
type noOutput struct{ startingTranscoder }

func (noOutput) StartHLS(context.Context, core.HLSRequest) (core.HLSSession, error) {
	return nil, errors.New("the converter does not start")
}

// The input that gave way gets one turn more when the one behind it is dead, and never
// a third, however the second ends: a provider ends the account of somebody who opens
// a stream again and again.
func TestAnInputThatGaveWayGetsOneTurnMore(t *testing.T) {
	for name, tc := range map[string]struct {
		status, gop int
		lost        bool // an address is not to be had again
		transcoder  core.Transcoder
		openings    int      // of all the inputs without a keyframe
		inputs      []string // none and gone if empty
	}{
		"refused":                      {status: http.StatusForbidden, transcoder: &startingTranscoder{}, openings: 2},
		"gone":                         {status: http.StatusNotFound, transcoder: &startingTranscoder{}, openings: 2},
		"no address":                   {lost: true, transcoder: &startingTranscoder{}, openings: 1},
		"a keyframe, and no output":    {status: http.StatusOK, gop: 25, transcoder: &noOutput{}, openings: 2},
		"no keyframe again, no output": {status: http.StatusOK, gop: 1 << 30, transcoder: &noOutput{}, openings: 2},
		"shared, refused":              {status: http.StatusForbidden, transcoder: probedAdmission{probed: make(chan struct{}, 9)}, inputs: []string{"none", "none2", "none3", "late"}, openings: 4},
		// The last of the three knows that it is the last and goes on in its one opening.
		"shared, the dead one first": {status: http.StatusForbidden, transcoder: probedAdmission{probed: make(chan struct{}, 9)}, inputs: []string{"gone", "none", "none2", "none3"}, openings: 3},
		"shared, no address":         {lost: true, transcoder: probedAdmission{probed: make(chan struct{}, 9)}, inputs: []string{"none", "none2", "none3", "late"}, openings: 3},
	} {
		t.Run(name, func(t *testing.T) {
			db, err := store.OpenPath(context.Background(), filepath.Join(t.TempDir(), "ether.db")) // a bubble cannot own a PostgreSQL connection
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if tc.inputs == nil {
				tc.inputs = []string{"none", "gone"}
			}
			synctest.Test(t, func(t *testing.T) {
				inputs := &pacedInputs{opened: map[string]time.Time{}, ended: map[string]time.Time{}, again: func(string, int) (int, int) { return tc.status, tc.gop }}
				s := testService(t, Options{DB: db, HTTPClient: &http.Client{Transport: inputs}, Transcoder: tc.transcoder, Now: time.Now})
				defer func() {
					s.Close()
					time.Sleep(time.Minute)
				}()
				s.inputRelay.host = "127.0.0.1:1"
				s.inputRelay.grants = map[[sha256.Size]byte]*inputGrant{}
				s.inputRelay.bySess = map[*session]*inputGrant{}
				s.pluginStreamClient = &http.Client{Transport: inputs}
				s.SetPluginStreamURLAuthorizer(func(ctx context.Context, _ string, _ *url.URL, _ *url.URL, _ func(string) bool) (context.Context, bool, bool, error) {
					return ctx, true, false, nil
				})
				var asked sync.Map
				s.SetStreamOpener(func(_ context.Context, _ Channel, src StreamSource) (OpenedStream, error) {
					if _, again := asked.LoadOrStore(src.ID, true); again && tc.lost {
						return OpenedStream{}, core.ErrNotAvailable
					}
					return OpenedStream{URL: "http://p.invalid/" + src.ID + ".ts"}, nil
				})
				c, err := s.SaveChannel(context.Background(), Channel{Name: "A", Number: "1", Kind: "iptv", Enabled: true, PlaybackMode: PlaybackCopyFirst, StreamSources: namedInputs("plugin://x/%s", tc.inputs)})
				if err != nil {
					t.Fatal(err)
				}
				if _, shared := tc.transcoder.(probedAdmission); shared {
					admitted, _, _, _ := s.admitSteady(context.Background(), c)
					if admitted != nil && admitted.link != nil {
						admitted.link.close(s)
					}
				} else if _, err := s.Tune(context.Background(), &core.User{ID: 1, IsOwner: true}, c.ID, core.ClientCaps{ClientID: "x", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}); err == nil {
					t.Fatal("it starts")
				}
				inputs.mu.Lock()
				defer inputs.mu.Unlock()
				all := 0
				for path, n := range inputs.openings {
					if dead := path == "/gone.ts" || path == "/late.ts"; dead && n != 1 || n > 2 {
						t.Fatalf("%s was opened %d times: %v", path, n, inputs.openings)
					} else if !dead {
						all += n
					}
				}
				if all != tc.openings {
					t.Fatalf("openings: %v, want %d", inputs.openings, tc.openings)
				}
			})
		})
	}
}

// One input sends, but without a keyframe Ether can see, and the other answers in text
// that its account is full. The one that sends is played, whatever their order, and
// nobody waits until the full one has been asked five times.
func TestAnInputThatSendsGoesBeforeOneThatRefusesInText(t *testing.T) {
	for name, tc := range map[string]struct {
		shared bool
		inputs []string
		full   int // openings of the full one
	}{
		"own output":                        {inputs: []string{"none", "full"}, full: 1},
		"own output, the full one first":    {inputs: []string{"full", "none"}, full: 2},
		"shared output":                     {shared: true, inputs: []string{"none", "full"}, full: 1},
		"shared output, the full one first": {shared: true, inputs: []string{"full", "none"}, full: 2},
	} {
		t.Run(name, func(t *testing.T) {
			db, err := store.OpenPath(context.Background(), filepath.Join(t.TempDir(), "ether.db")) // a bubble cannot own a PostgreSQL connection
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			synctest.Test(t, func(t *testing.T) {
				inputs := &pacedInputs{opened: map[string]time.Time{}, ended: map[string]time.Time{}}
				o := Options{DB: db, HTTPClient: &http.Client{Transport: inputs}, Transcoder: &startingTranscoder{}, Now: time.Now}
				if tc.shared {
					o.Transcoder = probedAdmission{probed: make(chan struct{}, 9)}
				}
				s := testService(t, o)
				defer func() {
					s.Close()
					time.Sleep(time.Minute)
				}()
				s.inputRelay.host = "127.0.0.1:1"
				s.inputRelay.grants = map[[sha256.Size]byte]*inputGrant{}
				s.inputRelay.bySess = map[*session]*inputGrant{}
				c, err := s.SaveChannel(context.Background(), Channel{Name: name, Number: "1", Kind: "iptv", Enabled: true, PlaybackMode: PlaybackCopyFirst, StreamSources: namedInputs("http://p.invalid/%s.ts", tc.inputs)})
				if err != nil {
					t.Fatal(err)
				}
				began := time.Now()
				if tc.shared {
					admitted, code, _, err := s.admitSteady(context.Background(), c)
					if err != nil || code != "" || admitted == nil || admitted.link == nil {
						t.Errorf("does not start: %v %s", err, code)
					} else {
						defer admitted.link.close(s)
					}
				} else if _, err := s.Tune(context.Background(), &core.User{ID: 1, IsOwner: true}, c.ID, core.ClientCaps{ClientID: "x", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}); err != nil {
					t.Errorf("does not start: %v", err)
				}
				took := time.Since(began)
				inputs.mu.Lock()
				defer inputs.mu.Unlock()
				t.Logf("after %s, openings %v", took, inputs.openings)
				if inputs.openings["/none.ts"] > 2 || inputs.openings["/full.ts"] > tc.full {
					t.Errorf("openings: %v", inputs.openings)
				}
			})
		})
	}
}

// An input that failed a moment ago is asked when the others bring nothing. When its
// account is full just then, its place is waited for like that of any other. And the
// input that sent gets its one turn more also where the provider allows one connection.
func TestTheLastInputsWaitForAPlaceToo(t *testing.T) {
	for name, tc := range map[string]struct {
		inputs []string
		rests  string        // the input that failed a moment ago
		full   time.Duration // how long its account stays full
		one    bool          // all inputs on one login with one connection
		plays  string
	}{
		"the resting one is well":         {inputs: []string{"refused", "good"}, rests: "good", plays: "good"},
		"the resting one is full for 2 s": {inputs: []string{"refused", "good"}, rests: "good", full: 2 * time.Second, plays: "good"},
		"one connection for both":         {inputs: []string{"none", "gone"}, one: true, plays: "none"},
	} {
		t.Run(name, func(t *testing.T) {
			db, err := store.OpenPath(context.Background(), filepath.Join(t.TempDir(), "ether.db")) // a bubble cannot own a PostgreSQL connection
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			synctest.Test(t, func(t *testing.T) {
				inputs := &pacedInputs{opened: map[string]time.Time{}, ended: map[string]time.Time{}}
				s := testService(t, Options{DB: db, HTTPClient: &http.Client{Transport: inputs}, Transcoder: &startingTranscoder{}, Now: time.Now})
				defer func() {
					s.Close()
					time.Sleep(time.Minute)
				}()
				s.inputRelay.host = "127.0.0.1:1"
				s.inputRelay.grants = map[[sha256.Size]byte]*inputGrant{}
				s.inputRelay.bySess = map[*session]*inputGrant{}
				sources := namedInputs("http://p.invalid/%s.ts", tc.inputs)
				for i := range sources {
					login := sources[i].ID
					if tc.one {
						login = "one"
					}
					sources[i].AuthSourceID = login
					if _, err := s.ImportSource(context.Background(), Source{ID: login, Name: login, Playlist: "#EXTM3U\n#EXTINF:-1,News\n" + sources[i].URL + "\n"}); err != nil {
						t.Fatal(err)
					}
					entry, err := s.sourceEntry(context.Background(), login)
					if err != nil {
						t.Fatal(err)
					}
					entry.limit, entry.slotWait = 1, 10*time.Second
					s.setSourceEntry(login, entry)
				}
				c, err := s.SaveChannel(context.Background(), Channel{Name: name, Number: "1", Kind: "iptv", Enabled: true, OwnerStreamSources: true, PlaybackMode: PlaybackCopyFirst, StreamSources: sources})
				if err != nil {
					t.Fatal(err)
				}
				for _, src := range c.StreamSources {
					if src.ID == tc.rests {
						s.recordSourceHealth(c.ID, src, providerResponseError(http.StatusServiceUnavailable), false)
					}
				}
				if tc.full > 0 {
					release, err := s.holdProviderInput(tc.rests, "another channel", 1)
					if err != nil {
						t.Fatal(err)
					}
					time.AfterFunc(tc.full, release)
				}
				began := time.Now()
				info, err := s.Tune(context.Background(), &core.User{ID: 1, IsOwner: true}, c.ID, core.ClientCaps{ClientID: "x", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}})
				took := time.Since(began)
				inputs.mu.Lock()
				defer inputs.mu.Unlock()
				t.Logf("plays %q after %s, openings %v, %v", info.ActiveSourceID, took, inputs.openings, err)
				if err != nil || info.ActiveSourceID != tc.plays {
					t.Errorf("plays %q, want %q: %v", info.ActiveSourceID, tc.plays, err)
				}
			})
		})
	}
}

func TestWhoEndedATune(t *testing.T) {
	left, leave := context.WithCancel(context.Background())
	leave()
	moved, move := context.WithCancelCause(context.Background())
	move(errDeviceSwitchSuperseded)
	stopped := &session{}
	stopped.viewerStopped.Store(true)
	ours := fmt.Errorf("start: %w", context.Canceled)
	for name, tc := range map[string]struct {
		request, switched context.Context
		ss                *session
		err               error
		viewer            bool
		code              string
	}{
		"the request ended":                 {left, nil, nil, ours, true, "cancelled"},
		"another channel followed":          {t.Context(), moved, nil, ours, true, "cancelled"},
		"Stop":                              {t.Context(), t.Context(), stopped, ours, true, "cancelled"},
		"our limit cancelled the work":      {t.Context(), t.Context(), &session{}, ours, false, "timeout"},
		"our limit, told by an inner error": {t.Context(), nil, nil, &TuneError{Code: "cancelled", cause: context.Canceled}, false, "timeout"},
		"no free connection":                {t.Context(), nil, &session{}, ErrProviderBusy, false, "provider_busy"},
	} {
		s := &Service{ctx: context.Background()}
		viewer, err := s.tuneEnd(tc.request, tc.switched, tc.ss, tc.err)
		if got := Diagnose("tune", err).Code; viewer != tc.viewer || got != tc.code {
			t.Errorf("%s: viewer %t, %s; want %t, %s", name, viewer, got, tc.viewer, tc.code)
		}
	}
}

// Nobody can ask for a picture before the tune has ended, and then the player
// has its full time.
func TestATuneAtWorkIsNotAnAbandonedViewer(t *testing.T) {
	began := time.Unix(1_000_000, 0)
	s := &Service{}
	ss := &session{info: SessionInfo{StartedAt: began}, last: began, startupCancel: func() {}}
	expired := func(after time.Duration) bool { return s.sessionLivenessLocked(ss, began.Add(after)).Expired }
	if expired(30*time.Second) || expired(longestTune-time.Second) {
		t.Fatal("a tune at work was ended")
	}
	if !expired(longestTune + time.Second) {
		t.Fatal("a tune that hangs is never ended")
	}
	ss.ready, ss.readyAt = true, began.Add(25*time.Second)
	if expired(40 * time.Second) {
		t.Fatal("the player had no time to ask")
	}
	if !expired(25*time.Second + 21*time.Second) {
		t.Fatal("an abandoned viewer stays")
	}
}

func TestAnInputDoesNotRestForOurLimit(t *testing.T) {
	timeout := func(first error) *TuneError {
		return ownedStartError("timeout", context.DeadlineExceeded, first)
	}
	for name, tc := range map[string]struct {
		attempt *TuneError
		only    bool
		want    bool
	}{
		"nothing wrong with it":                     {timeout(nil), false, true},
		"FFmpeg found fault, the only input":        {timeout(errors.New("no picture size")), true, true},
		"FFmpeg found fault, another one can start": {timeout(errors.New("no picture size")), false, false},
		"refused": {providerResponseError(http.StatusForbidden), true, false},
	} {
		if got := endedByOurLimit(tc.attempt, tc.only); got != tc.want {
			t.Errorf("%s: %t", name, got)
		}
	}
	for name, tc := range map[string]struct {
		h    UpstreamHealth
		want bool
	}{
		"sends":     {UpstreamHealth{Kind: "ts"}, true},
		"came back": {UpstreamHealth{Kind: "ts", Reconnects: 1}, false},
		"stands":    {UpstreamHealth{Kind: "ts", Stalled: true}, false},
		"given up":  {UpstreamHealth{Kind: "ts", Failed: true}, false},
		"playlist":  {UpstreamHealth{Kind: "hls"}, false},
	} {
		if tc.h.sending() != tc.want {
			t.Errorf("%s: sending = %t", name, !tc.want)
		}
	}
}
