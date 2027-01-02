package auth

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// "Remove photo" removes the Plex picture too, and no later sync brings it back.
func TestRemovedPhotoStaysRemovedThroughPlexSyncs(t *testing.T) {
	ctx := t.Context()
	clock := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	users, err := New(ctx, store.OpenTest(t), Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	account := plextv.Account{ID: 42, Username: "owner", Thumb: "https://plex.tv/users/owner/avatar?c=1"}
	if err := users.SetOwner(ctx, account, "server-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var none []byte
	if err := users.SetProfileDetails(ctx, owner.ID, nil, &none); err != nil {
		t.Fatal(err)
	}
	shown := func(step string) time.Time {
		t.Helper()
		u, err := users.User(ctx, owner.ID)
		if err != nil || u.Thumb != "" {
			t.Fatalf("picture after %s = %q, err = %v", step, u.Thumb, err)
		}
		return u.UpdatedAt
	}
	shown("removing it")
	account.Thumb = "https://plex.tv/users/owner/avatar?c=2"
	if err := users.SyncPlexThumbs(ctx, map[int64]string{42: account.Thumb}); err != nil {
		t.Fatal(err)
	}
	saved := shown("a Plex Home sync")
	// A picture Plex has not changed is not written again.
	clock = clock.Add(time.Hour)
	if err := users.SyncPlexThumbs(ctx, map[int64]string{42: account.Thumb}); err != nil {
		t.Fatal(err)
	}
	if again := shown("a second sync"); !again.Equal(saved) {
		t.Fatalf("unchanged picture was written again at %v", again)
	}
	if err := users.SetOwner(ctx, account, "server-token"); err != nil {
		t.Fatal(err)
	}
	shown("a sign-in")
}

// Linking a Plex account is asking for its picture again.
func TestLinkPlexShowsTheRemovedPictureAgain(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,created_at,updated_at) VALUES (10,NULL,'local',1,1)`); err != nil {
		t.Fatal(err)
	}
	const thumb = "https://plex.tv/users/new/avatar?c=1"
	users, err := New(ctx, db, Options{Validator: &fakeValidator{accounts: map[string]plextv.Account{"new": {ID: 111, Username: "new", Thumb: thumb}}, access: map[string]bool{"new": true}}})
	if err != nil {
		t.Fatal(err)
	}
	var none []byte
	if err := users.SetProfileDetails(ctx, 10, nil, &none); err != nil {
		t.Fatal(err)
	}
	if err := users.LinkPlex(ctx, 10, "new"); err != nil {
		t.Fatal(err)
	}
	if u, err := users.User(ctx, 10); err != nil || u.Thumb != thumb {
		t.Fatalf("picture after linking = %+v, err = %v", u, err)
	}
}
