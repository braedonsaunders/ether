package core

import "testing"

// Release names say "mpeg2" and "xvid" where players and probes use the
// official "mpeg2video" and "mpeg4". Every spelling must keep working.
func TestClientCapsKnowsOfficialVideoNames(t *testing.T) {
	for _, tc := range []struct {
		declared, codec string
		want            bool
	}{
		{"mpeg2video", "mpeg2", true},
		{"mpeg2", "mpeg2video", true},
		{"mpeg2", "mpeg2", true},
		{"mpeg2video", "mpeg2video", true},
		{"mpeg4", "xvid", true},
		{"xvid", "xvid", true},
		{"mpeg4", "mpeg4", true},
		{"xvid", "mpeg4", false}, // XviD is one encoder of the wider MPEG-4 Part 2
		{"mpeg4", "mpeg2", false},
		{"h264", "xvid", false},
		{"h264", "mpeg2", false},
		{"av01", "av1", true},
	} {
		if got := (ClientCaps{VideoCodecs: []string{tc.declared}}).SupportsVideo(tc.codec); got != tc.want {
			t.Errorf("client %s, video %s: got %v, want %v", tc.declared, tc.codec, got, tc.want)
		}
	}
}

func TestClientCapsKnowsUnderscoreEAC3JOC(t *testing.T) {
	caps := ClientCaps{AudioCodecs: []string{"eac3_joc"}}
	for _, codec := range []string{"eac3", "eac3-joc", "eac3_joc"} {
		if !caps.SupportsAudio(codec) {
			t.Errorf("%s should play on a client that declares eac3_joc", codec)
		}
	}
	caps.ConvertSurroundAudio = true
	if caps.SupportsAudio("eac3_joc") {
		t.Error("the surround conversion rule must cover eac3_joc")
	}
}
