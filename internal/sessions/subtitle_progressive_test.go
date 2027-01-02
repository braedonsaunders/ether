package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

type progressiveTestTranscoder struct {
	fakeBrokerTranscoder
	session core.HLSSession
}

func (p progressiveTestTranscoder) Session(string) (core.HLSSession, bool) { return p.session, true }

type progressiveTestSession struct{ fakeMediaSession }

func (*progressiveTestSession) TextSubtitleCues(index int, from, to time.Duration) ([]subtitles.Cue, error) {
	return []subtitles.Cue{{Start: 15 * time.Second, End: 17 * time.Second, Text: "hello\nworld"}}, nil
}

// Incremental complete JSON events, cancellation and capability-gated routing
// are the contract. The backend exposes only stored cues, no source reader.
func TestProgressiveSubtitleDelivery(t *testing.T) {
	p := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 1}
	b := &Broker{deps: BrokerDeps{Playback: p, Transcoder: progressiveTestTranscoder{session: &progressiveTestSession{}}}}
	s := &brokerSession{playID: "p", caps: core.ClientCaps{Profiles: &core.ClientCapabilityProfiles{Subtitles: []core.ClientSubtitleProfile{{Format: progressiveSubtitleFormat, Method: "external"}}}}}
	s.public.Protocol = "jellyfin"
	stream := core.StreamInfo{Index: 2, Type: "subtitle", Codec: "subrip"}
	info := core.MediaInfo{Size: 4 << 30, Streams: []core.StreamInfo{stream}}
	if !b.progressiveSubtitle(s, info, stream) {
		t.Fatal("expensive source not progressive")
	}
	info.Size = 1024
	if b.progressiveSubtitle(s, info, stream) {
		t.Fatal("small source progressive")
	}
	info.Size = 4 << 30
	s.public.Protocol = "plex"
	if b.progressiveSubtitle(s, info, stream) {
		t.Fatal("changed Plex delivery")
	}
	s.public.Protocol = "jellyfin"
	profiles := s.caps.Profiles
	s.caps.Profiles = nil
	if b.progressiveSubtitle(s, info, stream) {
		t.Fatal("ordinary client progressive")
	}
	s.caps.Profiles = profiles
	// Held time: a reader that does not listen to the cancellation ends by itself
	// all the same, four seconds later, when its next sign of life meets the closed
	// connection.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		response := &appConnection{ResponseRecorder: httptest.NewRecorder(), open: ctx}
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.serveProgressiveSubtitle(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/?from_ms=13000", nil), s, stream)
		}()
		synctest.Wait()
		var data struct {
			TrackEvents []struct {
				Text               string
				StartPositionTicks int64
			}
		}
		if err := json.Unmarshal(response.sent, &data); err != nil {
			t.Fatalf("%v: %q sent of %q", err, response.sent, response.Body)
		}
		if len(data.TrackEvents) != 1 || data.TrackEvents[0].Text != `hello\Nworld` || data.TrackEvents[0].StartPositionTicks != 150000000 {
			t.Fatalf("%+v", data)
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("reader survived cancellation")
			<-done
		}
	})
}

// appConnection keeps what an app has really been sent so far, and refuses
// everything once the app has gone.
type appConnection struct {
	*httptest.ResponseRecorder
	open context.Context
	sent []byte
}

func (c *appConnection) Write(p []byte) (int, error) {
	if err := c.open.Err(); err != nil {
		return 0, err
	}
	return c.ResponseRecorder.Write(p)
}

func (c *appConnection) WriteString(s string) (int, error) { return c.Write([]byte(s)) }

func (c *appConnection) Flush() {
	c.ResponseRecorder.Flush()
	c.sent = bytes.Clone(c.Body.Bytes())
}
