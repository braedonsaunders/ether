package transcode

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// TestMKVDurationUsesLongestVideoAudioTrackEnd covers a Matroska header that
// runs past its tracks, with a video track, two audio tracks and subtitle
// tracks. The playable end follows the longest video or audio track end only
// when every video and audio track duration is known and the header overstates
// it by more than the slack. A longer second audio track is real audio and is
// never cut, even when another audio ends with the video.
func TestMKVDurationUsesLongestVideoAudioTrackEnd(t *testing.T) {
	avcc := fixturePrivate(t, "h264_aac_srt_chapters.mkv", "V_MPEG4/ISO/AVC")
	type spec struct {
		uid   uint64
		kind  uint64
		codec string
	}
	tracks := func(ss ...spec) []byte {
		var entries [][]byte
		for i, s := range ss {
			fields := [][]byte{
				elU(mkvTrackNumber, uint64(i+1)),
				elU(mkvTrackUID, s.uid),
				elU(mkvTrackType, s.kind),
				elS(mkvCodecID, s.codec),
			}
			switch s.kind {
			case mkvTrackKindVideo:
				fields = append(fields, el(mkvCodecPrivate, avcc), elU(mkvDefaultDur, 40000000),
					el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72)))
			case mkvTrackKindAudio:
				fields = append(fields, el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 6)))
			}
			entries = append(entries, el(mkvTrackEntry, fields...))
		}
		return el(mkvTracks, entries...)
	}
	durationText := func(sec float64) string {
		h := int(sec) / 3600
		m := (int(sec) % 3600) / 60
		s := sec - float64(h*3600+m*60)
		return fmt.Sprintf("%02d:%02d:%012.9f", h, m, s)
	}
	tag := func(uid uint64, name, value string) []byte {
		return el(mkvTag, el(mkvTargets, elU(mkvTagTrackUID, uid)),
			el(mkvSimpleTag, elS(mkvTagName, name), elS(mkvTagString, value)))
	}
	tagDur := func(uid uint64, sec float64) []byte {
		return tag(uid, "DURATION-eng", durationText(sec))
	}
	// file places the Tags block after the cluster, reachable only through
	// the SeekHead, as mkvmerge does when it writes statistics tags last.
	file := func(headerMS float64, tracksBlock []byte, tags []byte) []byte {
		info := el(mkvInfo, elF(mkvDuration, headerMS))
		cluster := el(mkvCluster, make([]byte, 300<<10))
		if tags == nil {
			return append(el(mkvEBML, elS(mkvDocType, "matroska")), elUnknown(mkvSegment, info, tracksBlock, cluster)...)
		}
		pre := func(sh []byte) int { return len(sh) + len(info) + len(tracksBlock) + len(cluster) }
		seek := func(tg uint64) []byte {
			return el(mkvSeekHead, el(mkvSeek, el(mkvSeekID, ebmlID(mkvTags)), elU(mkvSeekPosition, tg)))
		}
		sh := seek(0)
		sh = seek(uint64(pre(sh)))
		return append(el(mkvEBML, elS(mkvDocType, "matroska")), elUnknown(mkvSegment, sh, info, tracksBlock, cluster, tags)...)
	}
	probe := func(t *testing.T, data []byte) *core.MediaInfo {
		t.Helper()
		m, err := ProbeSource(context.Background(), bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	const header = 1465037.0 // ms container duration

	video := spec{1, mkvTrackKindVideo, "V_MPEG4/ISO/AVC"}
	audio1 := spec{2, mkvTrackKindAudio, "A_AAC/LC"}
	audio2 := spec{3, mkvTrackKindAudio, "A_AAC/LC"}
	sub := spec{4, mkvTrackKindSubtitle, "S_TEXT/ASS"}

	t.Run("main audio aligned with longer second track keeps longest end", func(t *testing.T) {
		tr := tracks(video, audio1, audio2)
		tags := el(mkvTags,
			tagDur(1, 1419.960),
			tagDur(2, 1419.925),
			tagDur(3, 1465.023))
		if got := probe(t, file(1470000, tr, tags)).Duration; got != 1465023*time.Millisecond {
			t.Fatalf("duration = %v, want 1465.023s from the longest audio track", got)
		}
	})

	t.Run("longer second audio keeps header near its end", func(t *testing.T) {
		tr := tracks(video, audio1, audio2)
		tags := el(mkvTags,
			tagDur(1, 1419.960),
			tagDur(2, 1419.925),
			tagDur(3, 1465.023))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want header 1465.037s so the longer audio stays reachable", got)
		}
	})

	t.Run("video end corroborated by second audio still keeps longer audio", func(t *testing.T) {
		tr := tracks(video, audio1, audio2,
			sub,
			spec{5, mkvTrackKindSubtitle, "S_TEXT/ASS"},
			spec{6, mkvTrackKindSubtitle, "S_TEXT/ASS"})
		tags := el(mkvTags,
			tagDur(1, 1419.960),
			tagDur(2, 1465.023),
			tagDur(3, 1419.925),
			tagDur(4, 1356.020),
			tagDur(5, 1417.090),
			tagDur(6, 1417.090))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want header 1465.037s with a longer audio track", got)
		}
	})

	t.Run("uncorroborated long audio keeps container duration", func(t *testing.T) {
		tr := tracks(video, audio1)
		tags := el(mkvTags, tagDur(1, 1419.960), tagDur(2, 1465.023))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want container 1465.037s without corroborating audio", got)
		}
	})

	t.Run("missing video duration keeps container duration", func(t *testing.T) {
		tr := tracks(video, audio1)
		tags := el(mkvTags, tagDur(2, 1419.925))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want container 1465.037s when the video end is unknown", got)
		}
	})

	t.Run("malformed video tag keeps container duration", func(t *testing.T) {
		tr := tracks(video, audio1)
		tags := el(mkvTags,
			tag(1, "DURATION-eng", "not-a-duration"),
			tagDur(2, 1419.925))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want container 1465.037s when the video tag is malformed", got)
		}
	})

	t.Run("malformed audio tag does not corroborate", func(t *testing.T) {
		tr := tracks(video, audio1, audio2)
		tags := el(mkvTags,
			tagDur(1, 1419.960),
			tag(2, "DURATION-eng", "00:xx:55.000000000"),
			tag(3, "DURATION-eng", "00:00:99.000000000"))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want container 1465.037s when audio tags are malformed", got)
		}
	})

	t.Run("a stale shorter tag never moves the end", func(t *testing.T) {
		tr := tracks(video, audio1)
		current, stale := tag(1, "DURATION-eng", durationText(1419.960)), tag(1, "DURATION", durationText(600))
		for name, pair := range map[string][][]byte{"stale last": {current, stale}, "stale first": {stale, current}} {
			tags := el(mkvTags, pair[0], pair[1], tagDur(2, 1419.925))
			if got := probe(t, file(header, tr, tags)).Duration; got != 1419960*time.Millisecond {
				t.Errorf("%s: duration = %v, want 1419.960s", name, got)
			}
		}
		// Both values in one tag block.
		one := el(mkvTag, el(mkvTargets, elU(mkvTagTrackUID, 1)),
			el(mkvSimpleTag, elS(mkvTagName, "DURATION-eng"), elS(mkvTagString, durationText(1419.960))),
			el(mkvSimpleTag, elS(mkvTagName, "DURATION"), elS(mkvTagString, durationText(600))))
		if got := probe(t, file(header, tr, el(mkvTags, one, tagDur(2, 1419.925)))).Duration; got != 1419960*time.Millisecond {
			t.Errorf("one block: duration = %v, want 1419.960s", got)
		}
	})

	t.Run("normal aligned tracks keep container duration", func(t *testing.T) {
		tr := tracks(video, audio1, audio2)
		tags := el(mkvTags,
			tagDur(1, 1465.000),
			tagDur(2, 1465.023),
			tagDur(3, 1464.900))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want container 1465.037s for aligned tracks", got)
		}
	})

	t.Run("multiple video tracks keep header when longer audio exists", func(t *testing.T) {
		tr := tracks(video, spec{7, mkvTrackKindVideo, "V_MPEG4/ISO/AVC"}, audio1, audio2)
		tags := el(mkvTags,
			tagDur(1, 1419.960),
			tagDur(7, 1419.980),
			tagDur(2, 1419.925),
			tagDur(3, 1465.023))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want header 1465.037s with a longer audio track", got)
		}
	})

	t.Run("multiple video tracks do not cut the longer one", func(t *testing.T) {
		// The second audio corroborates the first video only; the longer
		// video has no audio ending with it, so keep the header.
		tr := tracks(video, spec{7, mkvTrackKindVideo, "V_MPEG4/ISO/AVC"}, audio1, audio2)
		tags := el(mkvTags,
			tagDur(1, 1419.960),
			tagDur(7, 1450.000),
			tagDur(2, 1419.925),
			tagDur(3, 1465.023))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want container 1465.037s when the longer video is uncorroborated", got)
		}
	})

	t.Run("untagged second video keeps container duration", func(t *testing.T) {
		tr := tracks(video, spec{7, mkvTrackKindVideo, "V_MPEG4/ISO/AVC"}, audio2)
		tags := el(mkvTags, tagDur(1, 1419.960), tagDur(3, 1419.925))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1465037*time.Millisecond {
			t.Fatalf("duration = %v, want container 1465.037s when a video end is unknown", got)
		}
	})

	t.Run("audio ends 2.46 s before video falls back to longest track", func(t *testing.T) {
		tr := tracks(video, audio1)
		tags := el(mkvTags, tagDur(1, 1419.960), tagDur(2, 1417.500))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1419960*time.Millisecond {
			t.Fatalf("duration = %v, want 1419.960s from the longest track when every track is known", got)
		}
	})

	t.Run("audio ends 2.04 s after video falls back to longest track", func(t *testing.T) {
		tr := tracks(video, audio1)
		tags := el(mkvTags, tagDur(1, 1419.960), tagDur(2, 1422.000))
		if got := probe(t, file(header, tr, tags)).Duration; got != 1422000*time.Millisecond {
			t.Fatalf("duration = %v, want 1422.000s from the longest track when every track is known", got)
		}
	})
}
