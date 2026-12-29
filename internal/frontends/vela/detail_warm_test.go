package vela

import (
	"context"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/store"
)

type embeddedWarmSessions = frontendtest.Sessions

type detailWarmSessions struct {
	embeddedWarmSessions
	started chan frontend.PlanRequest
	release chan struct{}
}

func (s detailWarmSessions) WarmDetail(ctx context.Context, req frontend.PlanRequest) bool {
	s.started <- req
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return true
}

// Negotiation, detail and Play must share a declaration, while a blocked
// warmer cannot delay detail or create unbounded duplicate workers.
func TestVelaDetailWarmContract(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	broker := detailWarmSessions{started: make(chan frontend.PlanRequest, 8), release: make(chan struct{})}
	defer close(broker.release)
	built := make(chan frontend.CapabilityRequest, 8)
	i := &instance{ctx: ctx, host: frontend.Host{Sessions: broker, Capabilities: frontendtest.Capabilities{BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
		built <- req
		return frontend.CapabilityResult{Client: core.ClientCaps{ClientID: req.Device.ClientID}}, nil
	}}}}
	r := httptest.NewRequest("GET", "/vela/v0/titles/movie", nil)
	r.Header.Set("X-Vela-Device-Id", "tv")
	c := client{Device: device{ID: "tv", Platform: "tvOS"}, MSE: true, VideoCodecs: []string{"hevc", "h264"}, AudioCodecs: []string{"aac"}, Containers: []string{"mp4"}, SubtitleFormats: []string{"webvtt"}, MaxHeight: 2160}
	i.rememberNegotiatedClient(r, c)
	v := &frontend.Viewer{ID: 1}
	d := frontend.ItemDetail{Title: core.Title{Key: core.MovieKey(42)}}
	i.warmDetail(r, v, d)
	select {
	case req := <-broker.started:
		if !req.Intent.DeclaredCaps || req.Item != d.Title.Key || req.Protocol != "vela" {
			t.Fatalf("warm request lost declaration: %+v", req)
		}
	case <-time.After(time.Second):
		t.Fatal("detail did not schedule")
	}
	warmCaps := <-built
	if _, err := i.clientCapabilities(r, v, c); err != nil {
		t.Fatal(err)
	}
	if playCaps := <-built; !reflect.DeepEqual(warmCaps, playCaps) {
		t.Fatalf("detail and Play caps differ: %+v / %+v", warmCaps, playCaps)
	}
	i.warmDetail(r, v, d) // Same device still preparing: no extra goroutine.
	d.Title.Key = core.ShowKey(42)
	i.warmDetail(r, v, d)
	select {
	case <-broker.started:
		t.Fatal("duplicate detail or show scheduled extra work")
	default:
	}
	i.warmMu.Lock()
	defer i.warmMu.Unlock()
	if len(i.warmPending) != 1 {
		t.Fatalf("pending admission = %d", len(i.warmPending))
	}
}

type answeringWarmSessions struct {
	embeddedWarmSessions
	starts bool
	asked  chan struct{}
}

func (s answeringWarmSessions) WarmDetail(context.Context, frontend.PlanRequest) bool {
	defer func() { s.asked <- struct{}{} }()
	return s.starts
}

// A page whose file is being measured is worth reading again; one whose
// preparation was refused is not.
func TestVelaPageIsReadAgainWhileItsFileIsMeasured(t *testing.T) {
	title := core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "Movie", IDs: core.IDs{TMDB: 42}}
	for _, starts := range []bool{true, false} {
		broker := answeringWarmSessions{starts: starts, asked: make(chan struct{}, 4)}
		s := detailColdService(t, store.OpenTest(t), experience.ServiceDeps{
			Get:      func(context.Context, *core.User, core.RatingKey) (*core.Title, error) { return &title, nil },
			Children: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) { return nil, nil },
			Enrich: func(context.Context, *core.User, frontend.ItemRequest, *core.Title) (frontend.ItemDetail, error) {
				return frontend.ItemDetail{Title: title}, nil
			},
		})
		i := &instance{ctx: t.Context(), host: frontend.Host{Identity: identityFake{}, Experience: s, Sessions: broker, Capabilities: frontendtest.Capabilities{BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{Client: core.ClientCaps{ClientID: req.Device.ClientID}}, nil
		}}}}
		read := func() bool {
			_, out := detailColdRead(t, i, title.Key, "", "")
			<-broker.asked
			for settled := false; !settled; {
				i.warmMu.Lock()
				settled = len(i.warmPending) == 0
				i.warmMu.Unlock()
			}
			return string(out["pending"]) == `["media"]`
		}
		if !read() {
			t.Fatal("the first read of a page did not expect its file's facts")
		}
		if again := read(); again != starts {
			t.Fatalf("preparation started=%v: read again=%v", starts, again)
		}
	}
}
