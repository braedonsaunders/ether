package core

import "testing"

func TestLogicalPreviewIdentityStillIncludesItem(t *testing.T) {
	a := &PlaySession{Key: 1, Resolution: &Resolution{Release: Release{ID: "shared-pack"}}}
	b := &PlaySession{Key: 2, Resolution: a.Resolution}
	if TrickplayCacheKey(a) == TrickplayCacheKey(b) {
		t.Fatal("logical descriptors for different items share previews")
	}
	same := &PlaySession{Key: 1, Resolution: &Resolution{Release: Release{ID: "shared-pack"}}}
	if TrickplayCacheKey(a) != TrickplayCacheKey(same) {
		t.Fatal("identity is unstable")
	}
}

type linkedTestSource struct {
	MediaSource
	id, revision string
}

func (s linkedTestSource) ReleaseID() string    { return s.id }
func (s linkedTestSource) Name() string         { return "film.mkv" }
func (s linkedTestSource) Size() int64          { return 100 }
func (s linkedTestSource) LinkRevision() string { return s.revision }

// The thumbnails of a title of the owner's folder without a file here go by what its
// link leads to. Nothing else does, and any other release keeps its name.
func TestLinkedTrickplayKey(t *testing.T) {
	play := func(id, revision string) *PlaySession {
		return &PlaySession{Key: MovieKey(1), Source: linkedTestSource{id: id, revision: revision}, Resolution: &Resolution{Release: Release{ID: id}}}
	}
	key := func(id, revision string) string { return TrickplayCacheKey(play(id, revision)) }
	if key("local:one", "") != "" {
		t.Error("a link that nobody can name has a key")
	}
	one := key("local:one", "a")
	if one == "" || one == key("local:one", "b") || one == key("local:two", "a") || one != key("local:one", "a") {
		t.Errorf("key %q does not name this file alone", one)
	}
	if SourceRevision(play("local:one", "a")) != "" {
		t.Error("the link counts for more than thumbnails")
	}
	if key("release", "a") != key("release", "b") || key("release", "a") == "" {
		t.Error("the link changed another release's key")
	}
}
