package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/testutil/pgssub"
)

// A subtitle drawn into the picture is converted by another server like any
// other film: the picture one straight from the film, the text one after that
// server has taken the track and its font out of it.
func TestBurnedSubtitlesAreConvertedByAnotherServer(t *testing.T) {
	dir := t.TempDir()
	text, pictures := filepath.Join(dir, "text.ass"), filepath.Join(dir, "pictures.sup")
	if err := os.WriteFile(text, []byte(`[Script Info]
ScriptType: v4.00+
PlayResX: 1920
PlayResY: 1080

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Anton,220,&H00FFFFFF,&H00FFFFFF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,0,0,2,10,10,60,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.00,0:01:04.00,Default,,0,0,0,,MMMMMMMMMMMM
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pictures, pgssub.Bars([2]int{0, 64}), 0o600); err != nil {
		t.Fatal(err)
	}
	// The test machine has no fonts of its own.
	font, err := filepath.Abs("../overlays/anton.ttf")
	if err != nil {
		t.Fatal(err)
	}
	f := newConvertedFilm(t, pairOptions{film: "color=black:size=1920x1080:rate=24", tracks: []string{text, pictures}, font: font})
	f.stop()
	ctx := t.Context()
	door := f.a.cluster.Self().ID
	// Plex Web, asked to burn subtitles in, text ones included.
	app := &balancedApp{t: t, pair: f.pair, header: http.Header{
		"X-Plex-Token": {"test-owner"}, "X-Plex-Client-Identifier": {"web"}, "X-Plex-Session-Identifier": {"web"},
		"X-Plex-Product": {"Plex Web"}, "X-Plex-Platform": {"Chrome"}, "Accept": {"application/json"},
		"X-Plex-Client-Profile-Extra": {"add-transcode-target(type=videoProfile&context=streaming&protocol=dash&container=mp4&videoCodec=h264&audioCodec=aac)"},
	}}
	get := func(t *testing.T, path string) []byte {
		t.Helper()
		app.next = 0
		resp := app.request(ctx, http.MethodGet, path, "")
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v %.200s", path, resp.StatusCode, err, body)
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
							Codec      string      `json:"codec"`
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(get(t, "/library/metadata/"+f.pair.title.Key.String()), &item); err != nil {
		t.Fatal(err)
	}
	subtitles := map[string]string{}
	for _, m := range item.MediaContainer.Metadata[0].Media {
		for _, part := range m.Part {
			for _, stream := range part.Stream {
				if stream.StreamType == 3 {
					subtitles[stream.Codec] = stream.ID.String()
				}
			}
		}
	}
	running := func(t *testing.T) map[string]string {
		t.Helper()
		rows, err := f.a.db.QueryContext(ctx, `SELECT session,node FROM placement_sessions WHERE retired=0`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		nodes := map[string]string{}
		for rows.Next() {
			var session, node string
			if err := rows.Scan(&session, &node); err != nil {
				t.Fatal(err)
			}
			nodes[session] = node
		}
		return nodes
	}
	for _, codec := range []string{"ass", "pgs"} {
		t.Run(codec, func(t *testing.T) {
			if subtitles[codec] == "" {
				t.Fatalf("the film offers %v", subtitles)
			}
			// The converter takes one film at a time.
			until(t, "the earlier conversion ends", func() bool { return len(running(t)) == 0 })
			query := url.Values{
				"path": {"/library/metadata/" + f.pair.title.Key.String()}, "mediaIndex": {"0"}, "partIndex": {"0"}, "protocol": {"dash"},
				"directPlay": {"0"}, "directStream": {"0"}, "hasMDE": {"1"}, "videoResolution": {"1280x720"}, "maxVideoBitrate": {"4000"},
				"session": {codec}, "subtitles": {"burn"}, "subtitleStreamID": {subtitles[codec]},
			}.Encode()
			get(t, "/video/:/transcode/universal/decision?"+query)
			if mpd := string(get(t, "/video/:/transcode/universal/start.mpd?"+query)); !strings.Contains(mpd, "<MPD") {
				t.Fatalf("manifest: %.200s", mpd)
			}
			pieces := "/video/:/transcode/universal/session/" + codec + "/0/"
			piece := append(get(t, pieces+"header"), get(t, pieces+"0.m4s")...)
			for _, node := range running(t) {
				if node == door {
					t.Fatal("the door converts it")
				}
			}
			if len(running(t)) != 1 {
				t.Fatalf("not converted by another server: %v", running(t))
			}
			decode := exec.CommandContext(ctx, f.pair.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", "pipe:0", "-frames:v", "1", "-f", "rawvideo", "-pix_fmt", "gray", "pipe:1")
			decode.Stdin = bytes.NewReader(piece)
			picture, err := decode.Output()
			if err != nil {
				t.Fatal(err)
			}
			white := 0
			for _, level := range picture {
				if level > 180 {
					white++
				}
			}
			// The film is black, so anything white in it is the subtitle.
			if len(picture) == 0 || white < len(picture)/200 {
				t.Fatalf("%d of %d points are white: the subtitle is not in the picture", white, len(picture))
			}
			get(t, "/video/:/transcode/universal/stop?session="+codec)
		})
	}
}
