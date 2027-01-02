package admin_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

// connectedTrakt is a Trakt integration every viewer is connected to, except
// the ones listed.
type connectedTrakt struct {
	admin.Trakt
	disconnected map[int64]bool
}

func (f connectedTrakt) Status(_ context.Context, userID int64) (admin.TraktStatus, error) {
	return admin.TraktStatus{Configured: true, Connected: !f.disconnected[userID]}, nil
}

// The viewer's own Trakt status on /me says when their Trakt watchlist is
// full. Only the signed-in viewer's mark is read, and the owner's route for
// the same viewer does not carry it.
func TestPortalTraktStatusSaysWhenTheViewersWatchlistIsFull(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	ownerID, err := local.CreateOwner(ctx, "owner", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	fullID, err := local.CreateViewer(ctx, "full", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	roomID, err := local.CreateViewer(ctx, "room", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err = users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	owner, _ := grants.Issue(ctx, ownerID, nil, "owner", core.Device{})
	full, _ := grants.Issue(ctx, fullID, nil, "viewer-portal", core.Device{})
	room, _ := grants.Issue(ctx, roomID, nil, "viewer-portal", core.Device{})
	trakt := connectedTrakt{disconnected: map[int64]bool{}}
	var asked []int64
	h := admin.NewHandler(admin.Deps{Config: newStore(t, nil), IdentityGrants: grants, ActiveViewer: users.ActiveUser, Trakt: trakt,
		ViewerDirectory: func(context.Context) ([]admin.ViewerRecord, error) {
			return []admin.ViewerRecord{{ID: fullID, Username: "full"}}, nil
		},
		TraktWatchlistFull: func(_ context.Context, userID int64) (bool, error) {
			asked = append(asked, userID)
			return userID == fullID, nil
		}})
	status := func(path, token string) string {
		t.Helper()
		r := req(http.MethodPost, path, "")
		r.Header.Set("Authorization", "Bearer "+token)
		res := serve(h, r)
		if res.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, res.Code, res.Body)
		}
		return res.Body.String()
	}
	if body := status("/ether/api/me/trakt", full); !strings.Contains(body, `"watchlistFull":true`) {
		t.Fatalf("full viewer's own status = %s", body)
	}
	if body := status("/ether/api/me/trakt", room); strings.Contains(body, "watchlistFull") {
		t.Fatalf("status of a viewer with room = %s", body)
	}
	if len(asked) != 2 || asked[0] != fullID || asked[1] != roomID {
		t.Fatalf("marks read for viewers %v, want each signed-in viewer's own", asked)
	}
	// A viewer who is not connected to Trakt is not told about a list.
	trakt.disconnected[fullID] = true
	if body := status("/ether/api/me/trakt", full); strings.Contains(body, "watchlistFull") || len(asked) != 2 {
		t.Fatalf("disconnected viewer's status = %s, marks read %v", body, asked)
	}
	delete(trakt.disconnected, fullID)
	// The owner reads the mark on the viewer's Watchlist tab, not here.
	if body := status("/ether/api/viewers/"+itoa(fullID)+"/trakt", owner); strings.Contains(body, "watchlistFull") || len(asked) != 2 {
		t.Fatalf("owner's status for the viewer = %s, marks read %v", body, asked)
	}
}
