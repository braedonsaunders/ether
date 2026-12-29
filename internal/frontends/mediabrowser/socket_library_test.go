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

// Jellyfin's Kotlin apps refuse a LibraryChanged that lacks any of these keys,
// and Jellyfin for Android TV closes on it, so the raw keys are read here.
func TestSocketLibraryChangedCarriesEveryRequiredField(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }}
	events := make(socketEvents, 1)
	inst, err := (Jellyfin{MachineID: "test"}).Mount(context.Background(), frontend.Host{Identity: ident, Events: events})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(inst.Handler())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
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
	for _, tc := range []struct {
		name  string
		event frontend.Event
		named string
	}{
		{"added item", frontend.Event{Type: "LibraryChanged", Item: item}, "ItemsAdded"},
		{"updated item", frontend.Event{Type: "LibraryChanged", Item: item, Cause: frontend.EventCauseItemUpdated}, "ItemsUpdated"},
		{"watchlist row", frontend.Event{Type: "LibraryChanged", ViewerID: 1, Item: item, RowIDs: []string{"watchlist.saved"}}, "ItemsUpdated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events <- tc.event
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
			if got := string(msg.Data["IsEmpty"]); got != "false" {
				t.Errorf("IsEmpty = %q, want false: %s", got, b)
			}
			if got, want := string(msg.Data[tc.named]), `["`+ids.RatingKeyGUID(item)+`"]`; got != want {
				t.Errorf("%s = %s, want %s", tc.named, got, want)
			}
			for _, key := range []string{"ItemsAdded", "ItemsUpdated", "ItemsRemoved", "FoldersAddedTo", "FoldersRemovedFrom", "CollectionFolders"} {
				if !strings.HasPrefix(string(msg.Data[key]), "[") {
					t.Errorf("%s = %q, want a list: %s", key, msg.Data[key], b)
				}
			}
		})
	}
}
