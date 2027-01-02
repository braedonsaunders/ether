package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestTVRelayAudioSharing(t *testing.T) {
	ss := &session{}
	key := func(c core.ClientCaps, container string) relayOutputKey {
		return outputKey(ss, c, core.Decision{Container: container, VideoCopy: true, AudioCopy: true}, 2*time.Second)
	}
	phone := plexTV
	phone.Product, phone.Platform = "Plex for iOS", "iOS"
	if key(plexTV, transcode.ContainerMPEGTS) == key(phone, transcode.ContainerMPEGTS) {
		t.Error("a phone shares the TV's TS producer during a sound change")
	}
	if key(plexTV, transcode.ContainerFMP4) != key(phone, transcode.ContainerFMP4) {
		t.Error("split the unchanged fMP4 output")
	}
}

// The first viewer decides what a source that changes to 5.1 later becomes, so a
// player that takes stereo AAC only never shares the output of one without a limit.
func TestAStereoAACPlayerHasItsOwnRelayOutput(t *testing.T) {
	key := func(limits ...core.AudioLimit) relayOutputKey {
		return outputKey(&session{}, core.ClientCaps{AudioCodecs: []string{"aac"}, AudioLimits: limits}, core.Decision{VideoCopy: true, AudioCopy: true}, 2*time.Second)
	}
	limit := func(n int) core.AudioLimit {
		return core.AudioLimit{Codec: "aac", Name: "audio.channels", Type: "upperBound", Value: n}
	}
	if key(limit(2)) == key() {
		t.Error("shares the output of a player without a limit")
	}
	if first, second := key(limit(2)), key(limit(2)); first != second || key(limit(6)) != key() {
		t.Error("splits an output that suits both")
	}
}

func TestTVRelayAudioChange(t *testing.T) {
	caps := plexTV
	caps.VideoCodecs = []string{"h264"}
	caps.AudioCodecs = []string{"aac", "ac3"}
	caps.HLSContainers = []string{"mpegts"}
	ss := &session{caps: caps}
	s := &Service{o: Options{Transcoder: &compatibilityTranscoder{}}}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{
		{Type: "video", Codec: "h264", Width: 1920, Height: 1080},
		{Index: 3, Type: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000},
	}}
	dec, cut, _ := s.relayPlan(ss, info)
	if !dec.VideoCopy || !dec.AudioCopy {
		t.Fatalf("opening decision %+v", dec)
	}
	before := audioFormat{codec: "ac3", rate: 48000, channels: 6}
	tl := &ownedTimeline{hint: slateProfile{container: "ts"}, format: mediaFormat{known: true, audio: []audioFormat{before}}}
	p := &relayProducer{caps: caps, tl: tl, s: s, info: info, dec: dec, cut: cut, openedMedia: true, copyFirst: true}
	p.sess.Store(ss)
	changed := mediaFormat{known: true, audio: []audioFormat{{codec: "aac", rate: 44100, channels: 2}}}
	if p.accept(&ownedSegment{ext: "ts", format: changed, dur: cut}) || p.reformat == nil {
		t.Error("published a new programme's sound before reopening")
	}
	p.info, p.dec = p.reopenPlan(changed)
	if d := p.dec; !d.VideoCopy || d.AudioCopy || d.AudioStream != 3 || d.AudioCodec != "ac3" || d.AudioSampleRate != 48000 || d.AudioChannels != 2 {
		t.Fatalf("new programme %+v", d)
	}
	stereo := mediaFormat{known: true, audio: []audioFormat{{codec: "ac3", rate: 48000, channels: 2}}}
	if _, same := p.reopenPlan(stereo); !same.AudioCopy {
		t.Fatal("converted compatible stereo")
	}
	_, back := p.reopenPlan(tl.format)
	if !back.AudioCopy || !back.VideoCopy || back.AudioCodec != "ac3" {
		t.Fatalf("return %+v", back)
	}
}

func TestTVRelayBackupSound(t *testing.T) {
	before := audioFormat{codec: "ac3", rate: 48000, channels: 6}
	tl := &ownedTimeline{hint: slateProfile{container: "ts"}, format: mediaFormat{known: true, audio: []audioFormat{before}}}
	p := &relayProducer{caps: plexTV, tl: tl}
	d := core.Decision{Kind: core.DecisionRemux, Container: "mpegts", VideoCopy: true, VideoCodec: "h264", AudioCopy: true, AudioStream: 7, AudioCodec: "aac"}
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "video", Codec: "h264", Width: 1280, Height: 720},
		{Index: 1, Type: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000},
		{Index: 7, Type: "audio", Codec: "aac", Channels: 6, SampleRate: 48000},
	}}
	check := func(copyAudio bool) {
		t.Helper()
		got := p.keepAudio(info, d)
		if !got.VideoCopy || got.AudioStream != 7 || got.AudioCopy != copyAudio || (!copyAudio && (got.AudioCodec != "ac3" || got.AudioChannels != 6 || got.AudioSampleRate != 48000)) {
			t.Fatalf("backup %+v", got)
		}
	}
	check(false)
	p.caps = core.ClientCaps{Protocol: "plex", Product: "Plex for iOS", Platform: "iOS"}
	check(true)
	p.caps = plexTV
	d.Container = "fmp4"
	check(true)
	d.Container = "mpegts"
	d.AudioCodec, info.Streams[2].Codec = "ac3", "ac3"
	check(true)
	info.Streams[2].SampleRate = 44100
	check(true)
	d.AudioCodec, info.Streams[2].Codec = "aac", "aac"
	tl.format = mediaFormat{}
	check(true)
}
