package appprefs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestDefaultIsValid(t *testing.T) {
	doc := Default()
	if err := doc.Validate(false); err != nil {
		t.Fatal(err)
	}
	if doc != Default() {
		t.Fatalf("validating the default changed it: %+v", doc)
	}
}

func TestPatchValidatesStrictly(t *testing.T) {
	cases := map[string]string{
		"unknown field":       `{"preferredQuality":"1080p"}`,
		"quality":             `{"streamingQualityWifi":"1080"}`,
		"mobile quality":      `{"streamingQualityMobile":"8k"}`,
		"still watching":      `{"stillWatching":4}`,
		"skip mode":           `{"skipIntro":"auto"}`,
		"credits":             `{"skipCredits":""}`,
		"brain rot show":      `{"brainRot":{"show":"pip"}}`,
		"brain rot corner":    `{"brainRot":{"corner":"middle"}}`,
		"brain rot size":      `{"brainRot":{"size":"huge"}}`,
		"brain rot quality":   `{"brainRot":{"quality":"1080p"}}`,
		"brain rot side":      `{"brainRot":{"side":"center"}}`,
		"not youtube":         `{"brainRot":{"url":"https://vimeo.com/12345"}}`,
		"youtube without id":  `{"brainRot":{"url":"https://www.youtube.com/watch"}}`,
		"javascript url":      `{"brainRot":{"url":"javascript:alert(1)"}}`,
		"wrong type":          `{"autoplayNext":"yes"}`,
		"trailing document":   `{} {}`,
		"spoilers wrong type": `{"hideSpoilers":{"names":1}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := Patch(Default(), json.RawMessage(raw), false)
			var invalid Invalid
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v, want Invalid", err)
			}
			if got != Default() {
				t.Fatalf("a refused change must keep the current settings, got %+v", got)
			}
		})
	}
	long := `{"brainRot":{"url":"https://youtu.be/i0M4ARe9v0Y?x=` + strings.Repeat("a", MaxURL) + `"}}`
	if _, err := Patch(Default(), json.RawMessage(long), false); err == nil {
		t.Fatal("an over-long link must be refused")
	}
}

func TestPatchKeepsUnchangedFields(t *testing.T) {
	current := Default()
	current.SkipCredits = "off"
	got, err := Patch(current, json.RawMessage(`{"streamingQualityWifi":"1080p","hideSpoilers":{"names":true},"brainRot":{"show":"corner","url":"  youtu.be/i0M4ARe9v0Y  "}}`), false)
	if err != nil {
		t.Fatal(err)
	}
	if got.StreamingQualityWifi != "1080p" || got.SkipCredits != "off" || !got.HideSpoilers.Names || got.HideSpoilers.Stills {
		t.Fatalf("patched = %+v", got)
	}
	if got.BrainRot.Show != "corner" || got.BrainRot.Corner != "bottom-right" || got.BrainRot.URL != "youtu.be/i0M4ARe9v0Y" {
		t.Fatalf("brain rot = %+v", got.BrainRot)
	}
}

func TestKidsNeverGetBrainRot(t *testing.T) {
	got, err := Patch(Default(), json.RawMessage(`{"brainRot":{"show":"split"},"autoplayNext":false}`), true)
	if err != nil {
		t.Fatal(err)
	}
	if got.BrainRot.Show != "off" || got.AutoplayNext {
		t.Fatalf("kid = %+v", got)
	}
}

func TestYouTubeVideoID(t *testing.T) {
	for _, c := range []struct{ link, want string }{
		{"i0M4ARe9v0Y", "i0M4ARe9v0Y"},
		{"https://www.youtube.com/watch?v=i0M4ARe9v0Y", "i0M4ARe9v0Y"},
		{"https://youtu.be/i0M4ARe9v0Y", "i0M4ARe9v0Y"},
		{"m.youtube.com/shorts/i0M4ARe9v0Y", "i0M4ARe9v0Y"},
		{"https://www.youtube-nocookie.com/embed/i0M4ARe9v0Y", "i0M4ARe9v0Y"},
		{"https://music.youtube.com/watch?v=abc", ""},
		{"https://evil.example/watch?v=i0M4ARe9v0Y", ""},
		{"ftp://youtu.be/i0M4ARe9v0Y", ""},
	} {
		if got := YouTubeVideoID(c.link); got != c.want {
			t.Errorf("YouTubeVideoID(%q) = %q, want %q", c.link, got, c.want)
		}
	}
}

func TestBitrate(t *testing.T) {
	for quality, want := range map[string]int{"original": 0, "2160p": 40_000_000, "1080p": 10_000_000, "720p": 4_000_000, "144p": 208_000, "bogus": 0} {
		if got := Bitrate(quality); got != want {
			t.Errorf("Bitrate(%q) = %d, want %d", quality, got, want)
		}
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
	if _, err := s.Put(ctx, 7, doc, false); err != nil {
		t.Fatal(err)
	}
	// A fresh Store reads the database, not this one's copy.
	got, stored, err := New(s.db).Get(ctx, 7)
	if err != nil || !stored || got != doc {
		t.Fatalf("get = %+v %v %v, want %+v", got, stored, err, doc)
	}
	bad := doc
	bad.SkipRecap = "never"
	if _, err := s.Put(ctx, 7, bad, false); err == nil {
		t.Fatal("Put must validate")
	}
	if got, _, _ := s.Get(ctx, 7); got != doc {
		t.Fatalf("a refused Put changed the stored settings: %+v", got)
	}
}

func TestBrainRotAttentionSpan(t *testing.T) {
	doc := Default()
	if doc.BrainRot.Delay != 0 {
		t.Fatalf("default attention span = %d, want 0", doc.BrainRot.Delay)
	}
	next, err := Patch(doc, json.RawMessage(`{"brainRot":{"delay":10}}`), false)
	if err != nil || next.BrainRot.Delay != 10 {
		t.Fatalf("10 minutes: %+v, %v", next.BrainRot, err)
	}
	if _, err := Patch(doc, json.RawMessage(`{"brainRot":{"delay":7}}`), false); err == nil {
		t.Fatal("7 minutes is not a choice and should be refused")
	}
	if _, err := Patch(doc, json.RawMessage(`{"brainRot":{"delay":-1}}`), false); err == nil {
		t.Fatal("a negative attention span should be refused")
	}
}
