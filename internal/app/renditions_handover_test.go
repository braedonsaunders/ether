package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/testutil/pgssub"
)

// Apps that fetch their subtitles as HLS renditions take them from the server
// they talk to, piece by piece, while another server converts the picture: the
// text is at the film's time after a skip and after that server is gone, and
// words burned into the picture do not bring the conversion home.
func TestTextRenditionsOfAFilmTheOtherServerConverts(t *testing.T) {
	const seconds, cueEvery = 120, 2
	dir := t.TempDir()
	var srt strings.Builder
	for i := range seconds / cueEvery {
		at := i * cueEvery
		fmt.Fprintf(&srt, "%d\n00:%02d:%02d,000 --> 00:%02d:%02d,500\nline %d\n\n", i+1, at/60, at%60, (at+1)/60, (at+1)%60, i)
	}
	text, pictures := filepath.Join(dir, "text.srt"), filepath.Join(dir, "pictures.sup")
	if err := os.WriteFile(text, []byte(srt.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pictures, pgssub.Bars([2]int{0, seconds}), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newConvertedFilm(t, pairOptions{film: "color=black:size=1920x1080:rate=24", seconds: seconds, tracks: []string{text, pictures}})
	f.stop()
	ctx := t.Context()
	converting := func(t *testing.T) int {
		t.Helper()
		var n int
		if err := f.a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM placement_sessions WHERE retired=0`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// onTheOther fails unless the other server, and only it, converts.
	onTheOther := func(t *testing.T, when string) {
		t.Helper()
		var node string
		if err := f.a.db.QueryRowContext(ctx, `SELECT node FROM placement_sessions WHERE retired=0`).Scan(&node); err != nil || node != f.converter {
			t.Fatalf("%s: converted by %q, not the other server (%v)", when, node, err)
		}
		if n := f.a.localVideoEncoderCount("", ""); n != 0 {
			t.Fatalf("%s: the server without the card converts %d", when, n)
		}
	}
	// ask reads a whole answer of the server the app talks to.
	ask := func(t *testing.T, app *balancedApp, method, path, body string) []byte {
		t.Helper()
		app.next = 0
		resp := app.request(ctx, method, path, body)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode >= 300 {
			t.Fatalf("%s: %d %v %.300s", path, resp.StatusCode, err, raw)
		}
		return raw
	}
	// pieces are the addresses a playlist lists, after following a master to
	// its first variant. renditions are the subtitle playlists of the master.
	pieces := func(t *testing.T, app *balancedApp, playlist string) (list []string, renditions []string) {
		t.Helper()
		for range 3 {
			base, err := url.Parse(playlist)
			if err != nil {
				t.Fatal(err)
			}
			raw := string(ask(t, app, http.MethodGet, playlist, ""))
			list = nil
			for line := range strings.SplitSeq(raw, "\n") {
				line = strings.TrimSpace(line)
				uri := line
				if strings.HasPrefix(line, "#EXT-X-MEDIA:TYPE=SUBTITLES") {
					_, uri, _ = strings.Cut(line, `URI="`)
					uri = strings.TrimSuffix(uri, `"`)
				} else if line == "" || line[0] == '#' {
					continue
				}
				child, err := base.Parse(uri)
				if err != nil {
					t.Fatal(err)
				}
				if uri == line {
					list = append(list, child.RequestURI())
				} else {
					renditions = append(renditions, child.RequestURI())
				}
			}
			if !strings.Contains(raw, "#EXT-X-STREAM-INF") {
				return list, renditions
			}
			playlist = list[0]
		}
		t.Fatal("no media playlist")
		return nil, nil
	}
	// line takes text pieces until the one that has cue n, at cue n's time.
	line := func(t *testing.T, app *balancedApp, subtitles []string, n int) {
		t.Helper()
		at := n * cueEvery
		want := regexp.MustCompile(fmt.Sprintf(`00:%02d:%02d\.000 --> [^\n]*\n(<[^>]*>)?line %d\b`, at/60, at%60, n))
		// Pieces are two seconds or longer, so cue n is in piece n or earlier.
		for i := min(n, len(subtitles)-1); i >= 0; i-- {
			if want.Match(ask(t, app, http.MethodGet, subtitles[i], "")) {
				return
			}
		}
		t.Fatalf("no subtitle piece has line %d at its time", n)
	}
	// picture takes a piece of the video and returns how many points are white.
	picture := func(t *testing.T, app *balancedApp, path string) int {
		t.Helper()
		decode := exec.CommandContext(ctx, f.pair.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", "pipe:0", "-frames:v", "1", "-f", "rawvideo", "-pix_fmt", "gray", "pipe:1")
		decode.Stdin = bytes.NewReader(ask(t, app, http.MethodGet, path, ""))
		frame, err := decode.Output()
		if err != nil || len(frame) == 0 {
			t.Fatalf("%s holds no picture: %v", path, err)
		}
		white := 0
		for _, level := range frame {
			if level > 180 {
				white++
			}
		}
		return white * 200 / len(frame)
	}
	idle := func(t *testing.T) {
		t.Helper()
		until(t, "the conversion ends", func() bool { return converting(t) == 0 })
	}
	idle(t)

	// jellyfin asks for the film with a subtitle track, as Jellyfin's apps do.
	type jellyfinPlay struct {
		video, subtitles []string
		stop             func(*testing.T)
	}
	jellyfin := func(t *testing.T, codec string) jellyfinPlay {
		t.Helper()
		var info struct {
			PlaySessionID string
			MediaSources  []struct {
				TranscodingURL string
				MediaStreams   []struct {
					Type, Codec string
					Index       int
				}
			}
		}
		request := func(subtitle int) {
			t.Helper()
			raw := ask(t, f.app, http.MethodPost, "/jellyfin/Items/"+f.guid+"/PlaybackInfo", fmt.Sprintf(`{"IsPlayback":true,"SubtitleStreamIndex":%d,"EnableDirectPlay":false,"EnableDirectStream":false,"EnableTranscoding":true,"DeviceProfile":{"MaxStreamingBitrate":3000000,"TranscodingProfiles":[{"Container":"ts","Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls","Context":"Streaming","EnableSubtitlesInManifest":true}],"SubtitleProfiles":[{"Format":"vtt","Method":"Hls"},{"Format":"pgssub","Method":"Encode"}]}}`, subtitle))
			if err := json.Unmarshal(raw, &info); err != nil || len(info.MediaSources) == 0 {
				t.Fatalf("no plan: %s", raw)
			}
		}
		request(-1)
		selected := -1
		for _, stream := range info.MediaSources[0].MediaStreams {
			if stream.Type == "Subtitle" && strings.EqualFold(stream.Codec, codec) && selected < 0 {
				selected = stream.Index
			}
		}
		if selected < 0 {
			t.Fatalf("no %s track: %+v", codec, info.MediaSources[0].MediaStreams)
		}
		request(selected)
		play := jellyfinPlay{stop: func(t *testing.T) {
			t.Helper()
			ask(t, f.app, http.MethodDelete, "/jellyfin/Videos/ActiveEncodings?DeviceId=tv&PlaySessionId="+info.PlaySessionID, "")
			idle(t)
		}}
		var renditions []string
		play.video, renditions = pieces(t, f.app, "/jellyfin"+info.MediaSources[0].TranscodingURL)
		if len(renditions) == 0 {
			t.Fatal("the playlist offers no subtitles")
		}
		play.subtitles, _ = pieces(t, f.app, renditions[0])
		return play
	}

	t.Run("jellyfin, skipped", func(t *testing.T) {
		play := jellyfin(t, "subrip")
		picture(t, f.app, play.video[0])
		onTheOther(t, "at the start")
		line(t, f.app, play.subtitles, 1)
		skip := len(play.video) * 2 / 3
		picture(t, f.app, play.video[skip])
		onTheOther(t, "after a skip")
		// The pieces are as many as the video's, so this one is where it skipped.
		at := skip * seconds / len(play.video) / cueEvery
		line(t, f.app, play.subtitles, at+1)
		onTheOther(t, "after the text there")
		play.stop(t)
	})
	// A tester's film: a text track beside a picture one that is burned in.
	t.Run("jellyfin, picture subtitles burned in", func(t *testing.T) {
		play := jellyfin(t, "pgs")
		if picture(t, f.app, play.video[0]) == 0 {
			t.Fatal("the words are not in the picture")
		}
		onTheOther(t, "burning")
		play.stop(t)
	})
	t.Run("plex on iOS", func(t *testing.T) {
		app := &balancedApp{t: t, pair: f.pair, header: http.Header{
			"X-Plex-Token": {"test-owner"}, "X-Plex-Client-Identifier": {"phone"}, "X-Plex-Session-Identifier": {"phone"},
			"X-Plex-Product": {"Plex for iOS"}, "X-Plex-Platform": {"iOS"}, "Accept": {"application/json"},
		}}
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
		if err := json.Unmarshal(ask(t, app, http.MethodGet, "/library/metadata/"+f.pair.title.Key.String(), ""), &item); err != nil {
			t.Fatal(err)
		}
		selected := ""
		for _, stream := range item.MediaContainer.Metadata[0].Media[0].Part[0].Stream {
			if stream.StreamType == 3 && stream.Codec == "srt" {
				selected = stream.ID.String()
			}
		}
		query := url.Values{
			"path": {"/library/metadata/" + f.pair.title.Key.String()}, "mediaIndex": {"0"}, "partIndex": {"0"}, "protocol": {"hls"},
			"directPlay": {"0"}, "directStream": {"0"}, "hasMDE": {"1"}, "videoResolution": {"1280x720"}, "maxVideoBitrate": {"4000"},
			"session": {"phone"}, "subtitles": {"auto"}, "subtitleStreamID": {selected},
		}.Encode()
		ask(t, app, http.MethodGet, "/video/:/transcode/universal/decision?"+query, "")
		video, renditions := pieces(t, app, "/video/:/transcode/universal/start.m3u8?"+query)
		if len(renditions) == 0 {
			t.Fatalf("the playlist offers no subtitles (track %q)", selected)
		}
		subtitles, _ := pieces(t, app, renditions[0])
		picture(t, app, video[0])
		onTheOther(t, "at the start")
		line(t, app, subtitles, 1)
		onTheOther(t, "after the text")
		// The whole track as one stream, which some of Plex's apps ask for.
		app.next = 0
		resp := app.request(ctx, http.MethodGet, "/video/:/transcode/universal/subtitles?"+query+"&format=vtt", "")
		var got []byte
		for buf := make([]byte, 4096); !bytes.Contains(got, []byte("line 2")); {
			n, err := resp.Body.Read(buf)
			got = append(got, buf[:n]...)
			if err != nil {
				t.Fatalf("the text ended: %v %.300s", err, got)
			}
		}
		resp.Body.Close()
		onTheOther(t, "with the whole track")
		f.kill()
		for i := 1; i < min(len(video), 28); i++ {
			picture(t, app, video[i])
		}
		if n := f.a.localVideoEncoderCount("", ""); n != 1 {
			t.Fatalf("the film goes on in %d conversions here", n)
		}
		at := 27 * seconds / len(video) / cueEvery
		line(t, app, subtitles, at)
		ask(t, app, http.MethodGet, "/video/:/transcode/universal/stop?session=phone", "")
	})
}
