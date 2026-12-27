package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/coder/websocket"
)

func TestSocketLibraryChangedNamesTheWatchlistFolder(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	events := make(socketEvents, 1)
	exp := frontendtest.Experience{UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
		return map[frontend.RatingKey]frontend.WatchStatus{}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp, Events: events})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(inst.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/socket?api_key=grant", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if _, _, err = c.Read(ctx); err != nil {
		t.Fatal(err)
	}
	item := core.MovieKey(3)
	events <- frontend.Event{Type: "LibraryChanged", ViewerID: 1, Item: item, RowIDs: []string{"watchlist.saved"}}
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	folder, err := ids.GUID(ids.View, personalViewNumber(1, "watchlist.saved"))
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		MessageType string
		Data        struct {
			ItemsUpdated      []string
			CollectionFolders []string
		}
	}
	if json.Unmarshal(b, &msg) != nil || msg.MessageType != "LibraryChanged" || len(msg.Data.ItemsUpdated) != 1 || msg.Data.ItemsUpdated[0] != ids.RatingKeyGUID(item) || len(msg.Data.CollectionFolders) != 1 || msg.Data.CollectionFolders[0] != folder {
		t.Fatalf("%s", b)
	}
}

// The Jellyfin Kotlin SDK declares every LibraryUpdateInfo field without a
// default, so one absent field makes Jellyfin for Android TV crash.
func TestSocketLibraryChangedCarriesEveryRequiredField(t *testing.T) {
	for name, event := range map[string]frontend.Event{
		"item added":   {Type: "LibraryChanged", ViewerID: 1, Item: core.MovieKey(3)},
		"item updated": {Type: "LibraryChanged", Cause: frontend.EventCauseItemUpdated, ViewerID: 1, Item: core.MovieKey(3)},
		"watchlist":    {Type: "LibraryChanged", ViewerID: 1, Item: core.MovieKey(3), RowIDs: []string{"watchlist.saved"}},
	} {
		t.Run(name, func(t *testing.T) {
			viewer := &frontend.Viewer{ID: 1}
			ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
			events := make(socketEvents, 1)
			exp := frontendtest.Experience{UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
				return map[frontend.RatingKey]frontend.WatchStatus{}, nil
			}}
			inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Experience: exp, Events: events})
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(inst.Handler())
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/socket?api_key=grant", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			if _, _, err = c.Read(ctx); err != nil {
				t.Fatal(err)
			}
			events <- event
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var msg struct {
				MessageType string
				Data        map[string]json.RawMessage
			}
			if err := json.Unmarshal(b, &msg); err != nil || msg.MessageType != "LibraryChanged" {
				t.Fatalf("%v: %s", err, b)
			}
			for _, field := range []string{"FoldersAddedTo", "FoldersRemovedFrom", "ItemsAdded", "ItemsRemoved", "ItemsUpdated", "CollectionFolders", "IsEmpty"} {
				if _, ok := msg.Data[field]; !ok {
					t.Errorf("missing %s: %s", field, b)
				}
			}
			if string(msg.Data["IsEmpty"]) != "false" {
				t.Errorf("IsEmpty = %s, want false", msg.Data["IsEmpty"])
			}
		})
	}
}
