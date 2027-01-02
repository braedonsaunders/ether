package appprefs

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestDefaultIsValid(t *testing.T) {
	doc := Default()
	if err := doc.Validate(); err != nil {
		t.Fatal(err)
	}
	if doc != Default() {
		t.Fatalf("validating the default changed it: %+v", doc)
	}
}

func TestPatchValidatesStrictly(t *testing.T) {
	cases := map[string]string{
		"unknown field":       `{"preferredQuality":"1080p"}`,
		"wifi quality":        `{"streamingQualityWifi":"1080p"}`,
		"mobile quality":      `{"streamingQualityMobile":"720p"}`,
		"brain rot":           `{"brainRot":{"show":"corner"}}`,
		"still watching":      `{"stillWatching":4}`,
		"skip mode":           `{"skipIntro":"auto"}`,
		"credits":             `{"skipCredits":""}`,
		"wrong type":          `{"autoplayNext":"yes"}`,
		"trailing document":   `{} {}`,
		"spoilers wrong type": `{"hideSpoilers":{"names":1}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := Patch(Default(), json.RawMessage(raw))
			var invalid Invalid
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v, want Invalid", err)
			}
			if got != Default() {
				t.Fatalf("a refused change must keep the current settings, got %+v", got)
			}
		})
	}
}

func TestPatchKeepsUnchangedFields(t *testing.T) {
	current := Default()
	current.SkipCredits = "off"
	got, err := Patch(current, json.RawMessage(`{"skipIntro":"automatic","hideSpoilers":{"names":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.SkipIntro != "automatic" || got.SkipCredits != "off" || !got.HideSpoilers.Names || got.HideSpoilers.Stills {
		t.Fatalf("patched = %+v", got)
	}
}

// Streaming quality stays on each device, whatever an older build stored.
func TestStoredStreamingQualityIsLeftOut(t *testing.T) {
	ctx := context.Background()
	s := New(store.OpenTest(t))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO appprefs_viewers(viewer_id,document,updated_at) VALUES(7,?,0)`,
		`{"streamingQualityWifi":"720p","streamingQualityMobile":"144p","autoplayNext":false,"stillWatching":5,"skipIntro":"off","skipCredits":"button","skipRecap":"button"}`); err != nil {
		t.Fatal(err)
	}
	doc, stored, err := s.Get(ctx, 7)
	if err != nil || !stored || doc.AutoplayNext || doc.StillWatching != 5 || doc.SkipIntro != "off" {
		t.Fatalf("read = %+v %v %v", doc, stored, err)
	}
	raw, err := json.Marshal(Reply{Settings: doc, Stored: stored})
	if err != nil || strings.Contains(string(raw), "streamingQuality") {
		t.Fatalf("given out: %s, %v", raw, err)
	}
}

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := New(store.OpenTest(t))
	doc, stored, err := s.Get(ctx, 7)
	if err != nil || stored || doc != Default() {
		t.Fatalf("empty get: %+v %v %v", doc, stored, err)
	}
	doc.AutoplayNext = false
	doc.StillWatching = 0
	if saved, err := s.Save(ctx, 7, json.RawMessage(`{"autoplayNext":false,"stillWatching":0}`)); err != nil || saved != doc {
		t.Fatalf("save = %+v %v, want %+v", saved, err, doc)
	}
	got, stored, err := New(s.db).Get(ctx, 7)
	if err != nil || !stored || got != doc {
		t.Fatalf("get = %+v %v %v, want %+v", got, stored, err, doc)
	}
	var invalid Invalid
	if _, err := s.Save(ctx, 7, json.RawMessage(`{"skipRecap":"never"}`)); !errors.As(err, &invalid) {
		t.Fatalf("Save must validate, got %v", err)
	}
	if got, _, _ := New(s.db).Get(ctx, 7); got != doc {
		t.Fatalf("a refused change was stored: %+v", got)
	}
}

// Two nodes share one database. A change made through one is seen by the
// other at once, and the other's next change does not undo it.
func TestSaveKeepsAnotherNodesChange(t *testing.T) {
	ctx := context.Background()
	first := New(store.OpenTest(t))
	second := New(first.db)
	for _, s := range []*Store{first, second} {
		if _, _, err := s.Get(ctx, 7); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := first.Save(ctx, 7, json.RawMessage(`{"autoplayNext":false}`)); err != nil {
		t.Fatal(err)
	}
	if doc, stored, err := second.Get(ctx, 7); err != nil || !stored || doc.AutoplayNext {
		t.Fatalf("the second node reads %+v %v %v, want the first node's change", doc, stored, err)
	}
	want := Default()
	want.AutoplayNext = false
	want.SkipIntro = "automatic"
	if got, err := second.Save(ctx, 7, json.RawMessage(`{"skipIntro":"automatic"}`)); err != nil || got != want {
		t.Fatalf("saved = %+v %v, want %+v", got, err, want)
	}
	if got, _, err := New(first.db).Get(ctx, 7); err != nil || got != want {
		t.Fatalf("stored = %+v %v, want %+v", got, err, want)
	}
}

func TestSavesAtTheSameTimeAreAllKept(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	var wg sync.WaitGroup
	for _, change := range []string{
		`{"autoplayNext":false}`, `{"stillWatching":5}`, `{"skipIntro":"off"}`, `{"skipCredits":"off"}`,
		`{"skipRecap":"off"}`, `{"hideSpoilers":{"stills":true}}`, `{"hideSpoilers":{"names":true}}`,
	} {
		wg.Go(func() {
			if _, err := New(db).Save(ctx, 7, json.RawMessage(change)); err != nil {
				t.Errorf("%s: %v", change, err)
			}
		})
	}
	wg.Wait()
	want := Document{StillWatching: 5, SkipIntro: "off", SkipCredits: "off", SkipRecap: "off", HideSpoilers: Spoilers{Stills: true, Names: true}}
	if got, _, err := New(db).Get(ctx, 7); err != nil || got != want {
		t.Fatalf("stored = %+v %v, want %+v", got, err, want)
	}
}

func TestGetManyReadsOnlyThePagesViewers(t *testing.T) {
	ctx := context.Background()
	s := New(store.OpenTest(t))
	for id, change := range map[int64]string{7: `{"autoplayNext":false}`, 8: `{"skipIntro":"off"}`, 9: `{"skipIntro":"automatic"}`} {
		if _, err := s.Save(ctx, id, json.RawMessage(change)); err != nil {
			t.Fatal(err)
		}
	}
	seven, eight := Default(), Default()
	seven.AutoplayNext, eight.SkipIntro = false, "off"
	got, err := s.GetMany(ctx, []int64{7, 8, 10})
	if want := map[int64]Document{7: seven, 8: eight}; err != nil || !maps.Equal(got, want) {
		t.Fatalf("got %+v %v, want %+v", got, err, want)
	}
	if got, err := s.GetMany(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("an empty page reads %+v %v", got, err)
	}
}

func TestSaveFirstKeepsWhatNothingIsStoredFor(t *testing.T) {
	ctx := context.Background()
	s := New(store.OpenTest(t))
	want := Default()
	want.StillWatching = 5
	if got, err := s.SaveFirst(ctx, 7, json.RawMessage(`{"stillWatching":5}`)); err != nil || got != want {
		t.Fatalf("saved = %+v %v, want %+v", got, err, want)
	}
	if got, stored, err := s.Get(ctx, 7); err != nil || !stored || got != want {
		t.Fatalf("stored = %+v %v %v, want %+v", got, stored, err, want)
	}
}

func TestSaveFirstLeavesTheOwnersChange(t *testing.T) {
	ctx := context.Background()
	s := New(store.OpenTest(t))
	owner, err := s.Save(ctx, 7, json.RawMessage(`{"autoplayNext":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.SaveFirst(ctx, 7, json.RawMessage(`{"autoplayNext":true,"skipIntro":"off"}`)); err != nil || got != owner {
		t.Fatalf("answered = %+v %v, want the owner's %+v", got, err, owner)
	}
	if got, _, err := s.Get(ctx, 7); err != nil || got != owner {
		t.Fatalf("stored = %+v %v, want the owner's %+v", got, err, owner)
	}
}
