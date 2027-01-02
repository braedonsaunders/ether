package livetv

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	followupStart = "https://panel.example/live.m3u8?token=start-secret"
	followupPiece = "https://edge.example/piece.ts?token=edge-secret"
	followupList  = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n" + followupPiece + "\n"
)

func pluginFollowupSource(t *testing.T, log *slog.Logger, fetch lifecycleTransport) (*Service, Channel, StreamSource) {
	t.Helper()
	s := testService(t, Options{Logger: log})
	s.pluginStreamClient = &http.Client{Transport: fetch}
	s.SetPluginStreamURLAuthorizer(func(ctx context.Context, _ string, u, root *url.URL, allowCDN func(string) bool) (context.Context, bool, bool, error) {
		if allowCDN != nil && allowCDN(u.Hostname()) {
			return ctx, true, true, nil
		}
		if root != nil && allowCDN != nil && allowCDN(root.Hostname()) {
			return ctx, true, false, nil
		}
		return ctx, false, false, errStreamDestination
	})
	if _, err := s.o.DB.ExecContext(t.Context(), "INSERT INTO livetv_sources(id,data) VALUES(?,?)", "plugin-source",
		`{"id":"plugin-source","kind":"plugin:example.channels/channels","playbackCdnDomains":["panel.example"]}`); err != nil {
		t.Fatal(err)
	}
	return s, Channel{ID: "plugin-channel", SourceID: "plugin-source"}, StreamSource{ID: "main", URL: followupStart, Enabled: true}
}

func followupResponse(req *http.Request, body string) *http.Response {
	return &http.Response{Request: req, Header: make(http.Header), StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
}

func TestRelayKeepsAnEmptyHLSKeyURI(t *testing.T) {
	const none = `#EXT-X-KEY:METHOD=NONE,URI=""`
	for _, name := range []string{"ordinary", "plugin"} {
		t.Run(name, func(t *testing.T) {
			fetch := lifecycleTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/live.m3u8" {
					return followupResponse(req, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n"+none+"\n#EXTINF:4,\n/piece.ts\n"), nil
				}
				return followupResponse(req, "MEDIA"), nil
			})
			s, c, input := pluginFollowupSource(t, nil, fetch)
			if name == "ordinary" {
				c.SourceID = ""
				s.o.HTTPClient = &http.Client{Transport: fetch}
			}
			ctx := t.Context()
			ss := &session{ctx: ctx, info: SessionInfo{ID: c.ID, Channel: c}, inputURL: input.URL, inputSource: input}
			if err := s.grantInputForContext(ctx, ss, input, nil, false, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.revokeInput(ss) })
			root, err := s.relayInput(ss)
			if err != nil {
				t.Fatal(err)
			}
			status, _, body := relayGet(t, root, nil)
			refs := playlistURIs(body)
			if status != http.StatusOK || !strings.Contains(body, none) || len(refs) != 1 {
				t.Fatalf("playlist = HTTP %d, %q", status, body)
			}
			if status, _, content := relayGet(t, refs[0], nil); status != http.StatusOK || content != "MEDIA" {
				t.Fatalf("piece = HTTP %d, %q", status, content)
			}
		})
	}
}

func TestPluginOpenerRenewalChecksTheNewStart(t *testing.T) {
	for _, row := range []struct {
		name, host string
		approved   bool
	}{
		{"same approved host", "panel.example", true},
		{"newly approved host", "other-panel.example", true},
		{"manifest-only host", "manifest.example", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			fresh := "https://" + row.host + "/live.m3u8?token=fresh"
			var opens, renewed, foreignAuth, localHits int
			log := slog.New(slog.DiscardHandler)
			s, c, input := pluginFollowupSource(t, log, func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case followupStart:
					return followupResponse(req, followupList), nil
				case fresh:
					renewed++
					if req.Header.Get("Authorization") == "" || req.Header.Get("Cookie") == "" || req.Header.Get("X-Source") == "" {
						t.Error("the renewed start did not receive its headers")
					}
					location := "https://edge.example/new.m3u8"
					if !row.approved {
						location = "https://192.168.1.20/live.m3u8"
					}
					return &http.Response{Request: req, StatusCode: http.StatusFound, Body: http.NoBody, Header: http.Header{"Location": {location}}}, nil
				}
				if req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Header.Get("X-Source") != "" {
					foreignAuth++
				}
				switch req.URL.Hostname() {
				case "192.168.1.20":
					localHits++
				case "edge.example":
					if req.URL.Path == "/new.m3u8" {
						return followupResponse(req, followupList), nil
					}
				}
				return followupResponse(req, "MEDIA"), nil
			})
			ctx := t.Context()
			s.SetPluginStreamURLAuthorizer(func(ctx context.Context, _ string, u, root *url.URL, allowed func(string) bool) (context.Context, bool, bool, error) {
				if allowed(u.Hostname()) {
					return ctx, true, true, nil
				}
				if u.Hostname() == "manifest.example" || root != nil && allowed(root.Hostname()) {
					return ctx, true, false, nil
				}
				return ctx, false, false, errStreamDestination
			})
			s.SetStreamOpener(func(context.Context, Channel, StreamSource) (OpenedStream, error) {
				opens++
				if opens == 1 {
					return OpenedStream{URL: followupStart}, nil
				}
				return OpenedStream{URL: fresh, Headers: http.Header{
					"Authorization": {"source-secret"}, "Cookie": {"source=cookie"}, "X-Source": {"private"},
				}}, nil
			})
			input.URL = "plugin://example.channels/stream/channels/main"
			p := passthroughProducer{s: s, c: c, src: input, log: log, tl: newOwnedTimeline("test", log, nil, 0, nil)}
			t.Cleanup(p.releaseInput)
			if err := p.reresolve(ctx); err != nil {
				t.Fatalf("initial open: %v", err)
			}
			// The owner can change the source while the first link is playing.
			if _, err := s.o.DB.ExecContext(ctx, "UPDATE livetv_sources SET data=? WHERE id=?",
				`{"id":"plugin-source","kind":"plugin:example.channels/channels","playbackCdnDomains":["panel.example","other-panel.example"]}`, c.SourceID); err != nil {
				t.Fatal(err)
			}
			err := p.reresolve(ctx)
			if row.approved {
				if err != nil {
					t.Fatalf("approved renewal: %v", err)
				}
				piece, err := p.ingest.origin.get(ctx, followupPiece, 0, 0)
				if err != nil || string(piece) != "MEDIA" {
					t.Fatalf("renewed piece: %q, %v", piece, err)
				}
			} else if !errors.Is(err, errStreamDestination) {
				t.Fatalf("an unlisted start followed its redirect: %v", err)
			}
			if opens != 2 || renewed != 1 || localHits != 0 || foreignAuth != 0 {
				t.Errorf("opener calls=%d, renewed origin hits=%d, local hits=%d, foreign credentials=%d", opens, renewed, localHits, foreignAuth)
			}
		})
	}
}

func TestPluginRelayUsesLastSourceAnswerWhileTheDatabaseIsAway(t *testing.T) {
	for _, row := range []struct {
		name, source string
		want         int
	}{
		{"database away", "", http.StatusOK},
		{"disabled", `{"id":"plugin-source","kind":"plugin:example.channels/channels","disabled":true}`, http.StatusBadGateway},
		{"reassigned", `{"id":"plugin-source","kind":"plugin:another.channels/channels"}`, http.StatusBadGateway},
	} {
		t.Run(row.name, func(t *testing.T) {
			s, c, input := pluginFollowupSource(t, nil, func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/live.m3u8" {
					return followupResponse(req, followupList), nil
				}
				return followupResponse(req, "MEDIA"), nil
			})
			ss := &session{info: SessionInfo{Channel: c}, ctx: t.Context(), archiveInput: true}
			if err := s.grantInputForContext(t.Context(), ss, input, http.Header{}, false, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.revokeInput(ss) })
			root, err := s.relayInput(ss)
			if err != nil {
				t.Fatal(err)
			}
			status, _, body := relayGet(t, root, nil)
			refs := playlistURIs(body)
			if status != http.StatusOK || len(refs) != 1 {
				t.Fatalf("initial manifest: HTTP %d, %d pieces", status, len(refs))
			}
			if row.source == "" {
				if err := s.o.DB.Close(); err != nil {
					t.Fatal(err)
				}
			} else if _, err := s.o.DB.ExecContext(t.Context(), "UPDATE livetv_sources SET data=? WHERE id=?", row.source, c.SourceID); err != nil {
				t.Fatal(err)
			}
			if status, _, body = relayGet(t, refs[0], nil); status != row.want || status == http.StatusOK && body != "MEDIA" {
				t.Fatalf("piece after source change: HTTP %d (%q), want HTTP %d", status, body, row.want)
			}
			if row.source != "" {
				if err := s.o.DB.Close(); err != nil {
					t.Fatal(err)
				}
				if status, _, _ := relayGet(t, refs[0], nil); status != http.StatusBadGateway {
					t.Fatalf("database failure restored a source that had been withdrawn: HTTP %d", status)
				}
			}
		})
	}
}

func TestPluginRelayRejectsTextAfterRedirectWithoutShowingIt(t *testing.T) {
	const page = "Gateway response that must stay with the provider"
	const pageURL = "https://other.example/refused?token=page-secret"
	const rootPageURL = "https://other.example/refused.gz?token=page-secret"
	var packed bytes.Buffer
	zip := gzip.NewWriter(&packed)
	_, _ = io.WriteString(zip, page)
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	buf := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, c, input := pluginFollowupSource(t, log, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/live.m3u8":
			return followupResponse(req, followupList), nil
		case "/refused":
			res := followupResponse(req, page)
			res.Header.Set("Content-Type", "text/plain")
			return res, nil
		case "/refused.gz":
			return followupResponse(req, packed.String()), nil
		case "/redirect":
			return &http.Response{Request: req, StatusCode: http.StatusFound, Header: http.Header{"Location": {rootPageURL}}, Body: http.NoBody}, nil
		default:
			return &http.Response{Request: req, StatusCode: http.StatusFound, Header: http.Header{"Location": {pageURL}}, Body: http.NoBody}, nil
		}
	})
	ctx := t.Context()
	ss := &session{info: SessionInfo{Channel: c}, ctx: ctx, archiveInput: true}
	if err := s.grantInputForContext(ctx, ss, input, http.Header{}, false, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.revokeInput(ss) })
	root, err := s.relayInput(ss)
	if err != nil {
		t.Fatal(err)
	}
	status, _, body := relayGet(t, root, nil)
	refs := playlistURIs(body)
	if status != http.StatusOK || len(refs) != 1 {
		t.Fatalf("initial manifest: HTTP %d, %d pieces", status, len(refs))
	}
	status, _, relayError := relayGet(t, refs[0], nil)
	if status != http.StatusBadGateway || strings.Contains(relayError, page) {
		t.Errorf("relay returned text as media: HTTP %d", status)
	}
	policy, err := s.streamPolicy(ctx, c, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.bindStart(ctx, input.URL); err != nil {
		t.Fatal(err)
	}
	o := &providerOrigin{s: s, policy: policy, source: input.URL, mediaURL: input.URL}
	if _, err := o.get(ctx, followupPiece, 0, 0); err == nil || strings.Contains(err.Error(), page) || strings.Contains(err.Error(), "page-secret") {
		t.Error("passthrough should refuse the page with a generic error")
	}

	input.URL = "https://panel.example/redirect?token=root-secret"
	live := &session{info: SessionInfo{ID: "live", Channel: c}, ctx: ctx, inputURL: input.URL, inputSource: input}
	if err := s.grantInputForContext(ctx, live, input, http.Header{}, false, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.revokeInput(live) })
	if _, _, err := s.sniffInput(ctx, live, 7); err == nil {
		t.Error("tap accepted a plain text root")
	} else {
		log.Warn("opening failed", Diagnose("source_start", err).LogAttrs()...)
		for _, secret := range []string{page, "root-secret", "page-secret"} {
			if strings.Contains(err.Error(), secret) || strings.Contains(buf.String(), secret) || strings.Contains(relayError, secret) {
				t.Error("a provider body or token reached a playback error or the log")
			}
		}
	}
}

func TestPluginPassthroughRefreshesTheRedirectedPlaylist(t *testing.T) {
	for _, once := range []bool{false, true} {
		t.Run(fmt.Sprintf("start_once=%t", once), func(t *testing.T) {
			starts := 0
			log := slog.New(slog.DiscardHandler)
			s, c, input := pluginFollowupSource(t, log, func(req *http.Request) (*http.Response, error) {
				if req.URL.Hostname() != "panel.example" {
					return followupResponse(req, followupList), nil
				}
				starts++
				if once && starts > 1 {
					return &http.Response{Request: req, Header: make(http.Header), StatusCode: http.StatusGone, Body: http.NoBody}, nil
				}
				edge := fmt.Sprintf("https://edge-%d.example/playlist.m3u8", starts)
				return &http.Response{Request: req, StatusCode: http.StatusFound, Body: http.NoBody, Header: http.Header{"Location": {edge}}}, nil
			})
			p := passthroughProducer{s: s, c: c, log: log, caps: core.ClientCaps{}, tl: newOwnedTimeline("test", log, nil, 0, nil)}
			if err := p.openAttempt(t.Context(), input, input.URL, http.Header{}, false, false, nil); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				_, base, err := p.ingest.origin.media(t.Context())
				if err != nil || base.Hostname() != "edge-1.example" {
					t.Fatalf("did not refresh the selected playlist: %v", err)
				}
			}
			if starts != 1 {
				t.Fatalf("opened the one-time redirector %d times", starts)
			}
		})
	}
}

func TestPluginTapSharesOneSourceAcrossChannels(t *testing.T) {
	a := &inputGrant{source: "source", histChannel: "first", policy: streamURLPolicy{pluginID: "plugin", sourceID: "owner", ownerApproved: true}}
	b := &inputGrant{source: "source", histChannel: "second", policy: a.policy}
	if a.rootTapKey(followupStart, nil, nil) != b.rootTapKey(followupStart, nil, nil) {
		t.Fatal("two channels of one source opened separate taps")
	}
	b.policy.sourceID = "another-owner"
	if a.rootTapKey(followupStart, nil, nil) == b.rootTapKey(followupStart, nil, nil) {
		t.Fatal("unrelated sources shared a plugin tap")
	}
}

func TestPluginPiecesUseLastSourceAnswerDuringASilentRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := lifecycleTransport(func(req *http.Request) (*http.Response, error) {
			return followupResponse(req, "MEDIA"), nil
		})
		client := &http.Client{Transport: transport}
		s := &Service{o: Options{HTTPClient: client}, pluginStreamClient: client}
		silent, checks := false, 0
		policy := streamURLPolicy{
			pluginID: "example.channels", sourceCDN: true,
			source: runningPlaybackSource(func(ctx context.Context) (Source, error) {
				checks++
				if silent {
					<-ctx.Done()
					return Source{}, ctx.Err()
				}
				return Source{Kind: "plugin:example.channels/channels", PlaybackCDNDomains: []string{"panel.example"}}, nil
			}),
			authorize: func(ctx context.Context, _ string, target, start *url.URL, allowed func(string) bool) (context.Context, bool, bool, error) {
				own := allowed != nil && allowed(target.Hostname())
				if !own && (start == nil || allowed == nil || !allowed(start.Hostname())) {
					return ctx, false, false, errStreamDestination
				}
				return ctx, true, own, nil
			},
		}
		if err := policy.bindStart(t.Context(), followupStart); err != nil {
			t.Fatal(err)
		}
		silent = true
		o := &providerOrigin{s: s, policy: policy, source: followupStart}
		began := time.Now()
		for i := range 10 {
			if data, err := o.get(t.Context(), followupPiece, 0, 0); err != nil || string(data) != "MEDIA" {
				t.Fatalf("piece %d after %v: %v", i+1, time.Since(began), err)
			}
		}
		if elapsed := time.Since(began); elapsed > 2*time.Second || checks != 2 {
			t.Fatalf("ten pieces waited %v for %d source reads, including the start", elapsed, checks)
		}
	})
}

func TestPluginMediaKeepsSubtitlesKeysAndPackedPieces(t *testing.T) {
	p := streamURLPolicy{pluginID: "example.channels"}
	for _, row := range []struct {
		name, body, contentType string
		chunked                 bool
	}{
		{"WebVTT with a BOM", "\xef\xbb\xbfWEBVTT\n\n00:00.000 --> 00:01.000\nCaption\n", "text/vtt", false},
		{"printable AES key", "0123456789abcdef", "text/html", false},
		{"chunked printable AES key", "0123456789abcdef", "text/plain", true},
		{"ID3 timed metadata", "ID3\x04\x00\x00\x00\x00\x00\x08TXXX\x00\x00\x00\x00", "application/id3", false},
		{"ADTS packed audio", "\xff\xf1\x50\x80\x02\x9f\xfc\x00\x11\x22\x33\x44\x55\x66\x77\x88\x99", "audio/aac", true},
		{"TTML subtitles", `<tt xmlns="http://www.w3.org/ns/ttml"><body><p>Caption</p></body></tt>`, "application/ttml+xml", true},
		{"DASH playlist", `<?xml version="1.0"?><MPD><Period/></MPD>`, "application/dash+xml", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			res := followupResponse(nil, row.body)
			res.Header.Set("Content-Type", row.contentType)
			if row.chunked {
				res.ContentLength = -1
				res.TransferEncoding = []string{"chunked"}
			}
			defer func() { res.Body.Close() }()
			if err := p.checkMedia(res); err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(res.Body)
			if err != nil || string(data) != row.body {
				t.Fatalf("media changed after checking: % x, %v", data, err)
			}
		})
	}
	res := followupResponse(nil, `<?xml version="1.0"?><settings><name>Provider</name></settings>`)
	defer func() { res.Body.Close() }()
	if err := p.checkMedia(res); err == nil {
		t.Fatal("an XML settings page was accepted as media")
	}
}
