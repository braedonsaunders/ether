package transcode

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSoundEndIsNotTakenFromAGap(t *testing.T) {
	const film = 100 * time.Minute
	for _, tc := range []struct {
		name           string
		sound, picture time.Duration
		drained, eof   bool
		want           bool
	}{
		{"credits without sound", 98 * time.Minute, 98*time.Minute + 25*time.Second, true, false, true},
		{"sound a little behind", 98 * time.Minute, 98*time.Minute + 12*time.Second, true, false, false},
		{"sound not read yet", 98 * time.Minute, 98*time.Minute + 25*time.Second, false, false, false},
		{"gap in the middle", 50 * time.Minute, 50*time.Minute + 25*time.Second, true, false, false},
		{"source breaks off in the middle", 50 * time.Minute, 50*time.Minute + 5*time.Second, true, true, false},
		{"run to the end without sound", 50 * time.Minute, film, true, true, true},
		{"sound ends with the picture", film - time.Second, film, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Session{log: testLogger(t), segDur: 5 * time.Second, total: int(film / (5 * time.Second)),
				sessionInput: sessionInput{info: core.MediaInfo{Duration: film, Streams: []core.StreamInfo{{Type: "video"}, {Index: 1, Type: "audio"}}}}}
			start := int(tc.sound/s.segDur) - 10
			dr := newDASHRun(t.TempDir(), []int{0, 1}, 0, s.segDur, s.total, start)
			dr.tracks[0].hasMedia, dr.tracks[0].mediaEnd = true, tc.picture
			sound := dr.tracks[1]
			sound.hasMedia, sound.mediaEnd, sound.drained, sound.sl.last = true, tc.sound, tc.drained, int(tc.sound/s.segDur)-1
			r := &run{startSeg: start, planEnd: -1, dash: dr, spec: runSpec{Start: time.Duration(start) * s.segDur}}
			s.cur = r
			if s.noteSoundEndLocked(r, tc.eof) {
				t.Fatal("a run with sound was given up")
			}
			if s.soundEnd.known != tc.want || tc.want && (s.soundEnd.at != tc.sound || r.planEnd != sound.sl.last+1) {
				t.Fatalf("sound end %+v, run ends at segment %d, want known %v at %s", s.soundEnd, r.planEnd, tc.want, tc.sound)
			}
		})
	}
}

// A card that has finished pictures is not to blame for sound that is still missing.
func TestPictureWithoutSoundDoesNotBlameTheCard(t *testing.T) {
	dr := newDASHRun(t.TempDir(), []int{0, 1}, 0, 5*time.Second, 100, 0)
	r := &run{dash: dr}
	dr.tracks[0].info.Handler, dr.tracks[1].info.Handler = "vide", "soun"
	dr.tracks[1].sl.count = 3
	if r.pictureReady() {
		t.Fatal("sound alone was taken for a picture")
	}
	dr.tracks[0].sl.count = 1
	if !r.pictureReady() {
		t.Fatal("a finished picture was not seen")
	}
}

// A copied track is encoded from where its sound ends, and ffmpeg's Dolby encoders
// take no more than 5.1.
func TestSilenceAfterSoundFitsTheDolbyEncoders(t *testing.T) {
	for _, codec := range []string{"eac3", "ac3"} {
		info := core.MediaInfo{Duration: time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264"},
			{Index: 1, Type: "audio", Codec: codec, Channels: 8, SampleRate: 48000}}}
		for _, spec := range []runSpec{{PadAudio: true}, {SilenceAudio: true}} {
			spec.Info, spec.Protocol = info, core.ProtocolDASH
			spec.Decision = core.Decision{Kind: core.DecisionRemux, Container: ContainerFMP4, VideoCopy: true, AudioCopy: true, AudioStream: 1}
			args := buildCodecArgs(spec)
			if n := slices.Index(args, "-ac"); n < 0 || args[n+1] != "6" {
				t.Errorf("%s, pad %v: %v", codec, spec.PadAudio, args)
			}
		}
	}
}
