package transcode

import (
	"context"
	"fmt"
	"io"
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
	refused atomic.Bool
}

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
