package auth

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// Saving a viewer from its effective record (a language change, or the
// console editing the stream limit) must not store the plex.tv share as an
// Ether restriction: libraries later shared on app.plex.tv must still apply.
func TestUpdateUserDoesNotFreezePlexShare(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, openDBAt(t, t.TempDir()+"/ether.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "server-token"); err != nil {
		t.Fatal(err)
	}
	share := func(sections ...string) {
		t.Helper()
		if err := s.SyncFriends(ctx, []plextv.Friend{{PlexID: 100, Username: "alice", Token: "alice-access", Sections: sections}}); err != nil {
			t.Fatal(err)
		}
	}
	share("1", "2")
	alice, err := s.Authenticate(ctx, "alice-access")
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.ActiveUser(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(current.AllowedLibraries, []core.LibraryID{1, 2}) {
		t.Fatalf("effective sections %v, want the plex.tv share", current.AllowedLibraries)
	}
	next := *current
	next.AudioLanguages = []string{"nl"}
	if err := s.UpdateUser(ctx, next); err != nil {
		t.Fatal(err)
	}
	share("1", "2", "3") // the owner shares another library on app.plex.tv
	got, err := s.ActiveUser(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.AllowedLibraries, []core.LibraryID{1, 2, 3}) || !slices.Equal(got.AudioLanguages, []string{"nl"}) {
		t.Fatalf("after save and reshare: sections %v languages %v", got.AllowedLibraries, got.AudioLanguages)
	}
	// An explicit Ether restriction is still stored.
	got.AllowedLibraries = []core.LibraryID{2}
	if err := s.UpdateUser(ctx, *got); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.ActiveUser(ctx, alice.ID); !slices.Equal(got.AllowedLibraries, []core.LibraryID{2}) {
		t.Fatalf("explicit restriction lost: %v", got.AllowedLibraries)
	}
}

// Choosing every library for a viewer with a plex.tv share must survive a
// reload; it used to fall back to the shared libraries.
func TestUpdateUserKeepsAllLibrariesOverPlexShare(t *testing.T) {
	ctx := context.Background()
	db := openDBAt(t, t.TempDir()+"/ether.db")
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "server-token"); err != nil {
		t.Fatal(err)
	}
	share := func(sections ...string) {
		t.Helper()
		if err := s.SyncFriends(ctx, []plextv.Friend{{PlexID: 100, Username: "alice", Token: "alice-access", Sections: sections}}); err != nil {
			t.Fatal(err)
		}
	}
	share("1", "2")
	alice, err := s.Authenticate(ctx, "alice-access")
	if err != nil {
		t.Fatal(err)
	}
	want := func(step string, libraries ...core.LibraryID) {
		t.Helper()
		restarted, err := New(ctx, db, Options{})
		if err != nil {
			t.Fatal(err)
		}
		for name, service := range map[string]*Service{"running": s, "restarted": restarted} {
			active, err := service.ActiveUser(ctx, alice.ID)
			if err != nil {
				t.Fatal(err)
			}
			policy, err := service.PolicyUser(ctx, alice.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(active.AllowedLibraries, libraries) || !slices.Equal(policy.AllowedLibraries, libraries) {
				t.Fatalf("%s, %s: active %v policy %v, want %v", step, name, active.AllowedLibraries, policy.AllowedLibraries, libraries)
			}
		}
	}
	save := func(edit func(*core.User)) {
		t.Helper()
		u, err := s.ActiveUser(ctx, alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		edit(u)
		if err := s.UpdateUser(ctx, *u); err != nil {
			t.Fatal(err)
		}
	}
	choose := func(libraries ...core.LibraryID) {
		t.Helper()
		save(func(u *core.User) { u.AllowedLibraries = libraries })
	}

	want("shared on plex.tv", 1, 2)
	choose()
	want("every library")
	save(func(u *core.User) { u.StreamLimit = 2 })
	want("another setting saved")
	if err := s.UpdateUserLimits(ctx, core.User{ID: alice.ID, StreamLimit: 3, AllowedLibraries: []core.LibraryID{1, 2}}); err != nil {
		t.Fatal(err)
	}
	want("another setting saved from an old record")
	share("1")
	want("plex.tv share changed")
	choose(3)
	want("one library", 3)
	choose()
	want("every library after one")
	// Choosing exactly the shared libraries follows plex.tv again.
	choose(1)
	share("1", "2")
	want("follows plex.tv", 1, 2)
}

// A save that is not about libraries carries the list it read earlier. When
// the plex.tv share or a limit arrives in between, that old empty list must
// not open every library.
func TestUpdateUserLimitsLeavesLibrariesAlone(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, openDBAt(t, t.TempDir()+"/ether.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "server-token"); err != nil {
		t.Fatal(err)
	}
	share := func(sections ...string) {
		t.Helper()
		if err := s.SyncFriends(ctx, []plextv.Friend{{PlexID: 100, Username: "alice", Token: "alice-access", Sections: sections}}); err != nil {
			t.Fatal(err)
		}
	}
	share()
	before, err := s.Authenticate(ctx, "alice-access")
	if err != nil {
		t.Fatal(err)
	}
	if len(before.AllowedLibraries) != 0 {
		t.Fatalf("libraries before the share: %v", before.AllowedLibraries)
	}
	saveOld := func(limit int, want ...core.LibraryID) {
		t.Helper()
		old := *before
		old.StreamLimit = limit
		if err := s.UpdateUserLimits(ctx, old); err != nil {
			t.Fatal(err)
		}
		got, err := s.ActiveUser(ctx, before.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.StreamLimit != limit || !slices.Equal(got.AllowedLibraries, want) {
			t.Fatalf("stream limit %d libraries %v, want %d and %v", got.StreamLimit, got.AllowedLibraries, limit, want)
		}
	}
	share("1", "2")
	saveOld(2, 1, 2)
	share("1")
	saveOld(3, 1)
	limited := *before
	limited.AllowedLibraries = []core.LibraryID{3}
	if err := s.UpdateUser(ctx, limited); err != nil {
		t.Fatal(err)
	}
	saveOld(4, 3)
}
