package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
)

type pictureUsers struct {
	plexHomeUsers
	users map[int64]*frontend.User
}

func (p pictureUsers) ActivePlexUserByPlexID(id int64) *frontend.User { return p.users[id] }
func (p pictureUsers) OwnerPlexID() int64                             { return 1 }

// The profile picker must not show a picture the person removed, although
// plex.tv still names it in the Home listing.
func TestHouseholdProfilesLeaveOutARemovedPicture(t *testing.T) {
	users := pictureUsers{users: map[int64]*frontend.User{
		1: {ID: 10, Title: "Removed"},
		2: {ID: 20, Title: "Kept", Thumb: "https://plex.tv/users/kept/avatar?c=1"},
	}}
	got := eligibleHouseholdProfiles(users, []plextv.HomeUser{
		{ID: 1, Thumb: "https://plex.tv/users/removed/avatar?c=1"},
		{ID: 2, Thumb: "https://plex.tv/users/kept/avatar?c=2"},
	})
	if len(got) != 2 || got[0].Thumb != "" || got[1].Thumb != "https://plex.tv/users/kept/avatar?c=2" {
		t.Fatalf("profiles = %+v", got)
	}
}
