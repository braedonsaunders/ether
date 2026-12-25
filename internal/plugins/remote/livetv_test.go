package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins"
)

type liveTVRecordingHost struct {
	*fakeHost
	gotSourceID string
	gotOpts     plugins.LiveTVChannelsOptions
}

func (h *liveTVRecordingHost) LiveTVSources(_ context.Context, pluginID string) ([]plugins.GrantedLiveTVSource, error) {
	if pluginID != "p-live" {
		return nil, ErrPermissionDenied
	}
	return []plugins.GrantedLiveTVSource{{ID: "src-1", Name: "Infinity", Kind: "xtream", ChannelCount: 5}}, nil
}

func (h *liveTVRecordingHost) LiveTVChannels(_ context.Context, pluginID, sourceID string, opts plugins.LiveTVChannelsOptions) (plugins.LiveTVChannelsPage, error) {
	if pluginID != "p-live" || sourceID != "src-1" {
		return plugins.LiveTVChannelsPage{}, ErrPermissionDenied
	}
	h.gotSourceID = sourceID
	h.gotOpts = opts
	return plugins.LiveTVChannelsPage{
		Channels: []plugins.GrantedLiveTVChannel{{
			ID:        "c1",
			SourceID:  sourceID,
			Name:      "Game 1",
			Enabled:   true,
			StreamRef: "livetv-ref://src-1/ch:101",
		}},
		NextCursor: "c1",
		Truncated:  true,
	}, nil
}

func TestHostHandlerLiveTVEndpoints(t *testing.T) {
	fh := &liveTVRecordingHost{fakeHost: newFakeHost()}
	auth := CredentialResolverFunc(func(_ context.Context, cred string) (string, error) {
		if cred == "tok-live" {
			return "p-live", nil
		}
		return "", ErrUnauthorized
	})
	handler := NewHostHandler(HostOptions{Host: fh, Auth: auth})

	req := httptest.NewRequest(http.MethodGet, "/ether/plugin-host/livetv/sources", nil)
	req.Header.Set("X-Ether-Plugin-Credential", "tok-live")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET sources: status %d body %s", rec.Code, rec.Body.String())
	}
	var srcResp struct {
		Sources []plugins.GrantedLiveTVSource `json:"sources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &srcResp); err != nil || len(srcResp.Sources) != 1 || srcResp.Sources[0].ID != "src-1" {
		t.Fatalf("unexpected sources response: %s (%v)", rec.Body.String(), err)
	}

	body := []byte(`{"sourceId":"src-1","groups":["Sports"],"limit":25,"cursor":"c0"}`)
	req = httptest.NewRequest(http.MethodPost, "/ether/plugin-host/livetv/channels", bytes.NewReader(body))
	req.Header.Set("X-Ether-Plugin-Credential", "tok-live")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST channels: status %d body %s", rec.Code, rec.Body.String())
	}
	if fh.gotSourceID != "src-1" || fh.gotOpts.Limit != 25 || fh.gotOpts.Cursor != "c0" || len(fh.gotOpts.Groups) != 1 || fh.gotOpts.Groups[0] != "Sports" {
		t.Fatalf("unexpected forwarded args: sourceId=%q opts=%+v", fh.gotSourceID, fh.gotOpts)
	}
	var page plugins.LiveTVChannelsPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Channels) != 1 || page.Channels[0].StreamRef != "livetv-ref://src-1/ch:101" || !page.Truncated || page.NextCursor != "c1" {
		t.Fatalf("unexpected channels response: %s (%v)", rec.Body.String(), err)
	}
}
