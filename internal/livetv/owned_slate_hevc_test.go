package livetv

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A producer can be replaced while the viewer still sees the last
// published picture. A clip in the replacement's format would switch the
// decoder twice. Use an actual encoded clip and its init as the channel.
func TestReconnectMatchesPublishedHEVC(t *testing.T) {
	m, ff := steadyBridgeTestManager(t)
	s := testService(t, Options{Transcoder: m})
	c := Channel{ID: "test", Name: "Test"}
	for _, container := range []string{"ts", "fmp4"} {
		for _, sound := range []struct {
			codec          string
			channels, rate int
		}{
			{"aac", 2, 48000}, {"aac", 1, 44100}, {"aac", 6, 48000}, {"ac3", 6, 48000}, {"eac3", 2, 48000},
		} {
			t.Run(fmt.Sprintf("%s/%s/%d/%d", container, sound.codec, sound.channels, sound.rate), func(t *testing.T) {
				want := slateProfile{channel: c.ID, video: "hevc", width: 320, height: 180, fps: 25, audio: "aac", sampleRate: 48000, channels: 2, container: container, segment: 2 * time.Second}
				want.audio, want.channels, want.sampleRate = sound.codec, sound.channels, sound.rate
				clip, err := s.encodeSlate(t.Context(), c, want)
				if err != nil {
					t.Fatal(err)
				}
				now := time.Unix(1000000, 0)
				var requested slateProfile
				tl := newOwnedTimeline(c.ID, slog.New(slog.DiscardHandler), func() time.Time { return now }, 0, func(p slateProfile) *slateClip { requested = p; return clip })
				tl.stopRecovery = func() { t.Error("viewer lost channel") }
				tl.setHint(slateProfileFromInfo(c.ID, &core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 640, Height: 360}}}, container))
				tl.setRelayOutputDeadline(false, true, false)
				seg := &ownedSegment{dur: clip.dur, ext: clip.ext, data: clip.data, mapRes: clip.initRes}
				if container == "ts" {
					seg.format = inspectTS(clip.data)
					if sound.channels == 1 {
						// Audio 300 ms behind video must not delay the first real cut.
						pid := seg.format.audio[0].pid
						for off := 0; off+tsPacket <= len(seg.data); off += tsPacket {
							pkt := seg.data[off : off+tsPacket]
							if pkt[1]&64 != 0 && uint16(pkt[1]&31)<<8|uint16(pkt[2]) == pid {
								shiftPESTime(tsPayload(pkt)[9:14], 27000)
							}
						}
					}
				} else {
					tl.addResource("source", clip.init, "video/mp4")
					seg.mapRes = "source"
				}
				tl.rebaseMedia = true
				tl.ingest(seg)
				if p := tl.slateProfileLocked(); p.video != want.video || p.width != want.width || p.height != want.height || p.audio != want.audio || p.channels != want.channels {
					t.Errorf("reconnect format %+v, channel %+v", p, want)
				}
				tl.warmSlate()
				if requested.video != "" {
					t.Fatal("requested a card for HEVC")
				}
				tl.inputHealth = func() (UpstreamHealth, bool) { return UpstreamHealth{Kind: "ts", Failed: true}, true }
				tl.noteInputFailure()
				for range 3 {
					now = now.Add(clip.dur + time.Millisecond*100)
					tl.tickLocked(now)
				}
				if tl.slateRuns != 1 || requested.video != "" || len(tl.window) != 4 {
					t.Fatalf("no channel picture repeated, requested %+v, pieces %d", requested, len(tl.window))
				}
				tl.reserve = 4 * time.Second
				now = now.Add(137 * time.Millisecond) // Source returns partway through the hold.
				tl.ingest(&ownedSegment{dur: clip.dur, ext: clip.ext, data: clip.data, mapRes: seg.mapRes, format: seg.format})
				if tl.slating != 0 || !tl.window[len(tl.window)-1].disc {
					t.Fatal("channel did not resume at a discontinuity")
				}
				media := append([]byte(nil), clip.init...)
				var end time.Duration
				for i, piece := range tl.window {
					media = append(media, piece.data...)
					if piece.mapRes != seg.mapRes || piece.disc && i != 4 {
						t.Fatal("decoder configuration changed")
					}
					if i > 0 && i < 4 && !piece.slate {
						t.Fatal("missing repeated picture")
					}
					if i == 0 {
						end = piece.dur
						continue
					}
					if piece.slate {
						count := 0
						if container == "ts" {
							pid := readTSPictures(piece.data, "hevc").pid
							var first uint64
							for off := 0; off+tsPacket <= len(piece.data); off += tsPacket {
								pkt := piece.data[off : off+tsPacket]
								if pkt[1]&64 == 0 || int(pkt[1]&31)<<8|int(pkt[2]) != pid {
									continue
								}
								pts := parsePESTime(tsPayload(pkt)[9:14])
								if count == 0 {
									first = pts
								}
								if gap := ptsDiff(pts, first) - int64(count)*int64(piece.dur.Seconds()*90000+.5)/4; gap < -1 || gap > 1 {
									t.Fatalf("picture %d off by %d ticks", count, gap)
								}
								count++
							}
						} else {
							// The held fragment writes the video run first.
							if i := bytes.Index(piece.data, []byte("trun")); i >= 0 {
								count = int(binary.BigEndian.Uint32(piece.data[i+8:]))
							}
						}
						if count != 4 {
							t.Errorf("%d held pictures", count)
						}
					}
					var at time.Duration
					if container == "ts" {
						first, _ := tsSegmentFirstPTS(seg.data)
						here, ok := tsSegmentFirstPTS(piece.data)
						if !ok || !bytes.Equal(readTSPictures(piece.data, "hevc").description, readTSPictures(seg.data, "hevc").description) {
							t.Fatal("missing description or timestamp")
						}
						at = tsTime(ptsDiff(here, first))
					} else {
						if !bytes.Equal(tl.resources[piece.mapRes].data, clip.init) {
							t.Fatal("init changed")
						}
						tracks, _ := transcode.ParseDASHInit(clip.init)
						for _, tr := range tracks {
							if tr.Kind != "video" {
								continue
							}
							first, _, _ := transcode.FMP4TrackSpan(seg.data, tr.ID, tr.DefaultDuration, 0)
							here, _, ok := transcode.FMP4TrackSpan(piece.data, tr.ID, tr.DefaultDuration, 0)
							if !ok {
								t.Fatal("no video")
							}
							at = time.Second * time.Duration(here-first) / time.Duration(tr.Timescale)
						}
					}
					if d := at - end; d > time.Millisecond || d < -time.Millisecond {
						t.Fatalf("piece %d at %s, want %s", i, at, end)
					}
					end += piece.dur
				}
				file := filepath.Join(t.TempDir(), "hold."+container)
				if err := os.WriteFile(file, media, 0600); err != nil {
					t.Fatal(err)
				}
				if out, err := mediaproc.CommandContext(t.Context(), time.Minute, ff, "-v", "error", "-xerror", "-i", file, "-f", "null", "-").CombinedOutput(); err != nil {
					t.Fatalf("decode: %v %s", err, out)
				}
			})
		}
	}
}

// Shift only the audio clock. The first silent frame must follow the last
// real audio frame even when the pictures stop at a different instant.
func TestHoldFollowsTheSoundClock(t *testing.T) {
	m, _ := steadyBridgeTestManager(t)
	s := testService(t, Options{Transcoder: m})
	clip, err := s.encodeSlate(t.Context(), Channel{ID: "test"}, slateProfile{container: "ts", video: "hevc", fps: 25, width: 320, height: 180, audio: "aac", channels: 2, sampleRate: 48000, segment: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	fmtTS := inspectTS(clip.data)
	pid := fmtTS.audio[0].pid
	for _, offset := range []int64{27000, -45000} {
		raw := bytes.Clone(clip.data)
		// Count all AAC frames in the fixture, accounting for PES boundaries.
		audio := func(data []byte, shift int64) (uint64, int) {
			var first uint64
			var es []byte
			for i := 0; i+tsPacket <= len(data); i += tsPacket {
				p := data[i : i+tsPacket]
				if uint16(p[1]&31)<<8|uint16(p[2]) != pid {
					continue
				}
				pl := tsPayload(p)
				if p[1]&64 != 0 {
					shiftPESTime(pl[9:14], shift)
					if len(es) == 0 {
						first = parsePESTime(pl[9:14])
					}
					pl = pl[9+int(pl[8]):]
				}
				es = append(es, pl...)
			}
			n := 0
			for len(es) > 0 {
				if len(es) < 7 || es[0] != 255 {
					t.Fatal("bad ADTS")
				}
				size := int(es[3]&3)<<11 | int(es[4])<<3 | int(es[5]>>5)
				if size < 7 || size > len(es) {
					t.Fatal("short audio")
				}
				es = es[size:]
				n++
			}
			return first, n
		}
		first, count := audio(raw, offset)
		hold, _ := repeatTS(&ownedSegment{data: raw, dur: clip.dur, format: fmtTS}, clip.dur)
		if hold == nil {
			t.Fatal("no hold")
		}
		for k := range 3 {
			data := shiftTS(hold.data, int64(k)*int64(hold.dur.Seconds()*90000+0.5), map[uint16]byte{})
			got, n := audio(data, 0)
			if delta := ptsDiff(got, first) - int64(count)*1920; delta < -1 || delta > 1 {
				t.Errorf("audio offset %d hold %d gap %d ticks", offset, k, delta)
			}
			count += n
		}
	}
}

func TestHEVCHoldRefusalOnce(t *testing.T) {
	var events bytes.Buffer
	now := time.Unix(1000000, 0)
	tl := newOwnedTimeline("test", slog.New(slog.NewTextHandler(&events, nil)), func() time.Time { return now }, 0, func(slateProfile) *slateClip { t.Fatal("card"); return nil })
	tl.setRelayOutputDeadline(false, true, false)
	tl.stopRecovery = func() {}
	tl.inputHealth = func() (UpstreamHealth, bool) { return UpstreamHealth{Kind: "ts", Failed: true}, true }
	for n := 1; n <= 2; n++ {
		tl.ingest(&ownedSegment{dur: 2 * time.Second, ext: "ts", data: []byte("no key"), format: mediaFormat{known: true, video: "hevc", audio: []audioFormat{{}, {}}}})
		tl.noteInputFailure()
		for range 30 {
			now = now.Add(100 * time.Millisecond)
			tl.tickLocked(now)
		}
		if bytes.Count(events.Bytes(), []byte("2 audio tracks")) != n {
			t.Fatal(events.String())
		}
	}
}

// H.264 still uses the encoded reconnect screen at the channel frame rate.
func TestReconnectScreenKeepsH264Cadence(t *testing.T) {
	m, ff := steadyBridgeTestManager(t)
	s := testService(t, Options{Transcoder: m})
	for _, container := range []string{"ts", "fmp4"} {
		t.Run(container, func(t *testing.T) {
			clip, err := s.encodeSlate(t.Context(), Channel{ID: "test"}, slateProfile{container: container, video: "h264", fps: 25, width: 320, height: 180, audio: "aac", channels: 2, sampleRate: 48000, segment: 2 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "screen."+container)
			data := append(bytes.Clone(clip.init), clip.data...)
			if err := os.WriteFile(file, data, 0600); err != nil {
				t.Fatal(err)
			}
			out, err := mediaproc.CommandContext(t.Context(), time.Minute, ff, "-v", "error", "-xerror", "-i", file, "-map", "0:v:0", "-fps_mode", "passthrough", "-f", "framecrc", "-").CombinedOutput()
			if err != nil || bytes.Count(out, []byte("\n0,")) != 50 {
				t.Fatalf("screen: %v, %d pictures", err, bytes.Count(out, []byte("\n0,")))
			}
		})
	}
}
