package playback

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type deliveredAutoResolver struct {
	core.Resolver
	noted chan *core.User
}

func (r deliveredAutoResolver) RecordDeliveredRelease(core.RatingKey, string, string, string, core.Release, bool, string) {
}
func (r deliveredAutoResolver) PrepareDeliveredAutoNote(_ context.Context, req core.ResolveRequest, _ *core.Resolution) func() {
	return func() { r.noted <- req.User }
}

// The bytes of a picture go out while the database doesn't say which languages
// the viewer wants. What was played is noted when it answers.
func TestAPictureDoesNotWaitForTheNoteOfItsRelease(t *testing.T) {
	const size = 100_000
	h := newHarness(t, []*fakeRelease{mkv("A", size, 100*time.Second)}, []string{"A"})
	noted := make(chan *core.User, 1)
	h.m.deps.Resolver = deliveredAutoResolver{Resolver: h.resolver, noted: noted}
	ps := h.prepare(owner, movieKey, "c1")
	answer := make(chan struct{})
	h.m.deps.ResolveViewerLanguages = func(ctx context.Context, u *core.User) *core.User {
		select {
		case <-answer:
		case <-ctx.Done():
		}
		cp := *u
		cp.AudioLanguages = []string{"fi"}
		return &cp
	}
	srv := directPlayServer(t, h.m, ps.ID)
	got := make(chan bool, 1)
	go func() {
		resp, body, err := get(t, srv.URL, nil)
		got <- err == nil && resp.StatusCode == 200 && bytes.Equal(body, expected("A", 0, size))
	}()
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("the file did not arrive whole")
		}
	case <-time.After(30 * time.Second):
		close(answer)
		t.Fatal("the file waits for the viewer's languages")
	}
	if len(noted) != 0 {
		t.Fatal("noted before the languages were known")
	}
	close(answer)
	if u := <-noted; len(u.AudioLanguages) != 1 || u.AudioLanguages[0] != "fi" {
		t.Fatalf("noted with languages %v", u.AudioLanguages)
	}
}

type autoHistory struct {
	core.Resolver
	prepare func(context.Context, *core.Resolution) func()
}

func (h autoHistory) PrepareDeliveredAutoNote(ctx context.Context, _ core.ResolveRequest, res *core.Resolution) func() {
	return h.prepare(ctx, res)
}

func TestALateNoteDoesNotReplaceTheNextFile(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	noted := make(chan string, 2)
	m := &Manager{deps: Deps{Resolver: autoHistory{
		prepare: func(ctx context.Context, res *core.Resolution) func() {
			if res.Release.ID == "A" {
				close(started)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}
			return func() { noted <- res.Release.ID }
		},
	}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := &generation{res: &core.Resolution{Release: core.Release{ID: "A"}}}
	b := &generation{res: &core.Resolution{Release: core.Release{ID: "B"}}}
	s := &session{cur: a, stopCtx: ctx}
	m.rememberDeliveredAuto(s, a, core.ResolveRequest{}, core.User{ID: 1})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("A did not start its lookup")
	}
	s.mu.Lock()
	s.cur = b
	s.mu.Unlock()
	m.rememberDeliveredAuto(s, b, core.ResolveRequest{}, core.User{ID: 1})
	var files []string
	select {
	case id := <-noted:
		files = append(files, id)
	case <-time.After(5 * time.Second):
		t.Fatal("B did not finish while A was waiting")
	}
	close(resume)
	m.wg.Wait()
	close(noted)
	for id := range noted {
		files = append(files, id)
	}
	if !slices.Equal(files, []string{"B"}) {
		t.Fatalf("noted %v, want only B", files)
	}
}
