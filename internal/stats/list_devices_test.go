package stats

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// An M3U list and an Xtream sign-in are one device each, whatever is played with them.
func TestAListIsOneDevice(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	s := New(db, Options{MetadataType: func(core.RatingKey) int { return 1 }})
	registered := map[string]int{}
	s.Dashboard().SetOnDeviceRegistered(func(d Device) { registered[d.ClientIdentifier]++ })
	for n := range 20 {
		for _, protocol := range []core.Protocol{"m3u", "xtream"} {
			list, player := string(protocol)+" list", fmt.Sprintf("%s list-%d", protocol, n)
			play := &core.PlaySession{ID: player, UserID: 1, Key: core.RatingKey(n + 1), ClientID: player, BytesServed: 100 << 20, StartedAt: time.Now(),
				Client: core.ClientCaps{ClientID: player, App: list, Protocol: protocol, Product: "IPTV"}}
			if err := s.Record(ctx, play, false, ""); err != nil {
				t.Fatal(err)
			}
			for _, d := range s.PendingPlaybackDevices() {
				if d.Identifier != "m3u list" && d.Identifier != "xtream list" {
					t.Error("waiting to be written as", d.Identifier)
				}
			}
			s.ObserveState(state.Event{Kind: state.EventCompleted, UserID: 1, Key: play.Key, At: time.Now(), Completed: true,
				Origin: state.Origin{Surface: protocol, SessionID: player, ClientID: player, App: list}})
		}
	}
	if len(registered) != 2 || registered["m3u list"] != 1 || registered["xtream list"] != 1 || len(s.Dashboard().Devices()) != 3 { // and the unnamed one
		t.Error(registered, s.Dashboard().Devices())
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var devices, seen, players int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM stats_device_registry WHERE id>1),(SELECT COUNT(*) FROM stats_device_registry WHERE last_seen>0),(SELECT COUNT(DISTINCT playback_client_id) FROM stats_plays)`).Scan(&devices, &seen, &players); err != nil {
		t.Fatal(err)
	}
	if devices != 2 || seen != 2 || players != 40 {
		t.Errorf("%d devices, %d seen, %d players in the history", devices, seen, players)
	}
}
