package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// asleepTV takes the first part of a stream and then nothing more. Its connection stays.
type asleepTV struct {
	header http.Header
	stuck  chan struct{}
	once   sync.Once
	mu     sync.Mutex
	cond   *sync.Cond
	ended  bool
}

func newAsleepTV() *asleepTV {
	tv := &asleepTV{header: http.Header{}, stuck: make(chan struct{})}
	tv.cond = sync.NewCond(&tv.mu)
	return tv
}

func (tv *asleepTV) Header() http.Header { return tv.header }
func (tv *asleepTV) WriteHeader(int)     {}
func (tv *asleepTV) Flush()              {}
func (tv *asleepTV) Write([]byte) (int, error) {
	tv.once.Do(func() { close(tv.stuck) })
	tv.mu.Lock()
	defer tv.mu.Unlock()
	for !tv.ended {
		tv.cond.Wait()
	}
	return 0, context.DeadlineExceeded
}

func (tv *asleepTV) SetWriteDeadline(at time.Time) error {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	tv.ended = tv.ended || time.Until(at) <= 0
	tv.cond.Broadcast()
	return nil
}

// An app that died, or a TV that sleeps, says nothing. Its line goes to whoever needs it,
// and not while its viewer may still be there.
func TestAGoneAppGivesItsLine(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		for i := 0; r.Context().Err() == nil; i++ {
			if _, err := fmt.Fprintf(w, "PKT\x00%04d", i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Millisecond)
		}
	}))
	defer up.Close()
	for _, kind := range []string{"a playlist app died", "a .ts app sleeps", "it waits for Ether"} {
		t.Run(kind, func(t *testing.T) {
			var passed atomic.Int64
			start := time.Now()
			s := testService(t, Options{Transcoder: &fakeTranscoder{}, HTTPClient: up.Client(),
				Now: func() time.Time { return start.Add(time.Duration(passed.Load())) }})
			if _, err := s.ImportSource(t.Context(), Source{ID: "provider", Name: "Provider", MaxConnections: 1,
				Playlist: "#EXTM3U\n#EXTINF:-1,One\n" + up.URL + "/1.ts\n#EXTINF:-1,Two\n" + up.URL + "/2.ts\n"}); err != nil {
				t.Fatal(err)
			}
			channels, err := s.Channels(t.Context())
			if err != nil || len(channels) != 2 {
				t.Fatalf("%d channels, %v", len(channels), err)
			}
			tune := func(user int64, channel int) (string, error) {
				info, err := s.Tune(t.Context(), &core.User{ID: user}, channels[channel].ID, core.ClientCaps{ClientID: fmt.Sprint(user), HLSContainers: []string{"mpegts"}})
				return info.ID, err
			}
			first, err := tune(1, 0)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			ss := s.sessions[first]
			s.mu.Unlock()
			ended := make(chan struct{})
			switch kind {
			case "a .ts app sleeps":
				tv := newAsleepTV()
				go func() {
					defer close(ended)
					s.ServeContinuous(tv, httptest.NewRequest(http.MethodGet, "/stream.ts", nil), first, &core.User{ID: 1})
				}()
				<-tv.stuck
			case "it waits for Ether":
				ss.activeReads.Add(1) // an answer that has nothing to write yet
				defer ss.activeReads.Add(-1)
				fallthrough
			default:
				s.touchMedia(ss)
				close(ended)
			}
			passed.Add(int64(goneAfter - time.Second))
			if _, err := tune(2, 1); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("somebody took the line of a viewer who was there a moment ago: %v", err)
			}
			passed.Add(int64(2 * time.Second))
			_, err = tune(2, 1)
			if kind == "it waits for Ether" {
				if !errors.Is(err, core.ErrStreamLimit) {
					t.Fatalf("somebody took the line of a viewer who waits for the picture: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("the line of an app that is gone: %v", err)
			}
			<-ended // the answer to the TV that sleeps ends with its channel
		})
	}
}

// The converter of a channel ends while an app reads one long answer. Ether starts it
// again, as it does for a playlist, and the answer goes on.
func TestALongAnswerOutlivesItsConverter(t *testing.T) {
	s, c, _, _ := oneLineChannel(t, "libx264", 2, true)
	u := &core.User{ID: 2}
	info, err := s.Tune(t.Context(), u, c.ID, tvBox)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	out := newContinuousNotifyWriter()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeContinuous(out, httptest.NewRequest(http.MethodGet, "/stream.ts", nil).WithContext(ctx), info.ID, u)
	}()
	<-out.written
	b := s.broadcasts.running(broadcastKey{channelID: c.ID})
	if b == nil {
		t.Fatal("the channel isn't converted")
	}
	b.cancel()
	s.mu.Lock()
	ss := s.sessions[info.ID]
	s.mu.Unlock()
	for next := (*broadcast)(nil); next == nil || next == b; next = s.broadcasts.running(broadcastKey{channelID: c.ID}) {
		select {
		case <-done:
			t.Fatal("the answer ended with its converter")
		case <-time.After(10 * time.Millisecond):
		}
	}
	served := func() int64 { ss.mu.Lock(); defer ss.mu.Unlock(); return ss.bytesServed }
	for before := served(); served() == before; {
		select {
		case <-done:
			t.Fatal("the answer ended before the new converter sent anything")
		case <-time.After(10 * time.Millisecond):
		}
	}
	stop()
	<-done
}
