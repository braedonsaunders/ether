package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

// A Jellyfin player at a server that doesn't read its channel goes on getting
// new pieces while every server is without the database, whether or not the
// channel holds a place on a provider line.
func TestAJellyfinPlayerGoesOnWithEveryDatabaseSilent(t *testing.T) {
	for name, lineless := range map[string]bool{"one sign-in": false, "a channel without a line": true} {
		t.Run(name, func(t *testing.T) { jellyfinGoesOnSilent(t, lineless) })
	}
}

func jellyfinGoesOnSilent(t *testing.T, lineless bool) {
	var database [2]func(bool)
	o := newOneLinePair(t, lineOptions{single: true, stream: true, lineless: lineless, pair: pairOptions{apart: func(server int, address string) string {
		return throughProxy(t, address, &database[server])
	}}})
	ctx := t.Context()
	doors := o.answerEachOther()
	door := 1 - o.home()
	app := o.pair.apps[door]
	grants, err := identity.NewGrants(app.db, app.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := grants.Issue(ctx, o.viewer.ID, nil, "jellyfin", core.Device{ID: "tv"})
	if err != nil {
		t.Fatal(err)
	}
	// ask is one request of the player, which gives up after ten seconds.
	ask := func(method, address, body string) (int, string) {
		call, done := context.WithTimeout(ctx, 10*time.Second)
		defer done()
		r, err := http.NewRequestWithContext(call, method, address, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Web", Device="Browser", DeviceId="tv", Version="10.10.0", Token="`+token+`"`)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			return 0, err.Error()
		}
		return res.StatusCode, string(data)
	}
	item, _ := ids.StringGUID(ids.Channel, o.channel)
	mount := doors[door] + "/jellyfin"
	code, body := ask("POST", mount+"/Items/"+item+"/PlaybackInfo?IsPlayback=true&AutoOpenLiveStream=true", `{"AutoOpenLiveStream":true,"DeviceProfile":{"DirectPlayProfiles":[],"TranscodingProfiles":[{"Container":"ts","Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls"}]}}`)
	var opened struct {
		MediaSources []struct{ TranscodingUrl string }
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &opened) != nil || len(opened.MediaSources) != 1 || opened.MediaSources[0].TranscodingUrl == "" {
		t.Fatalf("PlaybackInfo: %d %.300s", code, body)
	}
	address, err := url.Parse(mount + opened.MediaSources[0].TranscodingUrl)
	if err != nil {
		t.Fatal(err)
	}
	// newest is the last piece of the list the player gets; it fetches it too.
	newest := func() string {
		started := time.Now()
		code, body := ask("GET", address.String(), "")
		lines := strings.Split(strings.TrimSpace(body), "\n")
		if code != http.StatusOK || !strings.Contains(body, "#EXTINF:") {
			t.Logf("playlist %d after %s: %.100q", code, time.Since(started).Round(time.Millisecond), body)
			return ""
		}
		piece, err := address.Parse(lines[len(lines)-1])
		if err != nil {
			t.Fatal(err)
		}
		started = time.Now()
		if code, body := ask("GET", piece.String(), ""); code != http.StatusOK || len(body) == 0 {
			t.Logf("piece %s: %d after %s: %.100q", piece.Path, code, time.Since(started).Round(time.Millisecond), body)
			return ""
		}
		return piece.Path
	}
	seen := ""
	until(t, "the player has pieces", func() bool { seen = newest(); return seen != "" })

	for _, freeze := range database {
		freeze(true)
		defer freeze(false)
	}
	silent, fresh := time.Now(), 0
	until(t, "new pieces still come long into the silence", func() bool {
		time.Sleep(2 * time.Second) // a player between two lists
		if piece := newest(); piece != "" && piece != seen {
			seen = piece
			t.Logf("%s into the silence: %s", time.Since(silent).Round(time.Second), piece)
			if time.Since(silent) > 20*time.Second {
				fresh++
			}
		}
		if most, open := o.most.Load(), o.open.Load(); most != 1 || open != 1 {
			t.Fatalf("%s into the silence: %d connections to the provider, %d at once", time.Since(silent).Round(time.Second), open, most)
		}
		return fresh == 4
	})
}
