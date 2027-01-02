package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

type lateFileIndexer struct {
	bedrockLabIndexer
	delay time.Duration
}

func (i *lateFileIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	select {
	case <-time.After(i.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return i.bedrockLabIndexer.Search(ctx, req)
}

// A real listener would keep the virtual clock from moving. Nothing dials the
// source server here.
type idleListener struct {
	done  chan struct{}
	close sync.Once
}

func (l *idleListener) Accept() (net.Conn, error) { <-l.done; return nil, net.ErrClosed }
func (l *idleListener) Close() error              { l.close.Do(func() { close(l.done) }); return nil }
func (l *idleListener) Addr() net.Addr            { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }

// lateFile is an episode Ether has never opened. The search and the header read
// take as long as a case says, on the virtual clock of a synctest bubble.
type lateFile struct {
	t   *testing.T
	f   *fixture
	hdr map[string]string
}

func newLateFile(t *testing.T, product, release string, search, probe time.Duration) *lateFile {
	t.Helper()
	// The bubble starts in 2000, before the episode aired.
	time.Sleep(time.Until(fixedNow))
	cfg := config.Defaults(t.TempDir())
	const size = int64(2) << 30
	idx := &lateFileIndexer{delay: search, bedrockLabIndexer: bedrockLabIndexer{byEpisode: map[int]core.Release{}}}
	for episode, name := range map[int]string{1: release, 2: strings.Replace(release, "E01", "E02", 1)} {
		idx.byEpisode[episode] = core.Release{ID: name, GUID: name, Indexer: "stremio-usenet-addon", Name: name,
			Size: size, PubDate: fixedNow.Add(-24 * time.Hour), NZBURL: "offline", Info: releaseparse.Parse(name)}
	}
	f := newFixture(func(d *testServerDeps) {
		d.DisableEnrichment = true
		setDepsConfig(d, func() config.Config { return cfg })
	})
	rs := resolver.New(idx, nil, nil, cfg, resolver.Options{})
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tr := &issue94Transcoder{f.trans}
	mgr, err := playback.New(playback.Deps{
		Catalog: f.catalog, State: f.state, Resolver: rs, Engine: &shieldLocalEngine{size: size}, Transcoder: tr, DB: db,
		SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
		NativeProbe: func(ctx context.Context, s core.MediaSource) (*core.MediaInfo, error) {
			select {
			case <-time.After(probe):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &core.MediaInfo{Container: "mkv", Duration: bbE1.Runtime, BitrateKbps: 5000, Size: s.Size(), Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Profile: "high", Level: 40, Width: 1920, Height: 1080, BitDepth: 8, Default: true},
				{Index: 1, Type: "audio", Codec: "eac3", Language: "eng", Channels: 6, Default: true},
			}}, nil
		},
	}, cfg, playback.Options{
		SessionSurface: func(surface string) string {
			if surface == "plex" {
				return ""
			}
			return surface
		},
		DataDir: t.TempDir(),
		Listen: func(string, string) (net.Listener, error) {
			return &idleListener{done: make(chan struct{})}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.setPlayback(mgr)
	f.srv.setVariants(rs)
	f.srv.setTranscoder(tr)
	t.Cleanup(func() {
		f.broker.Close(context.Background())
		f.srv.Close()
		mgr.Close()
		rs.Close()
		db.Close()
	})
	return &lateFile{t: t, f: f, hdr: map[string]string{
		"Accept": "application/json", "X-Plex-Product": product, "X-Plex-Platform": "Android",
		"X-Plex-Device": "BRAVIA 4K VH2", "X-Plex-Client-Identifier": "first-play", "X-Plex-Client-Profile-Name": "Android",
	}}
}

func (l *lateFile) read(method, target string) []byte {
	l.t.Helper()
	rec := l.f.request(l.t, method, target, l.hdr)
	if rec.Code != http.StatusOK {
		l.t.Fatalf("%s %s: HTTP %d %s", method, target, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

type lateFileBody struct {
	MediaContainer struct {
		PlayQueueID int64 `json:"playQueueID"`
		Metadata    []struct {
			RatingKey string `json:"ratingKey"`
			Media     []struct {
				Part []struct {
					Stream []struct {
						StreamType int    `json:"streamType"`
						Codec      string `json:"codec"`
						Decision   string `json:"decision"`
					} `json:"Stream"`
				} `json:"Part"`
			} `json:"Media"`
		} `json:"Metadata"`
	} `json:"MediaContainer"`
}

func (l *lateFile) parse(body []byte) lateFileBody {
	l.t.Helper()
	var out lateFileBody
	if err := json.Unmarshal(body, &out); err != nil {
		l.t.Fatalf("%v: %s", err, body)
	}
	return out
}

// queue presses Play and reports the queue and whether the episode's row named
// the picture's codec and a sound track.
func (l *lateFile) queue() (int64, bool) {
	l.t.Helper()
	path := "/library/metadata/" + bbE1.Key.String()
	uri := url.QueryEscape("server://" + l.f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
	body := l.parse(l.read(http.MethodPost, "/playQueues?type=video&continuous=1&uri="+uri))
	return body.MediaContainer.PlayQueueID, l.rowNames(body, bbE1.Key)
}

func (l *lateFile) rowNames(body lateFileBody, key core.RatingKey) bool {
	l.t.Helper()
	for _, row := range body.MediaContainer.Metadata {
		if row.RatingKey != key.String() {
			continue
		}
		picture, sound := false, false
		for _, st := range row.Media[0].Part[0].Stream {
			picture = picture || st.StreamType == 1 && st.Codec != ""
			sound = sound || st.StreamType == 2
		}
		return picture && sound
	}
	l.t.Fatalf("no row for %s", key)
	return false
}

// convert asks what the app asks when it won't play the original, and returns
// what Ether does with the picture.
func (l *lateFile) convert(key core.RatingKey, extra string) string {
	l.t.Helper()
	raw := l.read(http.MethodGet, "/video/:/transcode/universal/decision?"+lateFileQuery(key)+extra)
	body := l.parse(raw)
	if len(body.MediaContainer.Metadata) == 1 && len(body.MediaContainer.Metadata[0].Media) == 1 {
		for _, st := range body.MediaContainer.Metadata[0].Media[0].Part[0].Stream {
			if st.StreamType == 1 {
				return st.Decision
			}
		}
	}
	l.t.Fatalf("decision without a video track: %s", raw)
	return ""
}

func lateFileQuery(key core.RatingKey) string {
	return url.Values{"path": {"/library/metadata/" + key.String()}, "mediaIndex": {"0"}, "partIndex": {"0"},
		"protocol": {"hls"}, "hasMDE": {"1"}, "directPlay": {"0"}, "directStream": {"0"}, "session": {key.String()}}.Encode()
}

const (
	lateFileNamed = "Boundary.Bay.S01E01.1080p.WEB-DL.H264.DDP5.1-GRP"
	lateFileBare  = "Boundary.Bay.S01E01-GRP"
)

// Plex for Android asks for a conversion when the play queue row didn't name
// the file's picture and sound. Ether sends such a row when the search or the
// header read outlasts the queue's wait, and then must not encode a file the
// device shows as it is.
func TestAndroidFirstPlayOfALateFileIsNotEncoded(t *testing.T) {
	const tv, phone = "Plex for Android (TV)", "Plex for Android (Mobile)"
	const limit, header = core.SelectedSourcePreparationTimeout, 3 * time.Second
	for _, tc := range []struct {
		name, product, release string
		search, probe          time.Duration
		extra                  string
		named                  bool // the queue row names the file
		video                  string
	}{
		{"found and read in time", tv, lateFileNamed, 0, header, "", true, "transcode"},
		{"found after the queue's limit", tv, lateFileNamed, limit + 5*time.Second, header, "", false, "copy"},
		{"read after the limit, the name says nothing", tv, lateFileBare, limit - 2*time.Second, header, "", false, "copy"},
		{"read after the limit, the name gives the picture", tv, lateFileNamed, limit - 2*time.Second, header, "", false, "copy"},
		{"on a phone", phone, lateFileBare, limit - 2*time.Second, header, "", false, "copy"},
		{"at Original, as the app sends it", tv, lateFileBare, limit - 2*time.Second, header, "&videoQuality=100&videoResolution=", false, "copy"},
		// A chosen quality is the viewer's own wish.
		{"with a chosen resolution", tv, lateFileBare, limit - 2*time.Second, header, "&videoResolution=1920x1080", false, "transcode"},
		{"another app", "Plex for iOS", lateFileBare, limit - 2*time.Second, header, "", false, "transcode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Runs last: the closed broker's sweeper leaves on its next tick.
				t.Cleanup(func() { time.Sleep(time.Minute) })
				l := newLateFile(t, tc.product, tc.release, tc.search, tc.probe)
				if _, named := l.queue(); named != tc.named {
					t.Fatalf("queue row names the file = %t, want %t", named, tc.named)
				}
				if got := l.convert(bbE1.Key, tc.extra); got != tc.video {
					t.Errorf("video %q, want %q", got, tc.video)
				}
				// The app's loader may leave the quality out on start. It then
				// gets what the decision said.
				l.read(http.MethodGet, "/video/:/transcode/universal/start.m3u8?"+lateFileQuery(bbE1.Key))
				l.f.trans.mu.Lock()
				defer l.f.trans.mu.Unlock()
				if len(l.f.trans.sessions) != 1 {
					t.Fatalf("start made %d conversions, want 1", len(l.f.trans.sessions))
				}
				for _, h := range l.f.trans.sessions {
					if h.req.Decision.VideoCopy != (tc.video == "copy") {
						t.Errorf("start, after a decision of %q: %+v", tc.video, h.req.Decision)
					}
				}
			})
		})
	}
}

// A row read again has the facts. The app may already have asked from the
// first one, so the answer stays. The next press gets a new queue with the
// facts, and then a conversion is a conversion again.
func TestAndroidLateRowIsForgottenByTheNextPlayQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { time.Sleep(time.Minute) })
		l := newLateFile(t, "Plex for Android (TV)", lateFileBare, core.SelectedSourcePreparationTimeout-2*time.Second, 3*time.Second)
		id, named := l.queue()
		if named {
			t.Fatal("the first queue row already named the file")
		}
		time.Sleep(10 * time.Second)
		reread := l.parse(l.read(http.MethodGet, fmt.Sprintf("/playQueues/%d?own=1", id)))
		if !l.rowNames(reread, bbE1.Key) {
			t.Fatal("the queue read again still doesn't name the file")
		}
		if got := l.convert(bbE1.Key, ""); got != "copy" {
			t.Errorf("after the reread: video %q, want copy", got)
		}
		l.read(http.MethodGet, "/video/:/transcode/universal/stop?session="+bbE1.Key.String())
		if _, named := l.queue(); !named {
			t.Fatal("the second queue row doesn't name the file")
		}
		if got := l.convert(bbE1.Key, ""); got != "transcode" {
			t.Errorf("after the next press: video %q, want transcode", got)
		}
	})
}

// The queue also lists what plays next. Those rows never name a file Ether has
// not opened, and the app moves on to them with what it has.
func TestAndroidNextEpisodeOfTheQueueIsNotEncoded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { time.Sleep(time.Minute) })
		l := newLateFile(t, "Plex for Android (TV)", lateFileNamed, 0, time.Second)
		path := "/library/metadata/" + bbE1.Key.String()
		uri := url.QueryEscape("server://" + l.f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
		body := l.parse(l.read(http.MethodPost, "/playQueues?type=video&continuous=1&uri="+uri))
		if l.rowNames(body, bbE2.Key) {
			t.Fatal("the row of the unopened next episode names its file")
		}
		if got := l.convert(bbE2.Key, ""); got != "copy" {
			t.Errorf("next episode: video %q, want copy", got)
		}
	})
}
