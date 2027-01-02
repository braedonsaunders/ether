package livetv

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type failedRestartTranscoder struct {
	fakeTranscoder
	failNext bool
}

func (f *failedRestartTranscoder) StartHLS(ctx context.Context, req core.HLSRequest) (core.HLSSession, error) {
	if f.failNext {
		f.failNext = false
		return nil, transcode.ErrStartupOutput
	}
	return f.fakeTranscoder.StartHLS(ctx, req)
}

func (*failedRestartTranscoder) Probe(context.Context, string) (*core.MediaInfo, error) {
	return &core.MediaInfo{Container: "hls", Streams: []core.StreamInfo{
		{Type: "video", Codec: "h264", Width: 1280, Height: 720}, {Type: "audio", Codec: "aac"},
	}}, nil
}

func TestRelayRecoveryCountsOnlyInputFailures(t *testing.T) {
	for _, row := range []struct {
		name, why    string
		health       *UpstreamHealth
		failRestart  bool
		wantFailures int
	}{
		{"muxer ended while input sends", "relay ended", &UpstreamHealth{Kind: "ts"}, true, 0},
		{"encoder restart failed", "encoder restart failed", &UpstreamHealth{Kind: "ts"}, false, 0},
		{"stalled", "input stalled, backup available", &UpstreamHealth{Kind: "ts", Stalled: true}, false, 1},
		{"already reconnected", "input stalled, backup available", &UpstreamHealth{Kind: "ts", Stalls: 2}, false, 1},
		{"HLS still sending", "no segment", &UpstreamHealth{Kind: "hls", Connected: true}, false, 0},
		{"HLS silent", "no segment", &UpstreamHealth{Kind: "hls", DataAge: time.Minute}, false, 1},
		{"silent", "no segment", &UpstreamHealth{Kind: "ts", DataAge: time.Second}, false, 1},
		{"no snapshot", "no segment", nil, false, 1},
		{"last check without a snapshot", "last check after silence", nil, false, 1},
		{"shared copy already failing over", "shared input switching to a backup", nil, false, 1},
		{"provider ended for good", "relay ended", &UpstreamHealth{Kind: "ts", Failed: true}, true, 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\ncut.ts\n")
			}))
			t.Cleanup(up.Close)
			tc := &failedRestartTranscoder{}
			s := testService(t, Options{HTTPClient: up.Client(), Transcoder: tc, Now: func() time.Time { return time.Unix(1000, 0) }})
			one := StreamSource{ID: "one", URL: up.URL + "/one.m3u8", Enabled: true}
			two := StreamSource{ID: "two", URL: up.URL + "/two.m3u8", Enabled: true, Priority: 1}
			c := Channel{ID: "switch", Kind: "iptv", OwnerStreamSources: true, StreamSources: []StreamSource{one, two}}
			ctx := t.Context()
			ss := &session{ctx: ctx, info: SessionInfo{ID: "switch", Channel: c}, inputSource: one, inputURL: one.URL}
			info, _ := tc.Probe(ctx, one.URL)
			p := s.newRelayProducer(ss, *info, ss.caps, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
			t.Cleanup(p.close)
			t.Cleanup(func() { s.revokeInput(ss) })
			if err := p.switchSource(ctx, ss, c, one, false); err != nil {
				t.Fatal(err)
			}
			s.recordSourceHealth(c.ID, one, nil, true)
			grant := s.healthGrant(ss)
			if row.health == nil {
				grant.snap.Store(nil)
			} else {
				grant.snap.Store(&healthSnap{h: *row.health})
			}
			tc.failNext = row.failRestart
			p.recover(ctx, row.why)
			if ss.info.ActiveSourceID != two.ID {
				t.Fatalf("did not switch to the backup: %q", ss.info.ActiveSourceID)
			}
			if st := s.sourceStatus(c.ID, one); st.Failures != row.wantFailures {
				t.Fatalf("left input was charged %d failures, want %d", st.Failures, row.wantFailures)
			}
			want := one.ID
			if row.wantFailures > 0 {
				want = two.ID
			}
			if got := s.orderedSourceCandidates(c)[0].ID; got != want {
				t.Errorf("next tune starts with %s, want %s", got, want)
			}
		})
	}
}
