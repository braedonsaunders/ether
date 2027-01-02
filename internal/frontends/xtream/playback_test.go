package xtream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

func TestXtreamLiveTSRequestsMPEGTSContainer(t *testing.T) {
	host, _ := testHost(t)
	host.Capabilities = frontendtest.Capabilities{}
	lazy := &testLazy{t: t}
	host.LazyStreams = lazy
	h := mount(t, host)

	id, err := host.IDs.Compact(context.Background(), "xtream", "channel", "allowed")
	if err != nil {
		t.Fatal(err)
	}

	tsReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/xtream/live/%s/eg1_test/%d.ts", frontend.XtreamUsername("eg1_test"), id), nil)
	tsW := httptest.NewRecorder()
	h.ServeHTTP(tsW, tsReq)
	if tsW.Code != http.StatusTemporaryRedirect {
		t.Fatalf("live .ts status = %d, want 307", tsW.Code)
	}
	if !slices.Equal(lazy.got.Caps.HLSContainers, []string{"mpegts"}) {
		t.Fatalf("live .ts HLSContainers = %v, want [mpegts]", lazy.got.Caps.HLSContainers)
	}

	hlsReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/xtream/live/%s/eg1_test/%d.m3u8", frontend.XtreamUsername("eg1_test"), id), nil)
	hlsW := httptest.NewRecorder()
	h.ServeHTTP(hlsW, hlsReq)
	if hlsW.Code != http.StatusTemporaryRedirect {
		t.Fatalf("live .m3u8 status = %d, want 307", hlsW.Code)
	}
	if slices.Equal(lazy.got.Caps.HLSContainers, []string{"mpegts"}) {
		t.Fatalf("live .m3u8 unexpectedly forced mpegts-only HLSContainers: %v", lazy.got.Caps.HLSContainers)
	}
}

type savedSlot struct {
	frontend.LiveTV
	hidden, denied bool
}

func (s *savedSlot) Channels(ctx context.Context, u *frontend.User) ([]frontend.LiveChannel, error) {
	if s.hidden {
		return nil, nil
	}
	return s.LiveTV.Channels(ctx, u)
}
func (s *savedSlot) AllowedChannel(ctx context.Context, u *frontend.User, id string) (frontend.LiveTVChannel, error) {
	if !frontend.LiveTuneLookup(ctx) || s.denied || id != "allowed" {
		return frontend.LiveTVChannel{}, frontend.ErrNotFound
	}
	return frontend.LiveTVChannel{ID: id}, nil
}
func TestXtreamSavedSlot(t *testing.T) {
	host, _ := testHost(t)
	slot := &savedSlot{LiveTV: host.LiveTV}
	host.LiveTV = slot
	host.Capabilities = frontendtest.Capabilities{}
	host.LazyStreams = &testLazy{t: t}
	h := mount(t, host)
	id, err := host.IDs.Compact(t.Context(), "xtream", "channel", "allowed")
	if err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{"ts", "m3u8"} {
		link := fmt.Sprintf("/xtream/live/%s/eg1_test/%d.%s", frontend.XtreamUsername("eg1_test"), id, ext)
		for i, want := range []int{307, 307, 404} {
			slot.hidden, slot.denied = i > 0, i == 2
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, link, nil))
			if w.Code != want {
				t.Fatalf("%s step %d got %d", ext, i, w.Code)
			}
		}
	}
}
