package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type refusedLease struct {
	flowLease
	refused, gone atomic.Bool
	goneAt        atomic.Int64
	missed        chan struct{}
}

func (l *refusedLease) EncoderInputWaitingForData() bool { return false }
func (l *refusedLease) EncoderInputGone() bool           { return l.gone.Load() }
func (l *refusedLease) EncoderInputGoneSince(began time.Time) bool {
	return l.gone.Load() && !time.Unix(0, l.goneAt.Load()).Before(began)
}
func (l *refusedLease) EncoderInputMissed() { l.missed <- struct{}{} }

func (l *refusedLease) EncoderInputRefused() bool { return l.refused.Load() }

// The server of the film refuses for a while and the input waits for it. The encoder
// isn't stalled: a new one would get no more.
func TestEncoderIsNotStalledWhileItsSourceRefuses(t *testing.T) {
	s, r, _ := burnWatchSession(t, false, false, time.Minute, 100)
	lease := &refusedLease{}
	lease.refused.Store(true)
	r.inputWait = lease
	if stalledAfter(s, r) {
		t.Fatal("the encoder was taken for stalled while its source refuses")
	}
	lease.refused.Store(false)
	if !stalledAfter(s, r) {
		t.Fatal("an encoder without progress is not found any more")
	}
}

type refusedStream struct {
	*testEncoderInput
	refused atomic.Bool
}

func (l *refusedStream) EncoderInputRefused() bool { return l.refused.Load() }

// The same for a film that is one long response.
func TestStreamStartWaitsForARefusingSource(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{})
	m.opts.stallTimeout = 20 * time.Millisecond
	started := make(chan *fakeProc, 1)
	m.runner = retirementRunner{Runner: fr, start: func(Command) (Process, error) {
		p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
		go func() { <-p.kill; close(p.done) }()
		started <- p
		return p, nil
	}}
	input := "http://127.0.0.1/source"
	lease := &refusedStream{testEncoderInput: newTestEncoderInput(input, false)}
	lease.refused.Store(true)
	hs, _, err := m.StartHLSOwned(context.Background(), core.HLSRequest{SessionID: "refused", InputURL: input, InputLease: lease, Info: httpInfo(),
		Decision: core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true, SubtitleStream: -1, Container: "mkv"}, Protocol: core.ProtocolHTTP})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		hs.(*httpSession).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}()
	p := <-started
	select {
	case <-p.done:
		t.Fatal("FFmpeg was ended while its source refuses")
	case <-time.After(200 * time.Millisecond):
	}
	lease.refused.Store(false)
	<-served
}

// The same with hardware decoding, at the start and in the middle: the graphics card is
// not to blame. When the bytes come again, the encoder has its whole time for a picture.
func TestHardwareDecodeWaitsForARefusingSource(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("started=%v", started), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const timeout = 15 * time.Second
				p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
				go func() { <-p.kill; close(p.done) }()
				pr, _ := io.Pipe()
				reader := &decodePipeReader{PipeReader: pr}
				reader.started.Store(started)
				reader.waitSince.Store(time.Now().UnixNano())
				lease := &refusedStream{testEncoderInput: newTestEncoderInput("http://127.0.0.1/source", false)}
				lease.refused.Store(true)
				ended := watchHTTPDecode(p, reader, &decodeCorruption{ready: make(chan struct{})}, decodeInput{local: true}, lease, timeout, &tailBuffer{})
				running := func(when string) {
					t.Helper()
					synctest.Wait()
					select {
					case <-ended:
						t.Fatal("FFmpeg was ended " + when)
					default:
					}
				}
				time.Sleep(time.Minute)
				running("while its source refuses")
				lease.refused.Store(false)
				time.Sleep(timeout - 2*time.Second)
				running("soon after the bytes came again")
				time.Sleep(3 * time.Second)
				synctest.Wait()
				select {
				case <-ended:
				default:
					t.Fatal("an encoder that hangs is not found any more")
				}
			})
		})
	}
}

// The server doesn't come back and FFmpeg ends as if the film were over. The player has
// what was made; whoever asks for more is told, and no other encoder is begun. While the
// player has more to play, the rest is only put off: the server may be back by then.
func TestConversionEndsWhenItsSourceDoesNotComeBack(t *testing.T) {
	for _, near := range []bool{true, false} {
		for _, exit := range []error{nil, errors.New("exit status 1")} {
			t.Run(fmt.Sprintf("near=%v/%v", near, exit), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					fr := newFakeRunner()
					m := newTestManager(t, fr, config.Transcode{})
					m.opts.maxAhead = time.Minute
					lease := &refusedLease{missed: make(chan struct{}, 2)}
					lease.gone.Store(true)
					p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{}), err: exit}
					close(p.done)
					r := &run{proc: p, inputWait: lease, produced: 40, maxDone: 39}
					s := &Session{m: m, log: slog.Default(), cur: r, total: 200, endSeg: -1, resumeAt: -1, segDur: 4 * time.Second, inflight: map[int]int{}, lastReq: 39, changed: make(chan struct{}), done: []map[int]bool{{}}}
					if !near {
						s.lastReq = 2
					}
					before := len(fr.runCalls)
					s.finish(r)
					if len(fr.runCalls) != before || s.inputFailed != near || near != errors.Is(s.failErr, errInputExhausted) || !near && s.resumeAt != 40 {
						t.Fatalf("%d encoders begun, input failed=%v, %v, goes on at %d", len(fr.runCalls)-before, s.inputFailed, s.failErr, s.resumeAt)
					}
					synctest.Wait()
					if len(lease.missed) != 0 {
						t.Fatal("the player has not missed anything yet")
					}
					if !near {
						return
					}
					for range 2 { // it asks again
						w := httptest.NewRecorder()
						s.ServeSegment(w, httptest.NewRequest("GET", "/40.ts", nil), 40)
						if w.Code != http.StatusBadGateway {
							t.Fatalf("the missing piece is answered with %d", w.Code)
						}
					}
					synctest.Wait()
					if len(lease.missed) != 1 {
						t.Fatalf("told %d times that the player missed something, want once", len(lease.missed))
					}
				})
			})
		}
	}
}

// The length of the film isn't known and the playlist grows. It never lists the missing
// piece: a player that has asked for the last one asks for the list again.
func TestAGrowingListTellsThatItsSourceDoesNotComeBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestManager(t, newFakeRunner(), config.Transcode{})
		m.opts.maxAhead = time.Minute
		lease := &refusedLease{missed: make(chan struct{}, 2)}
		lease.gone.Store(true)
		p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{}), err: errors.New("exit status 1")}
		close(p.done)
		r := &run{proc: p, inputWait: lease, produced: 40, maxDone: 39}
		s := &Session{m: m, log: slog.Default(), cur: r, endSeg: -1, resumeAt: -1, segDur: 4 * time.Second, inflight: map[int]int{}, lastReq: 37, changed: make(chan struct{}),
			proto: core.ProtocolHLS, done: []map[int]bool{{}}}
		for n := range 40 {
			s.done[0][n] = true
		}
		s.finish(r)
		if !s.inputFailed {
			t.Fatal("the conversion has not ended")
		}
		for _, c := range []struct{ at, told int }{{37, 0}, {39, 1}, {39, 1}} {
			s.lastReq = c.at
			s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest("GET", "/index.m3u8", nil))
			synctest.Wait()
			if len(lease.missed) != c.told {
				t.Fatalf("told %d times with the player at %d, want %d", len(lease.missed), c.at, c.told)
			}
		}
	})
}

// The rest was put off, the player arrives, and the server is still away: the new encoder
// ends without a piece.
func TestQualitiesAreNotBlamedForAServerThatIsAway(t *testing.T) {
	for _, hw := range []bool{true, false} {
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{})
		m.opts.maxAhead = time.Minute
		lease := &refusedLease{missed: make(chan struct{}, 1)}
		lease.gone.Store(true)
		p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{}), err: errors.New("exit status 1")}
		close(p.done)
		info := core.MediaInfo{Duration: 800 * time.Second, Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 1920, Height: 1080, FrameRate: 24}}}
		dec := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264"}
		r := &run{proc: p, inputWait: lease, startSeg: 40, hw: hw, spec: runSpec{Info: info, Decision: dec}}
		r.stderr = newTailBuffer(10)
		r.stderr.add("[http @ 0x1] Stream ends prematurely at 900000, should be 9000000")
		r.stderr.add("[out#0/hls] Output file is empty, nothing was encoded")
		if hw {
			r.spec.Accel = core.HWAccel{Name: AccelVideoToolbox, Encoders: []string{"h264_videotoolbox"}}
		}
		s := &Session{m: m, log: slog.Default(), cur: r, total: 200, endSeg: -1, resumeAt: -1, segDur: 4 * time.Second, inflight: map[int]int{40: 1}, lastReq: 40, changed: make(chan struct{}),
			adaptiveHLS: true, proto: core.ProtocolHLS, info: info, decision: dec, rungs: []rung{{decision: dec}, {decision: dec}}}
		s.finish(r)
		if !s.inputFailed || len(s.failedRungRoutes)+len(s.failedRungs) > 0 {
			t.Errorf("hw=%v: input failed=%v, blamed %v %v", hw, s.inputFailed, s.failedRungRoutes, s.failedRungs)
		}
	}
}

// A player gives up on a piece after half a minute and asks again, and with several
// qualities that replaces the encoder. None lives until FFmpeg ends by itself. The film
// ends all the same, at the same time as with one quality, and begins no other encoder.
func TestFilmEndsAlthoughEachRequestReplacesItsEncoder(t *testing.T) {
	for _, qualities := range []int{1, 4} {
		t.Run(fmt.Sprint(qualities), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fr := newFakeRunner()
				m := newTestManager(t, fr, config.Transcode{})
				m.opts.maxAhead, m.opts.stallTimeout = time.Minute, 30*time.Second
				lease := &refusedLease{missed: make(chan struct{}, 1)}
				s := &Session{m: m, log: slog.Default(), total: 200, endSeg: -1, resumeAt: -1, segDur: 4 * time.Second, inflight: map[int]int{37: 1}, lastReq: 37, changed: make(chan struct{}),
					proto: core.ProtocolHLS, adaptiveHLS: qualities > 1, rungs: make([]rung, qualities)}
				began := time.Now()
				var w runWatchdog
				var procs []*fakeProc
				run37 := func() {
					s.mu.Lock()
					defer s.mu.Unlock()
					s.stopRunForLocked("asked again")
					p := &fakeProc{done: make(chan struct{}), kill: make(chan struct{})}
					go func() { <-p.kill; close(p.done) }()
					procs = append(procs, p)
					s.cur, w = &run{proc: p, inputWait: lease, startSeg: 37, started: time.Now(), seq: len(procs), stderr: newTailBuffer(5)}, runWatchdog{}
				}
				run37()
				for !s.inputFailed && time.Since(began) < 5*time.Minute {
					time.Sleep(time.Second)
					since := time.Since(began)
					lease.refused.Store(since < 75*time.Second)
					// Each try of a run after that ends with the server's error after some seconds.
					if since >= 75*time.Second && time.Since(s.cur.started) >= 6*time.Second {
						lease.goneAt.Store(time.Now().UnixNano())
						lease.gone.Store(true)
					}
					if qualities > 1 && int(since/time.Second)%31 == 0 {
						run37()
					}
					w.check(s, s.cur)
				}
				if took := time.Since(began); !s.inputFailed || took > 90*time.Second {
					t.Fatalf("the film has ended: %v, after %v and %d encoders", s.inputFailed, took, len(procs))
				}
				<-lease.missed // playback tells it
				synctest.Wait()
				for i, p := range procs {
					select {
					case <-p.done:
					default:
						t.Errorf("encoder %d still runs", i+1)
					}
				}
				s.mu.Lock()
				err := s.startRunForLocked(37, false, "asked again")
				s.mu.Unlock()
				if !errors.Is(err, errInputExhausted) || s.failures != 0 {
					t.Fatalf("a request after the end: %v", err)
				}
			})
		})
	}
}

// The rest was put off, and the server is asked anew when the player gets there: what an
// encoder before it was told doesn't end it.
func TestPutOffRestAsksTheServerAnew(t *testing.T) {
	s, r, _ := burnWatchSession(t, false, false, time.Minute, 100)
	lease := &refusedLease{missed: make(chan struct{}, 1)}
	lease.goneAt.Store(r.started.Add(-time.Minute).UnixNano())
	lease.gone.Store(true)
	r.inputWait = lease
	var w runWatchdog
	w.check(s, r)
	w.at = w.at.Add(-s.m.opts.stallTimeout / 2)
	if w.check(s, r); s.inputFailed {
		t.Fatal("ended by what an earlier encoder was told")
	}
}
