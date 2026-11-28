package vela

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type grantQuota struct{ frontend.ViewerPolicy }

func (grantQuota) OfflineDownloadReceipt(context.Context, *frontend.Viewer, string) (frontend.OfflineDownloadBinding, error) {
	return frontend.OfflineDownloadBinding{}, nil
}

func (grantQuota) AdmitOfflineDownload(context.Context, *frontend.Viewer, frontend.RatingKey, string, frontend.OfflineDownloadBinding, string, int64) (frontend.DownloadLimitDecision, error) {
	return frontend.DownloadLimitDecision{Allowed: true}, nil
}

func (grantQuota) RemainingDailyDownloads(context.Context, *frontend.Viewer) (int, int, bool) {
	return 0, 0, false
}

type grantOpener struct {
	declared *frontend.OriginalPlaybackCapabilities
	media    frontend.MediaInfo
}

func (o *grantOpener) ReleaseBlocked(context.Context, string) (bool, error) { return false, nil }

const grantSubtitle = "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nExample\n"

type grantSubtitleCatalog struct {
	frontend.SubtitleCatalog
	t *testing.T
}

func (f grantSubtitleCatalog) CachedDownloadSidecars(_ context.Context, title *frontend.Title, viewer *frontend.Viewer, source *frontend.OfflineDownloadSource) []frontend.StreamInfo {
	f.t.Helper()
	if title.Key != core.EpisodeKey(1, 1, 2) || viewer.ID != 1 || source.Release != "selected-release" {
		f.t.Fatal("subtitle lookup was not scoped to the download's title, viewer and source")
	}
	return []frontend.StreamInfo{
		{Index: 4, Type: "subtitle", Codec: "srt", Language: "fra", External: true, ExternalURL: "ether-subtitle:local"},
		{Index: 5, Type: "subtitle", Codec: "srt", External: true, ExternalURL: "https://invalid.example/unavailable"},
	}
}

func (f grantSubtitleCatalog) OpenFormatFrom(id, format, source string) (io.ReadCloser, string, error) {
	f.t.Helper()
	if id != "ether-subtitle:local" || format != "vtt" || source != "selected-release" {
		f.t.Fatal("request opened a subtitle outside the granted representation")
	}
	return io.NopCloser(strings.NewReader(grantSubtitle)), "vtt", nil
}

func (o *grantOpener) OpenOfflineDownload(_ context.Context, _ *frontend.Viewer, _ *frontend.Title, _ frontend.ClientCaps, _ string, declared *frontend.OriginalPlaybackCapabilities) (*frontend.OfflineDownloadSource, error) {
	o.declared = declared
	return &frontend.OfflineDownloadSource{
		ReaderAt: strings.NewReader("video"), Release: "selected-release", Name: "episode.mkv",
		Size: 5, ETag: `"selected-file"`, Media: o.media,
	}, nil
}

func TestDownloadGrantClientDeclaration(t *testing.T) {
	item := core.EpisodeKey(1, 1, 2)
	declaration := func(audio string) client {
		return client{
			Device:          device{ID: "download-device"},
			SubtitleFormats: []string{"ass"},
			OriginalPlayback: &frontend.OriginalPlaybackCapabilities{
				Version: 1, Range: true, DemuxContainers: []string{"mkv"},
				VideoDecoders: []string{"h264"}, AudioDecoders: []string{audio},
			},
		}
	}
	for _, tc := range []struct {
		name, requestAudio, negotiatedAudio, wantAudio string
	}{
		{name: "request declaration on cold cache", requestAudio: "eac3", wantAudio: "eac3"},
		{name: "cached declaration for existing client", negotiatedAudio: "ac3", wantAudio: "ac3"},
		{name: "request takes precedence", requestAudio: "eac3", negotiatedAudio: "ac3", wantAudio: "eac3"},
		{name: "no declaration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opener := &grantOpener{media: frontend.MediaInfo{Container: "mkv", Duration: time.Minute, Streams: []frontend.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true},
				{Index: 2, Type: "subtitle", Codec: "ass", Language: "eng", Forced: true},
				{Index: 3, Type: "subtitle", Codec: "pgs"},
			}}}
			now := time.Unix(1_700_000_000, 0)
			i := &instance{mux: http.NewServeMux(), host: frontend.Host{
				Identity: identityFake{}, ViewerPolicy: grantQuota{}, OfflineDownloads: opener,
				Capabilities: frontendtest.Capabilities{},
				Now:          func() time.Time { return now },
				Subtitles:    grantSubtitleCatalog{t: t},
				SkipMarkers: skipMarkersFake{key: item, ranges: []frontend.MarkerRange{
					{Type: "intro", StartMS: 1000, EndMS: 3000},
					{Type: "credits", StartMS: 58000, EndMS: 60000, Final: true},
				}},
				HostConfig: func() frontend.HostConfig {
					var cfg frontend.HostConfig
					cfg.Downloads.Enabled, cfg.Downloads.AllowFriends = true, true
					return cfg
				},
				Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
					return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Type: core.TypeEpisode}}, nil
				}},
			}}
			t.Cleanup(i.downloads.close)
			i.routes()
			body := object{"idempotencyKey": "episode-download"}
			if tc.requestAudio != "" {
				body["client"] = declaration(tc.requestAudio)
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			id := ids.RatingKeyGUID(item)
			r := httptest.NewRequest("POST", "/vela/v0/titles/"+id+"/download", bytes.NewReader(raw))
			r.Header.Set("Authorization", "Bearer access")
			r.Header.Set("X-Vela-Device-Id", "download-device")
			if tc.negotiatedAudio != "" {
				i.rememberNegotiatedClient(r, declaration(tc.negotiatedAudio))
			}
			w := httptest.NewRecorder()
			i.Handler().ServeHTTP(w, r)
			if tc.wantAudio == "" {
				var refusal struct {
					Error struct{ Code, Message string }
				}
				if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
					t.Fatal(err)
				}
				if w.Code != http.StatusConflict || refusal.Error.Code != "capabilities_unknown" ||
					!strings.HasSuffix(refusal.Error.Message, ".") || opener.declared != nil {
					t.Fatalf("wanted capabilities_unknown before opening a source, got %d %s", w.Code, w.Body)
				}
				return
			}
			if w.Code != http.StatusOK || !opener.declared.Valid() || !reflect.DeepEqual(opener.declared.AudioDecoders, []string{tc.wantAudio}) {
				t.Fatalf("wanted grant with %s declaration, got %d %s", tc.wantAudio, w.Code, w.Body)
			}
			var grant downloadGrant
			if err := json.Unmarshal(w.Body.Bytes(), &grant); err != nil {
				t.Fatal(err)
			}
			// These are source indices and delivery facts from the opened file.
			wantAudio := []object{{"id": "1", "streamIndex": float64(1), "kind": "audio", "codec": "eac3", "language": "eng", "name": "", "channels": float64(6), "default": true, "forced": false}}
			wantSubs := []object{{"id": "2", "streamIndex": float64(2), "kind": "subtitle", "codec": "ass", "language": "eng", "name": "", "default": false, "forced": true, "delivery": map[string]any{"kind": "embedded"}}}
			subtitleURL := grant.URL + "/subtitles/4.vtt"
			wantSubs = append(wantSubs, object{
				"id": "4", "streamIndex": float64(4), "kind": "subtitle", "codec": "webvtt", "language": "fra",
				"name": "", "default": false, "forced": false, "url": subtitleURL,
				"delivery": map[string]any{"kind": "external", "format": "webvtt", "url": subtitleURL},
			})
			wantMarkers := []object{
				{"kind": "intro", "startSeconds": float64(1), "endSeconds": float64(3)},
				{"kind": "credits", "startSeconds": float64(58), "endSeconds": float64(60), "final": true},
			}
			if !reflect.DeepEqual(grant.AudioTracks, wantAudio) || !reflect.DeepEqual(grant.SubtitleTracks, wantSubs) ||
				grant.Container != "mkv" || grant.Chapters == nil || grant.OriginalVideo["codec"] != "h264" ||
				grant.SourceID != "\"selected-file\"" || !reflect.DeepEqual(grant.Markers, wantMarkers) {
				t.Fatalf("unexpected original file metadata: %s", w.Body)
			}
			request := func(method, url string, status int) *httptest.ResponseRecorder {
				t.Helper()
				w := httptest.NewRecorder()
				i.Handler().ServeHTTP(w, httptest.NewRequest(method, url, nil))
				if w.Code != status {
					t.Fatalf("%s %s returned %d, want %d", method, url, w.Code, status)
				}
				return w
			}
			if got := request("GET", subtitleURL, http.StatusOK); got.Body.String() != grantSubtitle ||
				got.Header().Get("Content-Type") != "text/vtt; charset=utf-8" {
				t.Fatalf("unexpected sidecar response: %s", got.Body)
			}
			if got := request("HEAD", subtitleURL, http.StatusOK); got.Body.Len() != 0 || got.Header().Get("Content-Length") == "" {
				t.Fatal("HEAD must return sidecar headers without a body")
			}
			request("GET", grant.URL+"/subtitles/5.vtt", http.StatusNotFound)
			request("GET", "/vela/v0/download/unknown/subtitles/4.vtt", http.StatusNotFound)
			now = grant.ExpiresAt
			request("GET", subtitleURL, http.StatusNotFound)
			request("GET", grant.URL, http.StatusNotFound)
		})
	}
}

// receiptQuota keeps one viewer's receipts like the safety store: a new
// receipt is dated, a replay must match, and a rebind must name the current
// ETag of an unpinned receipt.
type receiptQuota struct {
	grantQuota
	receipts map[string]frontend.OfflineDownloadBinding
	expected []string
}

func (q *receiptQuota) OfflineDownloadReceipt(_ context.Context, _ *frontend.Viewer, receipt string) (frontend.OfflineDownloadBinding, error) {
	return q.receipts[receipt], nil
}

func (q *receiptQuota) AdmitOfflineDownload(_ context.Context, _ *frontend.Viewer, _ frontend.RatingKey, receipt string, b frontend.OfflineDownloadBinding, expected string, _ int64) (frontend.DownloadLimitDecision, error) {
	q.expected = append(q.expected, expected)
	old := q.receipts[receipt]
	switch {
	case old.ETag == "":
		b.Day = "2026-11-28"
	case old == b:
	case expected == "" || expected != old.ETag || old.VersionID != "" || old.Day == "":
		return frontend.DownloadLimitDecision{}, frontend.ErrSourceChanged
	}
	q.receipts[receipt] = b
	return frontend.DownloadLimitDecision{Allowed: true}, nil
}

// listedHandles derives one handle per release (and per configured slot,
// such as frontend.KindAutoVersionID) and resolves those it offers. A
// release in uuids gets that UUID as its handle, matched in any case and
// with or without hyphens like the real handles; resolveErr fails every
// resolution.
type listedHandles struct {
	frontend.VersionHandles
	offers     []string
	uuids      map[string]string
	resolveErr error
}

func (h listedHandles) ListedHandle(_ frontend.VersionScope, _ frontend.RatingKey, release string) string {
	if id, ok := h.uuids[release]; ok {
		return id
	}
	return "listed-" + release
}

func (listedHandles) ResolveListed(context.Context, frontend.VersionScope, frontend.RatingKey, string) (frontend.VersionTarget, error) {
	return frontend.VersionTarget{}, frontend.ErrNotFound
}

func (h listedHandles) ResolveOfflineVersion(_ context.Context, _ frontend.VersionScope, item frontend.RatingKey, handle string) (frontend.VersionTarget, error) {
	if h.resolveErr != nil {
		return frontend.VersionTarget{}, h.resolveErr
	}
	for _, release := range h.offers {
		if id, ok := h.uuids[release]; ok && strings.ReplaceAll(strings.ToLower(handle), "-", "") == strings.ReplaceAll(id, "-", "") {
			return frontend.VersionTarget{Item: item, Release: release}, nil
		}
		if handle == "listed-"+release {
			return frontend.VersionTarget{Item: item, Release: release}, nil
		}
	}
	return frontend.VersionTarget{}, frontend.ErrNotFound
}

// retryOpener serves each release's file and records which release every
// open asked for. Auto ("" or the Auto slot) opens auto.
type retryOpener struct {
	auto     string
	openErr  error
	blocked  map[string]bool
	blockErr error
	opens    []string
}

func (o *retryOpener) OpenOfflineDownload(_ context.Context, _ *frontend.Viewer, _ *frontend.Title, _ frontend.ClientCaps, release string, _ *frontend.OriginalPlaybackCapabilities) (*frontend.OfflineDownloadSource, error) {
	o.opens = append(o.opens, release)
	if o.openErr != nil {
		return nil, o.openErr
	}
	if frontend.IsAutoVersionSelector(release) {
		release = o.auto
	}
	return &frontend.OfflineDownloadSource{ReaderAt: strings.NewReader("video"), Release: release, Name: "movie.mkv", Size: 5, ETag: `"` + release + `"`}, nil
}

func (o *retryOpener) ReleaseBlocked(_ context.Context, release string) (bool, error) {
	return o.blocked[release], o.blockErr
}

func TestDownloadGrantRetryRebindsUnpinnedBlockedRelease(t *testing.T) {
	item := core.MovieKey(7)
	dated := func(release, version string) frontend.OfflineDownloadBinding {
		return frontend.OfflineDownloadBinding{Release: release, VersionID: version, ETag: `"` + release + `"`, Day: "2026-11-27"}
	}
	// autoHandle is the Auto slot's row in the version menu, the
	// selectedVersionId Vela sends when the viewer did not pick a version.
	autoHandle := "listed-" + frontend.KindAutoVersionID
	const autoUUID, r1UUID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", "1b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"
	slots := []string{frontend.KindAutoVersionID, "r1", "r2"}
	type step struct {
		version   string
		resend    bool   // send the versionId of the previous grant
		auto      string // Auto resolves to this release from this step on
		block     string // the release is blocklisted from this step on
		status    int
		code      string
		etag      string
		versionID string
		opens     []string
		expected  string
	}
	for _, tc := range []struct {
		name     string
		receipt  frontend.OfflineDownloadBinding
		offers   []string
		handles  listedHandles
		opener   retryOpener
		steps    []step
		receipts frontend.OfflineDownloadBinding
	}{
		{
			name:     "listed auto stores an empty version",
			opener:   retryOpener{auto: "r1"},
			steps:    []step{{status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{""}}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`, Day: "2026-11-28"},
		},
		{
			name:     "omitted version answers with the auto slot",
			offers:   slots,
			opener:   retryOpener{auto: "r1"},
			steps:    []step{{status: http.StatusOK, etag: `"r1"`, versionID: autoHandle, opens: []string{""}}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`, Day: "2026-11-28"},
		},
		{
			name:   "auto slot handle is not a pin and survives a rebind",
			offers: slots,
			opener: retryOpener{auto: "r1", blocked: map[string]bool{}},
			steps: []step{
				{version: autoHandle, status: http.StatusOK, etag: `"r1"`, versionID: autoHandle, opens: []string{frontend.KindAutoVersionID}},
				{resend: true, auto: "r2", block: "r1", status: http.StatusOK, etag: `"r2"`, versionID: autoHandle, opens: []string{""}, expected: `"r1"`},
				{resend: true, status: http.StatusOK, etag: `"r2"`, versionID: autoHandle, opens: []string{"r2"}},
				{version: "listed-r2", status: http.StatusOK, etag: `"r2"`, versionID: autoHandle, opens: []string{"r2"}},
				{version: "listed-r1", status: http.StatusConflict, code: "version_changed"},
			},
			receipts: frontend.OfflineDownloadBinding{Release: "r2", ETag: `"r2"`, Day: "2026-11-28"},
		},
		{
			name:    "auto slot handle in another case or without hyphens",
			handles: listedHandles{offers: slots, uuids: map[string]string{frontend.KindAutoVersionID: autoUUID, "r1": r1UUID}},
			opener:  retryOpener{auto: "r1"},
			steps: []step{
				{version: strings.ToUpper(autoUUID), status: http.StatusOK, etag: `"r1"`, versionID: autoUUID, opens: []string{frontend.KindAutoVersionID}},
				{version: strings.ToUpper(autoUUID), status: http.StatusOK, etag: `"r1"`, versionID: autoUUID, opens: []string{"r1"}},
				{version: strings.ReplaceAll(autoUUID, "-", ""), status: http.StatusOK, etag: `"r1"`, versionID: autoUUID, opens: []string{"r1"}},
				{version: strings.ToUpper(strings.ReplaceAll(r1UUID, "-", "")), status: http.StatusOK, etag: `"r1"`, versionID: autoUUID, opens: []string{"r1"}},
			},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`, Day: "2026-11-28"},
		},
		{
			name:     "title without an auto slot answers with the listed release",
			offers:   []string{"r1", "r2"},
			opener:   retryOpener{auto: "r1"},
			steps:    []step{{status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{""}}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`, Day: "2026-11-28"},
		},
		{
			name:    "auto slot lookup error fails a new grant before opening",
			handles: listedHandles{offers: slots, resolveErr: errors.New("database is locked")},
			opener:  retryOpener{auto: "r1"},
			steps:   []step{{status: http.StatusServiceUnavailable}},
		},
		{
			name:     "auto slot lookup error fails a replay before opening",
			receipt:  dated("r1", ""),
			handles:  listedHandles{offers: slots, resolveErr: errors.New("database is locked")},
			opener:   retryOpener{auto: "r1"},
			steps:    []step{{status: http.StatusServiceUnavailable}},
			receipts: dated("r1", ""),
		},
		{
			name:     "concrete handle stays a pin",
			offers:   slots,
			opener:   retryOpener{auto: "r2"},
			steps:    []step{{version: "listed-r1", status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{"r1"}}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", VersionID: "listed-r1", ETag: `"r1"`, Day: "2026-11-28"},
		},
		{
			name:     "pinned retry omits its version",
			receipt:  dated("r1", "pinned"),
			opener:   retryOpener{auto: "r2"},
			steps:    []step{{status: http.StatusOK, etag: `"r1"`, versionID: "pinned", opens: []string{"r1"}}},
			receipts: dated("r1", "pinned"),
		},
		{
			name:    "healthy unpinned replay keeps release and etag",
			receipt: dated("r1", ""),
			opener:  retryOpener{auto: "r2"},
			steps: []step{
				{status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{"r1"}},
				{version: "listed-r1", status: http.StatusOK, etag: `"r1"`, versionID: "listed-r1", opens: []string{"r1"}},
				{version: autoHandle, status: http.StatusOK, etag: `"r1"`, versionID: autoHandle, opens: []string{"r1"}},
				{version: "listed-r2", status: http.StatusConflict, code: "version_changed"},
			},
			receipts: dated("r1", ""),
		},
		{
			name:    "unpinned blocked rebinds and then stays",
			receipt: dated("r1", ""),
			opener:  retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps: []step{
				{version: "listed-r1", status: http.StatusOK, etag: `"r2"`, versionID: "listed-r2", opens: []string{""}, expected: `"r1"`},
				{status: http.StatusOK, etag: `"r2"`, versionID: "listed-r2", opens: []string{"r2"}},
			},
			receipts: dated("r2", ""),
		},
		{
			name:     "two blocked releases",
			receipt:  dated("r1", ""),
			opener:   retryOpener{auto: "r2", blocked: map[string]bool{"r1": true, "r2": true}},
			steps:    []step{{status: http.StatusConflict, code: "version_unavailable", opens: []string{""}}},
			receipts: dated("r1", ""),
		},
		{
			name:     "replacement is the blocked release",
			receipt:  dated("r1", ""),
			opener:   retryOpener{auto: "r1", blocked: map[string]bool{"r1": true}},
			steps:    []step{{status: http.StatusConflict, code: "version_unavailable", opens: []string{""}}},
			receipts: dated("r1", ""),
		},
		{
			name:     "pinned blocked with alternates",
			receipt:  dated("r1", "pinned"),
			opener:   retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps:    []step{{status: http.StatusConflict, code: "version_unavailable"}},
			receipts: dated("r1", "pinned"),
		},
		{
			name:   "initial concrete pin is blocked",
			offers: slots,
			opener: retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps:  []step{{version: "listed-r1", status: http.StatusConflict, code: "version_unavailable"}},
		},
		{
			name:     "undated receipt keeps exact replay",
			receipt:  frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`},
			opener:   retryOpener{auto: "r2", blocked: map[string]bool{"r1": true}},
			steps:    []step{{status: http.StatusConflict, code: "version_unavailable"}},
			receipts: frontend.OfflineDownloadBinding{Release: "r1", ETag: `"r1"`},
		},
		{
			name:     "transient open error does not switch",
			receipt:  dated("r1", ""),
			opener:   retryOpener{auto: "r2", openErr: errors.New("upstream timeout")},
			steps:    []step{{status: http.StatusServiceUnavailable, opens: []string{"r1"}}},
			receipts: dated("r1", ""),
		},
		{
			name:     "blocklist lookup error",
			receipt:  dated("r1", ""),
			opener:   retryOpener{auto: "r2", blockErr: errors.New("database is locked")},
			steps:    []step{{status: http.StatusServiceUnavailable}},
			receipts: dated("r1", ""),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quota := &receiptQuota{receipts: map[string]frontend.OfflineDownloadBinding{}}
			const idempotency = "movie-download"
			receipt := hashJSON([]string{item.String(), idempotency})
			if tc.receipt.ETag != "" {
				quota.receipts[receipt] = tc.receipt
			}
			opener := &tc.opener
			handles := tc.handles
			if handles.offers == nil {
				handles.offers = tc.offers
			}
			now := time.Unix(1_700_000_000, 0)
			i := &instance{mux: http.NewServeMux(), host: frontend.Host{
				Identity: identityFake{}, ViewerPolicy: quota, OfflineDownloads: opener,
				Capabilities: frontendtest.Capabilities{}, VersionHandles: handles,
				Now: func() time.Time { return now },
				HostConfig: func() frontend.HostConfig {
					var cfg frontend.HostConfig
					cfg.Downloads.Enabled, cfg.Downloads.AllowFriends = true, true
					return cfg
				},
				Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
					return frontend.ItemDetail{Title: frontend.Title{Key: req.Key, Type: core.TypeMovie}}, nil
				}},
			}}
			t.Cleanup(i.downloads.close)
			i.routes()
			previous := ""
			for n, st := range tc.steps {
				opener.opens, quota.expected = nil, nil
				if st.auto != "" {
					opener.auto = st.auto
				}
				if st.block != "" {
					opener.blocked[st.block] = true
				}
				if st.resend {
					st.version = previous
				}
				body := object{"idempotencyKey": idempotency, "client": client{
					Device: device{ID: "download-device"},
					OriginalPlayback: &frontend.OriginalPlaybackCapabilities{
						Version: 1, Range: true, DemuxContainers: []string{"mkv"}, VideoDecoders: []string{"h264"}, AudioDecoders: []string{"aac"},
					},
				}}
				if st.version != "" {
					body["versionId"] = st.version
				}
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest("POST", "/vela/v0/titles/"+ids.RatingKeyGUID(item)+"/download", bytes.NewReader(raw))
				r.Header.Set("Authorization", "Bearer access")
				r.Header.Set("X-Vela-Device-Id", "download-device")
				w := httptest.NewRecorder()
				i.Handler().ServeHTTP(w, r)
				if w.Code != st.status || !reflect.DeepEqual(opener.opens, st.opens) {
					t.Fatalf("step %d: %d %s after opening %q; want %d after opening %q", n, w.Code, w.Body, opener.opens, st.status, st.opens)
				}
				if st.code != "" {
					var refusal struct{ Error struct{ Code string } }
					if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || refusal.Error.Code != st.code {
						t.Fatalf("step %d: refusal %s, want %s", n, w.Body, st.code)
					}
				}
				if st.status != http.StatusOK {
					if quota.expected != nil {
						t.Fatalf("step %d: refused grant was admitted with expected ETags %q", n, quota.expected)
					}
					continue
				}
				var grant downloadGrant
				if err := json.Unmarshal(w.Body.Bytes(), &grant); err != nil {
					t.Fatal(err)
				}
				if grant.ETag != st.etag || grant.SourceID != st.etag || grant.VersionID != st.versionID || grant.ByteLength != 5 || grant.URL == "" {
					t.Fatalf("step %d: grant %s, want etag %s and version %q", n, w.Body, st.etag, st.versionID)
				}
				previous = grant.VersionID
				if !reflect.DeepEqual(quota.expected, []string{st.expected}) {
					t.Fatalf("step %d: admitted with expected ETags %q, want %q", n, quota.expected, st.expected)
				}
			}
			if got := quota.receipts[receipt]; got != tc.receipts {
				t.Fatalf("receipt = %+v, want %+v", got, tc.receipts)
			}
		})
	}
}
