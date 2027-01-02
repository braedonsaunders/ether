package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func slimView(t *testing.T, file []byte, keep ...int) (*hevcCopyView, error) {
	t.Helper()
	wanted := map[int]bool{}
	for _, k := range keep {
		wanted[k] = true
	}
	r := &indexReader{ctx: context.Background(), src: bytes.NewReader(file), size: int64(len(file)), left: copyMovieLimit + (32 << 10)}
	return buildKeepTracksView(r, wanted, 0)
}

func slimBytes(t *testing.T, file []byte, v *hevcCopyView, start, length int64) []byte {
	t.Helper()
	var out bytes.Buffer
	raw := func(w io.Writer, at, n int64) error {
		_, err := w.Write(file[at : at+n])
		return err
	}
	if err := v.writeRange(&out, start, length, raw); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func slimBox(kind string, body ...[]byte) []byte {
	joined := bytes.Join(body, nil)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(len(joined)+8)), kind...), joined...)
}

func slimTrack() []byte {
	return slimBox("trak", slimBox("mdia", slimBox("minf", slimBox("stbl", slimBox("stsd", make([]byte, 8)), slimBox("stts", make([]byte, 8))))))
}

func TestMP4KeepTracksViewHidesOnlyUnusedTables(t *testing.T) {
	file := append(slimBox("ftyp", make([]byte, 4)), slimBox("moov", slimTrack(), slimTrack(), slimTrack())...)
	view, err := slimView(t, file, 0, 2)
	if err != nil || view == nil || len(view.patches) != 1 {
		t.Fatalf("view=%+v err=%v", view, err)
	}
	got := slimBytes(t, file, view, 0, int64(len(file)))
	if len(got) != len(file) || bytes.Count(got, []byte("stts")) != 2 || bytes.Count(got, []byte("free")) != 1 || bytes.Count(got, []byte("stsd")) != 3 {
		t.Fatalf("patched file: %q", got)
	}
	// A range that starts or ends inside a patched box reads the same bytes.
	at := view.patches[0].at
	for _, start := range []int64{0, at - 1, at + 1, at + 3, at + 4} {
		for _, length := range []int64{1, 2, 7} {
			if part := slimBytes(t, file, view, start, length); !bytes.Equal(part, got[start:start+length]) {
				t.Fatalf("range %d+%d = %q, want %q", start, length, part, got[start:start+length])
			}
		}
	}
}

func TestMP4KeepTracksViewLeavesUnusualFilesAlone(t *testing.T) {
	ftyp := slimBox("ftyp", make([]byte, 4))
	overrun := slimTrack()
	binary.BigEndian.PutUint32(overrun[8:], 4096)
	for name, file := range map[string][]byte{
		"fragmented":      append(append([]byte{}, ftyp...), slimBox("moov", slimTrack(), slimBox("mvex"))...),
		"fragments":       append(append(append([]byte{}, ftyp...), slimBox("moov", slimTrack(), slimTrack())...), slimBox("moof")...),
		"length mismatch": append(append([]byte{}, ftyp...), slimBox("moov", slimTrack(), overrun)...),
		"missing track":   append(append([]byte{}, ftyp...), slimBox("moov", slimTrack())...),
		"no movie box":    ftyp,
	} {
		if view, _ := slimView(t, file, 1); view != nil {
			t.Errorf("%s: got a view", name)
		}
	}
}

// The narrowed file must convert to the same output as the file itself, also
// after a change of sound track. One difference is allowed: after a seek,
// FFmpeg keeps the lead-in packet of the chosen sound track, as it does for the
// first sound track of the whole file, where it drops it for later ones.
func TestMP4KeepTracksViewConvertsTheSame(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "many.mp4")
	args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc=size=160x90:rate=24:duration=6"}
	for i := range 12 {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency="+strconv.Itoa(300+100*i)+":duration=6")
	}
	for i := range 13 {
		args = append(args, "-map", strconv.Itoa(i))
	}
	args = append(args, "-c:v", "mpeg4", "-g", "24", "-c:a", "aac", path)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, ff, args...).CombinedOutput(); err != nil {
		t.Fatalf("make file: %v %s", err, out)
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, audio := range []int{1, 7} {
		view, err := slimView(t, file, 0, audio)
		if err != nil || view == nil {
			t.Fatalf("view: %v", err)
		}
		slim := slimBytes(t, file, view, 0, int64(len(file)))
		serve := func(body []byte) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "film.mp4", time.Time{}, bytes.NewReader(body))
			}))
		}
		whole, narrow := serve(file), serve(slim)
		track := "0:" + strconv.Itoa(audio)
		// packets lists what one output stream got, decoded or copied.
		packets := func(input, stream string, args ...string) []string {
			all := append(append([]string{"-v", "error"}, args...), "-f", "framemd5", "-")
			all[slices.Index(all, "IN")] = input
			out, err := exec.CommandContext(ctx, ff, all...).Output()
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			var got []string
			for _, line := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(line, stream+",") {
					got = append(got, line)
				}
			}
			if len(got) == 0 {
				t.Fatalf("no output for stream %s", stream)
			}
			return got
		}
		decoded := []string{"-i", "IN", "-map", "0:0", "-map", track}
		for _, stream := range []string{"0", "1"} {
			if !slices.Equal(packets(whole.URL, stream, decoded...), packets(narrow.URL, stream, decoded...)) {
				t.Errorf("track %d: stream %s decodes differently", audio, stream)
			}
		}
		for _, at := range []string{"0", "3.5"} {
			copied := []string{"-ss", at, "-i", "IN", "-map", "0:0", "-map", track, "-c", "copy"}
			if !slices.Equal(packets(whole.URL, "0", copied...), packets(narrow.URL, "0", copied...)) {
				t.Errorf("track %d from %ss: video differs", audio, at)
			}
			a, b := packets(whole.URL, "1", copied...), packets(narrow.URL, "1", copied...)
			if len(b) == len(a)+1 {
				b = b[1:]
			}
			if !slices.Equal(a, b) {
				t.Errorf("track %d from %ss: sound differs: %d and %d packets", audio, at, len(a), len(b))
			}
		}
		whole.Close()
		narrow.Close()
	}
}
