package transcode

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The buffering period of this film names a decoder model that its SPS does not
// have, as in #1941. Players do not care, but a filter that reads those units
// refuses every keyframe, and without one no segment begins.
func TestStripDolbyVisionKeepsEveryKeyframe(t *testing.T) {
	e := newRealEnv(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	if !strings.Contains(run(e.ffmpeg, "-hide_banner", "-encoders"), "libx265") {
		t.Skip("libx265 unavailable")
	}
	units := func(hrd string) [][]byte {
		path := filepath.Join(t.TempDir(), "film.hevc")
		run(e.ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24", "-t", "4", "-c:v", "libx265", "-b:v", "500k", "-x265-params",
			"keyint=24:min-keyint=24:scenecut=0:repeat-headers=1:vbv-maxrate=1000:vbv-bufsize=1000:bframes=0:log-level=error:hrd="+hrd, path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var out [][]byte
		for _, u := range bytes.Split(data, []byte{0, 0, 1})[1:] {
			out = append(out, bytes.TrimRight(u, "\x00"))
		}
		return out
	}
	kind := func(u []byte) byte { return u[0] >> 1 & 63 }
	const vps, sps, rpu = 32, 33, 62
	plain := map[byte][]byte{}
	for _, u := range units("0") {
		plain[kind(u)] = u
	}
	var film bytes.Buffer
	for _, u := range units("1") {
		if k := kind(u); k == vps || k == sps {
			u = plain[k]
		}
		film.Write(append([]byte{0, 0, 0, 1}, u...))
		if kind(u) < vps { // a picture, and its Dolby Vision layer after it
			film.Write([]byte{0, 0, 0, 1, rpu << 1, 1, 0x19, 8, 9, 1})
		}
	}
	raw, input := filepath.Join(e.dir, "layer.hevc"), filepath.Join(e.dir, "layer.mkv")
	if err := os.WriteFile(raw, film.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	run(e.ffmpeg, "-v", "error", "-framerate", "24", "-i", raw, "-c", "copy", "-bsf:v", "setts=pts=N/24/TB:dts=N/24/TB", input)

	info := mustParse(t, "mkv_dv_p8.json")
	for container, name := range map[string]string{ContainerMPEGTS: "out.ts", ContainerFMP4: "out.mp4"} {
		spec := runSpec{Info: info, Input: input, Decision: core.Decision{Container: container, VideoCopy: true, AudioCopy: true, AudioStream: 1, StripDolbyVision: true}}
		output := filepath.Join(e.dir, name)
		run(e.ffmpeg, "-v", "error", "-i", input, "-c", "copy", "-bsf:v", argValue(buildCodecArgs(spec), "-bsf:v"), output)
		flags := run(e.ffprobe, "-v", "error", "-show_entries", "packet=flags", "-of", "csv=p=0", output)
		if got := strings.Count(flags, "K"); got != 4 {
			t.Errorf("%s: %d keyframes of 4", container, got)
		}
		left := run(e.ffmpeg, "-v", "error", "-i", output, "-c", "copy", "-bsf:v", "hevc_mp4toannexb", "-f", "hevc", "-")
		if bytes.Contains([]byte(left), []byte{0, 0, 1, rpu << 1, 1}) {
			t.Errorf("%s: the Dolby Vision layer is still there", container)
		}
	}
	// Plex on Android gets Matroska with a header of its own.
	probed, err := e.m.Probe(t.Context(), e.url("layer.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	v := probed.Video()
	v.DolbyVision, v.DolbyVisionProfile, v.DolbyVisionCompatibilityID = true, 8, 1
	hs, err := e.m.StartHLS(t.Context(), core.HLSRequest{SessionID: "it-dv-matroska", InputURL: e.url("layer.mkv"), Info: *probed,
		Decision: core.Decision{Kind: core.DecisionRemux, Container: ContainerMatroska, VideoCopy: true, AudioStream: -1, SubtitleStream: -1, StripDolbyVision: true}})
	if err != nil {
		t.Fatal(err)
	}
	played := filepath.Join(e.dir, "played.mkv")
	if err := os.WriteFile(played, append(fetch(t, hs, InitSegment), fetch(t, hs, 0)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if flags := run(e.ffprobe, "-v", "error", "-show_entries", "packet=flags", "-of", "csv=p=0", played); !strings.HasPrefix(flags, "K") {
		t.Errorf("Matroska does not begin with a keyframe: %q", flags)
	}
}

// The header loses its Dolby Vision record and nothing else: every other element
// keeps its place, and the checksum of the tracks fits again.
func TestMatroskaHeaderLosesItsDolbyVisionRecord(t *testing.T) {
	record := func(kind string) []byte {
		return rawElement(mkvAddMapping, rawElement(0x41a4, []byte("Dolby Vision configuration")), rawElement(mkvAddIDType, []byte(kind)), rawElement(mkvAddIDExtra, make([]byte, 24)))
	}
	header := func(kinds ...string) []byte {
		entry := [][]byte{rawUint(0xd7, 1), rawElement(0x86, []byte("V_MPEGH/ISO/HEVC"))}
		for _, kind := range kinds {
			entry = append(entry, record(kind))
		}
		entry = append(entry, rawElement(0xe0, rawUint(0xb0, 3840)))
		rest := bytes.Join([][]byte{rawElement(mkvTrackEntry, entry...), rawElement(mkvTrackEntry, rawUint(0xd7, 2))}, nil)
		sum := binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(rest))
		tracks := rawElement(mkvTracks, rawElement(mkvCRC32, sum), rest)
		return slices.Concat(rawElement(0x1a45dfa3, rawUint(0x4286, 1)), []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, rawElement(0x1549a966, rawUint(0x2ad7b1, 1e6)), tracks)
	}
	for _, tc := range []struct {
		kinds []string
		want  bool
	}{{nil, false}, {[]string{"hdr1"}, false}, {[]string{"dvcC"}, true}, {[]string{"dvvC", "hdr1", "hvcE"}, true}} {
		before := header(tc.kinds...)
		after := bytes.Clone(before)
		found, err := voidDolbyVisionRecords(after)
		if err != nil || found != tc.want || len(after) != len(before) {
			t.Fatalf("%v: found %v, %d of %d bytes, %v", tc.kinds, found, len(after), len(before), err)
		}
		if !tc.want {
			if !bytes.Equal(before, after) {
				t.Errorf("%v: changed a header without the record", tc.kinds)
			}
			continue
		}
		for _, gone := range []string{"dvcC", "dvvC", "hvcE", "Dolby"} {
			// What is not Dolby's stays with its name.
			if bytes.Count(after, []byte(gone)) > 0 && !(gone == "Dolby" && slices.Contains(tc.kinds, "hdr1")) {
				t.Errorf("%v: %s is still there", tc.kinds, gone)
			}
		}
		if slices.Contains(tc.kinds, "hdr1") && !bytes.Contains(after, []byte("hdr1")) {
			t.Errorf("%v: another record is gone", tc.kinds)
		}
		at := bytes.Index(after, []byte{0x16, 0x54, 0xae, 0x6b})
		_, body, _, err := ebmlElement(bytes.NewReader(after), int64(at), int64(len(after)))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := binary.LittleEndian.Uint32(after[body+2:]), crc32.ChecksumIEEE(after[body+6:]); got != want {
			t.Errorf("%v: checksum %08x, want %08x", tc.kinds, got, want)
		}
	}
	whole := header("dvcC")
	if _, err := voidDolbyVisionRecords(whole[:len(whole)-20]); err == nil {
		t.Error("a header that ends early is no header")
	}
}
