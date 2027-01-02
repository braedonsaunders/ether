package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Plex Web plays a conversion as DASH and shows text subtitles from one stream
// it opens beside the picture. The server it talks to has no card: the picture
// comes from the other server whether subtitles are off, on or switched, and
// the text is at the film's time after a skip and after that server is gone.
func TestPlexWebFilmIsConvertedByTheOtherServer(t *testing.T) {
	const seconds, cueEvery = 120, 2
	dir := t.TempDir()
	// Each line names its own time, so a late or early one is plain.
	var tracks []string
	for _, word := range []string{"line", "ligne"} {
		var srt strings.Builder
		for i := range seconds / cueEvery {
			at := i * cueEvery
			fmt.Fprintf(&srt, "%d\n00:%02d:%02d,000 --> 00:%02d:%02d,500\n%s %d\n\n", i+1, at/60, at%60, (at+1)/60, (at+1)%60, word, i)
		}
		path := filepath.Join(dir, word+".srt")
		if err := os.WriteFile(path, []byte(srt.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		tracks = append(tracks, path)
	}
	t.Setenv("ETHER_TEST_CONVERTER_FFMPEG", otherEncoder(t))
	f := newConvertedFilm(t, pairOptions{seconds: seconds, tracks: tracks})
	f.stop()
	ctx := t.Context()
	app := &balancedApp{t: t, pair: f.pair, header: http.Header{
		"X-Plex-Token": {"test-owner"}, "X-Plex-Client-Identifier": {"web"}, "X-Plex-Session-Identifier": {"web"},
		"X-Plex-Product": {"Plex Web"}, "X-Plex-Platform": {"Chrome"}, "Accept": {"application/json"},
		"X-Plex-Client-Profile-Extra": {"add-transcode-target(type=videoProfile&context=streaming&protocol=dash&container=mp4&videoCodec=h264&audioCodec=aac)"},
	}}
	ask := func(t *testing.T, path string) *http.Response {
		t.Helper()
		app.next = 0 // everything an app asks reaches the same door
		resp := app.request(ctx, http.MethodGet, path, "")
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("%s: %d %.200s", path, resp.StatusCode, body)
		}
		return resp
	}
	get := func(t *testing.T, path string) []byte {
		t.Helper()
		resp := ask(t, path)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return body
	}
	var item struct {
		MediaContainer struct {
			Metadata []struct {
				Media []struct {
					Part []struct {
						Stream []struct {
							ID         json.Number `json:"id"`
							StreamType int         `json:"streamType"`
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(get(t, "/library/metadata/"+f.pair.title.Key.String()), &item); err != nil {
		t.Fatal(err)
	}
	var subtitles []string
	// The app plays the first version of the film (mediaIndex 0).
	for _, stream := range item.MediaContainer.Metadata[0].Media[0].Part[0].Stream {
		if stream.StreamType == 3 {
			subtitles = append(subtitles, stream.ID.String())
		}
	}
	if len(subtitles) != 2 {
		t.Fatalf("subtitle tracks %v", subtitles)
	}
	// converting is the server that converts what the app plays now.
	converting := func(t *testing.T) string {
		t.Helper()
		rows, err := f.a.db.QueryContext(ctx, `SELECT node FROM placement_sessions WHERE retired=0`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var nodes []string
		for rows.Next() {
			var node string
			if err := rows.Scan(&node); err != nil {
				t.Fatal(err)
			}
			nodes = append(nodes, node)
		}
		return strings.Join(nodes, ",")
	}
	// elsewhere fails when the server the app talks to converts anything.
	elsewhere := func(t *testing.T, when string) {
		t.Helper()
		if n := f.a.localVideoEncoderCount("", ""); n != 0 {
			t.Fatalf("%s: the server without the card converts %d", when, n)
		}
	}
	const session, sound = "/video/:/transcode/universal/session/web/0/", "/video/:/transcode/universal/session/web/1/"
	var header, soundHeader []byte
	// decodes reads every frame of stream, as strict as a player is not.
	decodes := func(t *testing.T, stream []byte, output ...string) bool {
		t.Helper()
		decode := exec.CommandContext(ctx, f.pair.ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-xerror", "-err_detect", "explode", "-i", "pipe:0"}, output...)...)
		decode.Stdin = bytes.NewReader(stream)
		var errors bytes.Buffer
		decode.Stderr = &errors
		out, err := decode.Output()
		if errors.Len() > 0 {
			t.Logf("decoding: %.600s", errors.String())
		}
		return err == nil && errors.Len() == 0 && len(out) > 0
	}
	// picture takes piece n of the video and of the sound and decodes both.
	picture := func(t *testing.T, n int) {
		t.Helper()
		piece := get(t, session+strconv.Itoa(n)+".m4s")
		if !decodes(t, append(bytes.Clone(header), piece...), "-f", "rawvideo", "-pix_fmt", "gray", "pipe:1") {
			t.Fatalf("piece %d holds no picture", n)
		}
		if !decodes(t, append(bytes.Clone(soundHeader), get(t, sound+strconv.Itoa(n)+".m4s")...), "-f", "s16le", "pipe:1") {
			t.Fatalf("piece %d holds no sound", n)
		}
	}
	query := func(subtitle string) string {
		return url.Values{
			"path": {"/library/metadata/" + f.pair.title.Key.String()}, "mediaIndex": {"0"}, "partIndex": {"0"}, "protocol": {"dash"},
			"directPlay": {"0"}, "directStream": {"0"}, "hasMDE": {"1"}, "videoResolution": {"1280x720"}, "maxVideoBitrate": {"4000"},
			"session": {"web"}, "subtitles": {"auto"}, "subtitleStreamID": {subtitle}, "offset": {"0"},
		}.Encode()
	}
	// play starts the film with a subtitle track, or none, as Plex Web does.
	play := func(t *testing.T, subtitle string) {
		t.Helper()
		get(t, "/video/:/transcode/universal/decision?"+query(subtitle))
		if mpd := string(get(t, "/video/:/transcode/universal/start.mpd?"+query(subtitle))); !strings.Contains(mpd, "<MPD") {
			t.Fatalf("manifest: %.200s", mpd)
		}
		header, soundHeader = get(t, session+"header"), get(t, sound+"header")
		picture(t, 0)
		if node := converting(t); node != f.converter {
			t.Fatalf("converted by %q, not the other server %s", node, f.converter)
		}
		elsewhere(t, "at the start")
	}
	stop := func(t *testing.T) {
		t.Helper()
		get(t, "/video/:/transcode/universal/stop?session=web")
		// The converter takes one film at a time.
		until(t, "the conversion ends", func() bool { return converting(t) == "" })
	}
	// text opens the subtitle stream of a track. The returned func reads on until
	// the line that names cue n, which has to be at cue n's time.
	text := func(t *testing.T, subtitle, word string) (func(n int), func()) {
		t.Helper()
		resp := ask(t, "/video/:/transcode/universal/subtitles?"+query(subtitle))
		lines := bufio.NewScanner(resp.Body)
		got := map[string]bool{}
		read := func(n int) {
			t.Helper()
			want := fmt.Sprintf("%s %d", word, n)
			at := n * cueEvery
			start := fmt.Sprintf("0:%02d:%02d.00", at/60, at%60)
			var last []string
			for lines.Scan() {
				// One header and every line once, whoever converts.
				if line := lines.Text(); line != "" {
					if got[line] && (line == "[Script Info]" || strings.HasPrefix(line, "Dialogue:")) {
						t.Fatalf("sent twice: %q", line)
					}
					got[line] = true
					last = append(last, line)
					last = last[max(0, len(last)-6):]
				}
				fields := strings.SplitN(lines.Text(), ",", 10)
				if len(fields) != 10 || !strings.HasPrefix(fields[0], "Dialogue:") || fields[9] != want {
					continue
				}
				if fields[1] != start {
					t.Fatalf("%q is at %s, want %s", want, fields[1], start)
				}
				return
			}
			t.Fatalf("the text ended before %q: %v; last lines %q", want, lines.Err(), last)
		}
		return read, func() { resp.Body.Close() }
	}

	until(t, "the earlier conversion ends", func() bool { return converting(t) == "" })

	t.Run("off", func(t *testing.T) {
		play(t, "0")
		stop(t)
	})
	t.Run("on, switched, skipped", func(t *testing.T) {
		play(t, subtitles[0])
		read, done := text(t, subtitles[0], "line")
		defer done()
		read(1)
		// The other track, picked while the film plays.
		other, otherDone := text(t, subtitles[1], "ligne")
		other(2)
		otherDone()
		elsewhere(t, "after another track was picked")
		picture(t, 25)
		elsewhere(t, "after a skip")
		// The text runs a little ahead of the player, as the picture does.
		read(27)
		stop(t)
		// Or picked with a new start, as Plex Web does for some changes.
		play(t, subtitles[1])
		changed, changedDone := text(t, subtitles[1], "ligne")
		defer changedDone()
		changed(3)
		elsewhere(t, "after a new start with another track")
		stop(t)
	})
	t.Run("the converter is lost", func(t *testing.T) {
		play(t, subtitles[0])
		read, done := text(t, subtitles[0], "line")
		defer done()
		read(1)
		f.kill()
		for n := 1; n < 28; n++ {
			picture(t, n)
		}
		if n := f.a.localVideoEncoderCount("", ""); n != 1 {
			t.Fatalf("the film goes on in %d conversions here", n)
		}
		// Far past what the lost server had read when it went.
		read(28)
	})
}
