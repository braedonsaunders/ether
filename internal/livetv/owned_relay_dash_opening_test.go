package livetv

import (
	"context"
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// The provider sends at clock speed, starting at a full picture. Nothing
// is ready early. Use track times in memory as for segments moved to DVR.
func TestPlexWebCopyOpensBeforeTuneDeadline(t *testing.T) {
	for _, gap := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 6 * time.Second, 8 * time.Second} {
		for _, first := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/copyFirst=%t", gap, first), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := &Service{o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
					start := time.Now()
					caps := core.ClientCaps{Protocol: "plex", Product: "Plex Web", HLSContainers: []string{"fmp4"}}
					ss := &session{info: SessionInfo{ID: "web", StartedAt: start}, caps: caps, copyFirst: first, startDeadline: start.Add(iptvStartMax)}
					info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
					p := s.newRelayProducer(ss, info, caps, core.Decision{VideoCopy: true, Container: transcode.ContainerFMP4}, relaySegment)
					p.tl.slates = nil
					p.tl.dashSpans = map[int]*ownedDashSpan{}
					for i := 1; i <= 2; i++ {
						p.tl.dashSpans[i] = &ownedDashSpan{id: i, mapRes: "init", tracks: []transcode.DASHTrack{{ID: 1, Kind: "video", Timescale: 1000}}}
					}
					ss.owned = &ownedLease{tl: p.tl, relay: p}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					go func() {
						for n := 0; ; n++ {
							select {
							case <-ctx.Done():
								return
							case <-time.After(gap):
								p.tl.ingest(&ownedSegment{dur: gap, ext: "m4s", mapRes: "init", disc: n == 6, trackTimes: []ownedTrackTime{{1, int64(n) * gap.Milliseconds(), gap.Milliseconds()}}})
							}
						}
					}()
					if err := s.awaitOwnedStart(ctx, ss); err != nil {
						t.Fatal(err)
					}
					elapsed := time.Since(start)
					if elapsed >= iptvStartMax || gap < 4*time.Second && elapsed != 3*gap {
						t.Fatalf("tune took %s", elapsed)
					}
					for _, other := range []core.ClientCaps{{}, {NativeBrowserLiveHLS: true, Product: "Plex Web", HLSContainers: caps.HLSContainers}} {
						if ss.owned.browserOpening(ctx, other) != 3 {
							t.Fatal("native or unidentified joiner lost three-piece opening")
						}
					}
					var origin time.Time
					for step, at := range []time.Duration{elapsed, 5*gap - time.Millisecond, 6*gap - time.Millisecond, 9*gap - time.Millisecond} {
						time.Sleep(time.Until(start.Add(at)))
						synctest.Wait()
						// A different viewer opens the shared relay, then stops
						// polling for one cut and resumes. The provider restarts
						// in the next period without changing the session clock.
						if step == 1 {
							ss = &session{info: SessionInfo{ID: "second", StartedAt: time.Now()}, caps: caps, copyFirst: first, startDeadline: time.Now().Add(iptvStartMax), owned: &ownedLease{tl: p.tl, relay: p}}
							if err := s.awaitOwnedStart(ctx, ss); err != nil {
								t.Fatal(err)
							}
						}
						rec := httptest.NewRecorder()
						if !s.serveOwnedDASH(rec, httptest.NewRequest("GET", "/start.mpd", nil), ss, ss.owned) {
							t.Fatal("no DASH manifest")
						}
						var doc testMPD
						if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
							t.Fatal(err)
						}
						parse := func(v string) time.Duration {
							d, e := time.ParseDuration(strings.ToLower(strings.TrimPrefix(v, "PT")))
							if e != nil {
								t.Fatal(e)
							}
							return d
						}
						delay, refresh := parse(doc.SuggestedPresentationDelay), parse(doc.MinimumUpdatePeriod)
						if gap < 4*time.Second {
							if delay != s.latencyPolicy().TargetLatency() {
								t.Fatal(delay)
							}
							continue
						}
						epoch, err := time.Parse(time.RFC3339Nano, doc.AvailabilityStartTime)
						if err != nil {
							t.Fatal(err)
						}
						if origin.IsZero() {
							origin = epoch
						}
						if !origin.Equal(epoch) {
							t.Fatal("DASH clock moved")
						}
						periods := doc.Periods
						pieces := periods[len(periods)-1].Sets[0].Rep.Tpl.Timeline.S
						last := pieces[len(pieces)-1]
						end := time.Duration(last.T+last.D) * time.Millisecond
						play := max(0, time.Since(epoch)-delay)
						next := later(start.Add(end+gap), epoch.Add(end+gap))
						left := end - play - time.Until(next) - refresh
						t.Logf("%s: buffer %s, after next publication and refresh %s", []string{"first", "second", "resume", "reconnect"}[step], end-play, left)
						if left < time.Second {
							t.Fatalf("at %s, end %s, play %s, margin after reload %s", at, end, play, left)
						}
					}
				})
			})
		}
	}
}
