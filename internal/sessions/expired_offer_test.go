package sessions

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

type partialOfferIndex struct{ core.Indexer }

func (partialOfferIndex) Name() string { return "partial" }
func (partialOfferIndex) Search(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
	core.NoteSearchIncomplete(ctx) // one indexer failed while another returned the file
	return []core.Release{{ID: "picked", GUID: "picked", Protocol: core.ProtocolUsenet, Name: "The.Signal.1999.1080p.WEB-DL.H264", Size: 6000 << 20}}, nil
}

func TestListedPlayAfterIncompleteSearchExpires(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	var seconds atomic.Int64
	now := func() time.Time {
		return time.Date(2026, 12, 30, 0, 56, 19, 0, time.UTC).Add(time.Duration(seconds.Load()) * time.Second)
	}
	svc := resolver.New(partialOfferIndex{}, nil, db, config.Defaults(t.TempDir()), resolver.Options{Now: now})
	defer svc.Close()
	title := &core.Title{Key: core.MovieKey(603), Title: "The Signal", Year: 1999, Type: core.TypeMovie, Runtime: 2 * time.Hour, IDs: core.IDs{TMDB: 603}}
	scope := frontend.VersionScope{Viewer: &core.User{ID: 1}, Device: core.Device{ID: "ipad"}, Protocol: "jellyfin"}
	search := core.ResolveRequest{Title: title, Client: core.ClientCaps{Protocol: "jellyfin", MaxHeight: 2160}, User: scope.Viewer}
	choices, err := svc.ReleaseChoices(ctx, search, true)
	if err != nil || len(choices) != 1 {
		t.Fatalf("partial menu: %v %d", err, len(choices))
	}
	active := func(_ context.Context, id int64) (*core.User, error) { return &core.User{ID: id}, nil }
	bus := NewEventBus(nil, active)
	defer bus.Close()
	p := &sourceChangedPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 5}, exactRelease: "picked"}
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Now: now, DB: db, LookupVersionRelease: svc.LookupOfferedRelease, Events: bus, Playback: p, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active,
		CanPlay: func(*core.User, bool, time.Time) bool { return true }, BitrateLimit: func(*core.User) int { return 0 }, OnTimeline: func(*core.User, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(_ context.Context, v *core.User, _ core.Device, k core.RatingKey) (*core.Title, error) {
			if k != title.Key || v.ID != 1 {
				return nil, core.ErrNotFound
			}
			return title, nil
		},
		Variants: func(ctx context.Context, _ *core.Viewer, _ *core.Title, _ core.ClientCaps) ([]core.ReleaseVariant, error) {
			return svc.ReleaseChoices(ctx, search, false)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	service, err := NewVersionHandles(db, b, scope.Protocol, testVersionKey)
	if err != nil {
		t.Fatal(err)
	}
	listed := service.(frontend.ListedVersionHandles)
	handle := listed.ListedHandle(scope, title.Key, choices[0].ID)
	if _, err := listed.ResolveListed(ctx, scope, title.Key, handle); err != nil {
		t.Fatalf("initial listing: %v", err)
	}
	seconds.Store(33)
	if rows, err := svc.ReleaseChoices(ctx, search, false); err != nil || len(rows) != 0 {
		t.Fatalf("expected expired menu: %d %v", len(rows), err)
	}
	browse, reads := store.WithQueryStats(ctx)
	if _, err := listed.ResolveListed(browse, scope, title.Key, handle); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("browse recovered an expired copy: %v", err)
	}
	press, playReads := store.WithQueryStats(ctx)
	playing := scope
	playing.Playback = true
	if got, err := listed.ResolveListed(press, playing, title.Key, handle); err != nil || got.Release != "picked" || playReads.Queries() != reads.Queries()+1 {
		t.Fatalf("listed playback: %v, reads on page=%d and Play=%d", err, reads.Queries(), playReads.Queries())
	}
	req := frontend.PlanRequest{Viewer: scope.Viewer, Device: scope.Device, Protocol: scope.Protocol, Item: title.Key, Version: handle, Intent: frontend.PlayIntent{ExactVersion: true, ViewerPlay: true, AllowVersionFallback: true, Options: core.DecideOptions{DirectPlay: true, DirectStream: true}}}
	t.Run("foreign", func(t *testing.T) {
		for _, h := range []string{listed.ListedHandle(scope, core.MovieKey(604), "picked"), listed.ListedHandle(scope, title.Key, "unknown")} {
			other := req
			other.Version = h
			if _, err := b.Plan(ctx, other); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("foreign id: %v", err)
			}
		}
		other := req
		other.Viewer = &core.User{ID: 2}
		if _, err := b.Plan(ctx, other); err == nil || p.exactCalls+p.fallbackCalls != 0 {
			t.Fatalf("hidden title: %v", err)
		}
	})
	plan, err := b.Plan(ctx, req)
	if err != nil || plan.ReleaseID != "picked" || p.exactCalls != 1 || p.fallbackCalls != 0 {
		t.Fatalf("press: %q exact=%d auto=%d err=%v", plan.ReleaseID, p.exactCalls, p.fallbackCalls, err)
	}
	p.exactRelease = ""
	plan, err = b.Plan(ctx, req)
	if err != nil || plan.ReleaseID != "fallback-release" || p.fallbackCalls != 1 {
		t.Fatalf("missing copy: %q err=%v", plan.ReleaseID, err)
	}
}
