package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
)

// newServerPair is a pair whose servers know each other's private address.
func newServerPair(t *testing.T) *serverPair {
	t.Helper()
	p := newServerPairWith(t, pairOptions{accept: true})
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		ready := 0
		for n, a := range p.apps {
			if _, _, ok := a.fullServerPeer(t.Context(), p.apps[1-n].cluster.Self().ID); ok {
				ready++
			}
		}
		if ready == 2 {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatal("the servers have no private connection to each other")
		}
	}
}

// idle waits until nothing plays on either server, as an app's stop asks for.
func (p *serverPair) idle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		var left []string
		for n, a := range p.apps {
			for _, s := range a.playback.Sessions() {
				left = append(left, fmt.Sprintf("%s on server %d", s.Client.Protocol, n))
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("still plays after the stop: %v", left)
			for _, a := range p.apps {
				for _, s := range a.playback.Sessions() {
					a.playback.Stop(s.ID)
				}
			}
			return
		}
	}
}

// stream follows a playlist down to its segments and reads the first three.
func (b *balancedApp) stream(playlist string) {
	b.t.Helper()
	for range 3 {
		base, err := url.Parse(playlist)
		if err != nil {
			b.t.Fatal(err)
		}
		var children []string
		master := false
		lines := bufio.NewScanner(strings.NewReader(string(b.call(http.MethodGet, playlist, ""))))
		for lines.Scan() {
			line := strings.TrimSpace(lines.Text())
			master = master || strings.HasPrefix(line, "#EXT-X-STREAM-INF")
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			child, err := base.Parse(line)
			if err != nil {
				b.t.Fatal(err)
			}
			children = append(children, child.RequestURI())
		}
		if len(children) == 0 {
			b.t.Errorf("%s has nothing to play", base.Path)
			return
		}
		if master {
			playlist = children[0]
			continue
		}
		for _, segment := range children[:min(3, len(children))] {
			if len(b.call(http.MethodGet, segment, "")) == 0 {
				b.t.Error("empty segment")
			}
		}
		return
	}
}

// An app behind a balancer without affinity asks another server with every
// request. The playback lives on one of them.
func TestPlaybackGoesOnWhicheverServerIsAsked(t *testing.T) {
	pair := newServerPair(t)
	ctx := t.Context()
	a := pair.apps[0]
	guid := ids.RatingKeyGUID(pair.title.Key)
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	part := func(app *balancedApp, path string) {
		t.Helper()
		got := app.call(http.MethodGet, path, "", "Range", "bytes=1000-1999")
		if string(got) != string(pair.media[1000:2000]) {
			app.t.Errorf("range: %d bytes, not the film's", len(got))
		}
	}
	for first := range 2 {
		for _, hls := range []bool{false, true} {
			kind := map[bool]string{false: "file", true: "conversion"}[hls]
			t.Run(fmt.Sprintf("vela %s opened on %d", kind, first), func(t *testing.T) {
				device := fmt.Sprintf("vela-%s-%d", kind, first)
				token, err := grants.Issue(ctx, pair.owner, nil, "vela", core.Device{ID: device})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := grants.IssueRefresh(ctx, "vela", token, core.Device{ID: device}); err != nil {
					t.Fatal(err)
				}
				app := &balancedApp{t: t, pair: pair, next: first, header: http.Header{"Authorization": {"Bearer " + token}, "X-Vela-Device-Id": {device}}}
				caps := `"maxWidth":1920,"maxHeight":1080,"containers":["mp4"]`
				if hls {
					caps = `"maxWidth":160,"maxHeight":120`
				}
				var plan struct {
					SessionID string
					Paths     []struct{ URL, Transport string }
				}
				raw := app.call(http.MethodPost, "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"start-%s","titleId":%q,"client":{"device":{"id":%q},%s,"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true}}`, device, guid, device, caps))
				if err := json.Unmarshal(raw, &plan); err != nil || len(plan.Paths) == 0 || plan.Paths[0].Transport == "hls" != hls {
					t.Fatalf("no plan: %s", raw)
				}
				session := "/vela/v0/sessions/" + plan.SessionID
				watch, cancel := context.WithCancel(ctx)
				defer cancel()
				events := app.request(watch, http.MethodGet, session+"/events", "")
				defer events.Body.Close()
				if events.StatusCode != http.StatusOK {
					t.Errorf("events: %d", events.StatusCode)
				}
				if hls {
					app.stream(plan.Paths[0].URL)
				} else {
					part(app, plan.Paths[0].URL)
					part(app, plan.Paths[0].URL)
				}
				for i, command := range []string{"pause", "resume"} {
					app.call(http.MethodGet, session, "")
					app.call(http.MethodPost, session+"/commands", fmt.Sprintf(`{"idempotencyKey":"%s-%s","kind":%q,"sourceGeneration":1,"seekGeneration":1}`, device, command, command))
					app.next += i // the other server the second time
				}
				app.call(http.MethodPost, session+"/commands", fmt.Sprintf(`{"idempotencyKey":"%s-stop","kind":"stop","sourceGeneration":1,"seekGeneration":1}`, device))
				pair.idle(t)
			})
			for _, protocol := range []frontend.Protocol{"jellyfin", "emby"} {
				t.Run(fmt.Sprintf("%s %s opened on %d", protocol, kind, first), func(t *testing.T) {
					device := fmt.Sprintf("%s-%s-%d", protocol, kind, first)
					token, err := grants.Issue(ctx, pair.owner, nil, string(protocol), core.Device{ID: device})
					if err != nil {
						t.Fatal(err)
					}
					app := &balancedApp{t: t, pair: pair, next: first, header: http.Header{"Authorization": {fmt.Sprintf(`MediaBrowser Client="TV", DeviceId=%q, Token=%q`, device, token)}}}
					var plan struct {
						PlaySessionID string
						MediaSources  []struct{ ID, TranscodingURL string }
					}
					raw := app.call(http.MethodPost, "/"+string(protocol)+"/Items/"+guid+"/PlaybackInfo", fmt.Sprintf(`{"IsPlayback":true,"EnableDirectPlay":%t,"EnableDirectStream":%t,"EnableTranscoding":true}`, !hls, !hls))
					if err := json.Unmarshal(raw, &plan); err != nil || len(plan.MediaSources) == 0 {
						t.Fatalf("no plan: %s", raw)
					}
					report := func(paused bool) {
						app.call(http.MethodPost, "/"+string(protocol)+"/Sessions/Playing/Progress", fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q,"PositionTicks":50000000,"IsPaused":%t}`, guid, plan.PlaySessionID, paused))
					}
					report(false)
					if hls {
						app.stream("/" + string(protocol) + plan.MediaSources[0].TranscodingURL)
					} else {
						file := "/" + string(protocol) + "/Videos/" + guid + "/stream?static=true&mediaSourceId=" + plan.MediaSources[0].ID + "&PlaySessionId=" + plan.PlaySessionID
						part(app, file)
						part(app, file)
					}
					report(true)
					report(false)
					app.call(http.MethodPost, "/"+string(protocol)+"/Sessions/Playing/Stopped", fmt.Sprintf(`{"ItemId":%q,"PlaySessionId":%q,"PositionTicks":50000000}`, guid, plan.PlaySessionID))
					pair.idle(t)
				})
			}
			t.Run(fmt.Sprintf("silo %s opened on %d", kind, first), func(t *testing.T) {
				device := fmt.Sprintf("silo-%s-%d", kind, first)
				token, err := grants.Issue(ctx, pair.owner, nil, "silo", core.Device{ID: device})
				if err != nil {
					t.Fatal(err)
				}
				app := &balancedApp{t: t, pair: pair, next: first, header: http.Header{"Authorization": {"Bearer " + token}, "X-Silo-Device-Id": {device}, "X-Silo-Client": {"tv"}}}
				var server struct {
					Installation string `json:"installation_id"`
				}
				var item struct {
					Versions []struct {
						FileID string `json:"file_id"`
					}
				}
				if raw := app.call(http.MethodGet, "/silo/api/v2/playback/capabilities", ""); json.Unmarshal(raw, &server) != nil || server.Installation == "" {
					t.Fatalf("capabilities: %s", raw)
				}
				if raw := app.call(http.MethodGet, "/silo/api/v2/catalog/items/"+guid, ""); json.Unmarshal(raw, &item) != nil || len(item.Versions) == 0 {
					t.Fatalf("no file: %s", raw)
				}
				caps := `"codecs_video":["h264"],"codecs_audio":["aac"],"containers":["mp4"]`
				if hls {
					caps = `"codecs_video":["h264"],"codecs_audio":["aac"],"containers":["mpegts"],"max_resolution":"144p"`
				}
				var start struct {
					Plan struct {
						SessionID string `json:"session_id"`
						Stream    struct{ URL, Kind string }
					} `json:"playback_plan"`
					SessionID string `json:"session_id"`
				}
				raw := app.call(http.MethodPost, "/silo/api/v2/playback/start", fmt.Sprintf(`{"protocol_version":3,"file_id":%q,"profile_id":"%d","installation_id":%q,"playback_attempt_id":%q,"client_capabilities":{%s}}`, item.Versions[0].FileID, pair.owner, server.Installation, device, caps))
				if err := json.Unmarshal(raw, &start); err != nil || start.Plan.Stream.URL == "" {
					t.Fatalf("no plan: %s", raw)
				}
				if hls {
					app.stream("/silo" + start.Plan.Stream.URL)
				} else {
					part(app, "/silo"+start.Plan.Stream.URL)
					part(app, "/silo"+start.Plan.Stream.URL)
				}
				for sequence := range 2 {
					app.call(http.MethodPost, "/silo/api/v2/playback/"+start.SessionID+"/progress", fmt.Sprintf(`{"installation_id":%q,"sequence":%d,"position":%d,"is_paused":false}`, server.Installation, sequence+1, sequence+1))
				}
				// The control connection, from the server that does not play.
				app.next = 1 - first
				var ticket struct{ Ticket, Protocol string }
				control := "/silo/api/v2/playback/sessions/" + start.SessionID + "/control/ws"
				if raw := app.call(http.MethodPost, control+"-ticket", fmt.Sprintf(`{"installation_id":%q}`, server.Installation)); json.Unmarshal(raw, &ticket) != nil || ticket.Ticket == "" {
					t.Fatalf("no ticket: %s", raw)
				}
				dial, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				socket, _, err := websocket.Dial(dial, "ws"+strings.TrimPrefix(pair.urls[1-first], "http")+control, &websocket.DialOptions{Subprotocols: []string{ticket.Protocol, "silo.ticket." + ticket.Ticket}})
				if err != nil {
					t.Fatalf("control connection: %v", err)
				}
				defer socket.CloseNow()
				if err := socket.Write(dial, websocket.MessageText, []byte(`{"type":"hello","session_id":"`+start.SessionID+`","client":{"name":"TV","version":"1"},"capabilities":{"commands":["seek"]}}`)); err != nil {
					t.Fatal(err)
				}
				if err := pair.apps[first].frontends.broker.Command(ctx, &core.Viewer{ID: pair.owner}, start.SessionID, frontend.Command{Kind: frontend.CommandSeek, Position: 7 * time.Second}); err != nil {
					t.Fatal(err)
				}
				if _, data, err := socket.Read(dial); err != nil || !strings.Contains(string(data), `"position_seconds":7`) {
					t.Errorf("command: %s %v", data, err)
				}
				app.call(http.MethodDelete, "/silo/api/v2/playback/"+start.SessionID, fmt.Sprintf(`{"installation_id":%q,"stop_id":"stop"}`, server.Installation))
				pair.idle(t)
			})
			t.Run(fmt.Sprintf("plex %s opened on %d", kind, first), func(t *testing.T) {
				device := fmt.Sprintf("plex-%s-%d", kind, first)
				app := &balancedApp{t: t, pair: pair, next: first, header: http.Header{"X-Plex-Token": {"test-owner"}, "X-Plex-Client-Identifier": {device}, "X-Plex-Session-Identifier": {device + "-player"}, "Accept": {"application/json"}}}
				key := pair.title.Key.String()
				if hls {
					query := "?path=/library/metadata/" + key + "&session=" + device + "&directPlay=0&directStream=0&protocol=hls"
					app.call(http.MethodGet, "/video/:/transcode/universal/decision"+query, "")
					app.stream("/video/:/transcode/universal/start.m3u8" + query)
				} else {
					var page struct {
						MediaContainer struct {
							Metadata []struct {
								Media []struct{ Part []struct{ Key string } }
							}
						}
					}
					raw := app.call(http.MethodGet, "/library/metadata/"+key, "")
					if err := json.Unmarshal(raw, &page); err != nil || len(page.MediaContainer.Metadata) == 0 || len(page.MediaContainer.Metadata[0].Media) == 0 {
						t.Fatalf("no part: %.300s", raw)
					}
					file := page.MediaContainer.Metadata[0].Media[0].Part[0].Key
					part(app, file)
					part(app, file)
				}
				for _, state := range []string{"paused", "playing", "paused"} {
					app.call(http.MethodGet, "/:/timeline?ratingKey="+key+"&key=/library/metadata/"+key+"&state="+state+"&time=5000&duration=65000&session="+device, "")
				}
				if hls {
					app.call(http.MethodGet, "/video/:/transcode/universal/stop?session="+device, "")
				}
				app.call(http.MethodGet, "/:/timeline?ratingKey="+key+"&key=/library/metadata/"+key+"&state=stopped&time=5000&duration=65000&session="+device, "")
				pair.idle(t)
			})
		}
	}
}

// The server that holds a playback decides who may have it. Asking another
// server must never give more than asking that one.
func TestAnotherServerNeverLetsAStrangerIntoAPlayback(t *testing.T) {
	pair := newServerPair(t)
	ctx := t.Context()
	a := pair.apps[0]
	guid := ids.RatingKeyGUID(pair.title.Key)
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := local.CreateViewer(ctx, "stranger", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	for _, server := range pair.apps {
		if err := server.users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
	}
	token := func(viewer int64, protocol, device string) string {
		t.Helper()
		token, err := grants.Issue(ctx, viewer, nil, protocol, core.Device{ID: device})
		if err != nil {
			t.Fatal(err)
		}
		if protocol == "vela" {
			if _, err := grants.IssueRefresh(ctx, protocol, token, core.Device{ID: device}); err != nil {
				t.Fatal(err)
			}
		}
		return token
	}
	open := func(header http.Header, method, path, body string) []byte {
		t.Helper()
		return (&balancedApp{t: t, pair: pair, header: header}).call(method, path, body)
	}
	vela := func(token, device string) http.Header {
		return http.Header{"Authorization": {"Bearer " + token}, "X-Vela-Device-Id": {device}}
	}
	jellyfin := func(token, device string) http.Header {
		return http.Header{"Authorization": {fmt.Sprintf(`MediaBrowser Client="TV", DeviceId=%q, Token=%q`, device, token)}}
	}
	silo := func(token, device string) http.Header {
		return http.Header{"Authorization": {"Bearer " + token}, "X-Silo-Device-Id": {device}, "X-Silo-Client": {"tv"}}
	}
	plex := func(token, device string) http.Header {
		return http.Header{"X-Plex-Token": {token}, "X-Plex-Client-Identifier": {device}, "X-Plex-Session-Identifier": {device + "-player"}, "Accept": {"application/json"}}
	}

	type request struct{ method, path, body string }
	type playback struct {
		app      string
		id       string
		header   func(token, device string) http.Header
		requests []request
	}
	var plays []playback

	var velaPlan struct {
		SessionID string
		Paths     []struct{ URL string }
	}
	own := vela(token(pair.owner, "vela", "vela-own"), "vela-own")
	raw := open(own, http.MethodPost, "/vela/v0/playback", fmt.Sprintf(`{"idempotencyKey":"own","titleId":%q,"client":{"device":{"id":"vela-own"},"maxWidth":1920,"maxHeight":1080,"containers":["mp4"],"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true}}`, guid))
	if err := json.Unmarshal(raw, &velaPlan); err != nil || len(velaPlan.Paths) == 0 {
		t.Fatalf("no plan: %s", raw)
	}
	session := "/vela/v0/sessions/" + velaPlan.SessionID
	plays = append(plays, playback{"vela", velaPlan.SessionID, vela, []request{
		{http.MethodGet, session, ""},
		{http.MethodGet, session + "/events", ""},
		{http.MethodPost, session + "/commands", `{"idempotencyKey":"foreign","kind":"stop","sourceGeneration":1,"seekGeneration":1}`},
		{http.MethodGet, "/sessions/media/" + velaPlan.SessionID + "/guessed/file", ""},
	}})

	var jellyfinPlan struct {
		PlaySessionID string
		MediaSources  []struct{ ID string }
	}
	raw = open(jellyfin(token(pair.owner, "jellyfin", "jellyfin-own"), "jellyfin-own"), http.MethodPost, "/jellyfin/Items/"+guid+"/PlaybackInfo", `{"IsPlayback":true,"EnableDirectPlay":true,"EnableDirectStream":true,"EnableTranscoding":true}`)
	if err := json.Unmarshal(raw, &jellyfinPlan); err != nil || len(jellyfinPlan.MediaSources) == 0 {
		t.Fatalf("no plan: %s", raw)
	}
	plays = append(plays, playback{"jellyfin", jellyfinPlan.PlaySessionID, jellyfin, []request{
		{http.MethodGet, "/jellyfin/Videos/" + guid + "/stream?static=true&mediaSourceId=" + jellyfinPlan.MediaSources[0].ID + "&PlaySessionId=" + jellyfinPlan.PlaySessionID, ""},
		{http.MethodGet, "/jellyfin/sessions/media/" + jellyfinPlan.PlaySessionID + "/guessed/file", ""},
	}})

	siloOwn := silo(token(pair.owner, "silo", "silo-own"), "silo-own")
	var server struct {
		Installation string `json:"installation_id"`
	}
	var item struct {
		Versions []struct {
			FileID string `json:"file_id"`
		}
	}
	if raw := open(siloOwn, http.MethodGet, "/silo/api/v2/playback/capabilities", ""); json.Unmarshal(raw, &server) != nil {
		t.Fatalf("capabilities: %s", raw)
	}
	if raw := open(siloOwn, http.MethodGet, "/silo/api/v2/catalog/items/"+guid, ""); json.Unmarshal(raw, &item) != nil || len(item.Versions) == 0 {
		t.Fatalf("no file: %s", raw)
	}
	var siloPlan struct {
		SessionID string `json:"session_id"`
	}
	raw = open(siloOwn, http.MethodPost, "/silo/api/v2/playback/start", fmt.Sprintf(`{"protocol_version":3,"file_id":%q,"profile_id":"%d","installation_id":%q,"playback_attempt_id":"own","client_capabilities":{"codecs_video":["h264"],"codecs_audio":["aac"],"containers":["mp4"]}}`, item.Versions[0].FileID, pair.owner, server.Installation))
	if err := json.Unmarshal(raw, &siloPlan); err != nil || siloPlan.SessionID == "" {
		t.Fatalf("no plan: %s", raw)
	}
	plays = append(plays, playback{"silo", siloPlan.SessionID, silo, []request{
		{http.MethodGet, "/silo/api/v2/stream/" + siloPlan.SessionID, ""},
		{http.MethodPost, "/silo/api/v2/playback/" + siloPlan.SessionID + "/progress", fmt.Sprintf(`{"installation_id":%q,"sequence":9,"position":9,"is_paused":false}`, server.Installation)},
		{http.MethodDelete, "/silo/api/v2/playback/" + siloPlan.SessionID, fmt.Sprintf(`{"installation_id":%q,"stop_id":"foreign"}`, server.Installation)},
		{http.MethodPost, "/silo/api/v2/playback/sessions/" + siloPlan.SessionID + "/control/ws-ticket", fmt.Sprintf(`{"installation_id":%q}`, server.Installation)},
	}})

	plexOwn := plex("test-owner", "plex-own")
	query := "?path=/library/metadata/" + pair.title.Key.String() + "&session=plex-own&directPlay=0&directStream=0&protocol=hls"
	open(plexOwn, http.MethodGet, "/video/:/transcode/universal/decision"+query, "")
	open(plexOwn, http.MethodGet, "/video/:/transcode/universal/start.m3u8"+query, "")
	plays = append(plays, playback{"plex", "plex-own", plex, []request{
		{http.MethodGet, "/video/:/transcode/universal/session/plex-own/base/index.m3u8", ""},
		{http.MethodGet, "/video/:/transcode/universal/session/plex-own/base/00000.ts", ""},
		{http.MethodGet, "/video/:/transcode/universal/ping?session=plex-own", ""},
	}})

	ask := func(server int, header http.Header, r request, extra ...string) (int, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		resp := (&balancedApp{t: t, pair: pair, header: header, next: server}).request(ctx, r.method, r.path, r.body, extra...)
		defer resp.Body.Close()
		if resp.StatusCode < 300 {
			return resp.StatusCode, "" // an open stream has no end to read to
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}
	for _, play := range plays {
		for _, who := range []struct{ name, token, device string }{
			{"nobody", "", play.app + "-own"},
			{"a wrong sign-in", "wrong", play.app + "-own"},
			{"another viewer", token(stranger, play.app, play.app+"-stranger"), play.app + "-stranger"},
			{"another viewer who names this device", token(stranger, play.app, play.app+"-stranger"), play.app + "-own"},
		} {
			for _, r := range play.requests {
				route, _, _ := strings.Cut(r.path, "?")
				header := play.header(who.token, who.device)
				want, wantBody := ask(0, header, r)
				got, gotBody := ask(1, header, r)
				if want < 400 {
					t.Errorf("%s: %s gets %s %s from the server that plays: %d", play.app, who.name, r.method, route, want)
				}
				if got < 400 {
					t.Errorf("%s: %s gets %s %s from the other server: %d", play.app, who.name, r.method, route, got)
				}
				if got != want || gotBody != wantBody {
					t.Errorf("%s: %s %s for %s: %d %.120q from the other server, %d %.120q from the one that plays", play.app, r.method, route, who.name, got, gotBody, want, wantBody)
				}
			}
		}
	}

	state := request{http.MethodGet, session, ""}
	if code, body := ask(1, own, state); code != http.StatusOK {
		t.Fatalf("the viewer's own app, after all that: %d %s", code, body)
	}
	// What the servers tell each other means nothing when an app says it.
	for _, forged := range [][]string{
		{"X-Ether-Delivery-Origin", `{"RemoteAddr":"127.0.0.1:1","Host":"localhost","Scheme":"http"}`},
		{"X-Ether-Delivery-URI", "/vela/v0/bootstrap"},
		{"X-Ether-Session-Protocol", "plex"},
	} {
		if code, _ := ask(1, vela("wrong", "vela-own"), state, forged...); code != http.StatusUnauthorized {
			t.Errorf("a wrong sign-in with a forged %s: %d", forged[0], code)
		}
	}
	for n := range pair.urls {
		code, body := ask(n, own, request{http.MethodGet, sessionRequestPath, ""}, "X-Ether-Delivery-Hop", "1", "X-Ether-Delivery-URI", session, "X-Ether-Session-Protocol", "vela", "X-Ether-Delivery-Origin", `{"RemoteAddr":"127.0.0.1:1","Host":"localhost","Scheme":"http"}`)
		if code < 400 {
			t.Errorf("server %d takes a carried request from an app: %d %.200s", n, code, body)
		}
	}

	// One app's address does not lead to another app's playbacks. Emby may have a
	// port of its own that is closed to the outside.
	embyOwn := jellyfin(token(pair.owner, "emby", "emby-own"), "emby-own")
	var embyPlan struct{ PlaySessionID string }
	raw = open(embyOwn, http.MethodPost, "/emby/Items/"+guid+"/PlaybackInfo", `{"IsPlayback":true,"EnableDirectPlay":true,"EnableDirectStream":true,"EnableTranscoding":true}`)
	if err := json.Unmarshal(raw, &embyPlan); err != nil || embyPlan.PlaySessionID == "" {
		t.Fatalf("no plan: %s", raw)
	}
	for _, path := range []string{"/jellyfin/sessions/media/" + embyPlan.PlaySessionID + "/guessed/file", "/sessions/media/" + embyPlan.PlaySessionID + "/guessed/file"} {
		if code, body := ask(1, embyOwn, request{http.MethodGet, path, ""}); code != http.StatusNotFound {
			t.Errorf("Emby's playback at %s: %d %s", path, code, body)
		}
	}
	if handled, err := pair.apps[1].frontends.broker.ForwardSession(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/jellyfin/x", nil), embyPlan.PlaySessionID, "jellyfin"); handled || err != nil {
		t.Errorf("Jellyfin hands on Emby's playback: %t %v", handled, err)
	}

	// Requests that are handed on last as long as a film. One playback can't take
	// all of them, and all together leave room for what else the servers say.
	var ends []func()
	take := func(session string) bool {
		end, ok := a.carried.begin(session)
		if ok {
			ends = append(ends, end)
		}
		return ok
	}
	for range carriedPerSession {
		take(velaPlan.SessionID)
	}
	if code, body := ask(1, own, state); code != http.StatusServiceUnavailable || !strings.Contains(body, frontend.SessionServerGoneCode) {
		t.Errorf("one playback over its limit: %d %s", code, body)
	}
	for n := 0; take(fmt.Sprint("other-", n)); n++ {
	}
	if len(ends) != carriedRequests {
		t.Errorf("%d requests handed on, want %d", len(ends), carriedRequests)
	}
	private := httptest.NewRecorder()
	if !pair.apps[1].forwardVelaDownload(private, httptest.NewRequest(http.MethodGet, "/vela/v0/download/pd-none", nil), a.cluster.Self().ID) {
		t.Error("nothing else gets through the private connection when that limit is reached")
	}
	for _, end := range ends {
		end()
	}
	if code, body := ask(1, own, state); code != http.StatusOK {
		t.Errorf("after the others have ended: %d %s", code, body)
	}

	// A playback that nobody has, and one whose server is gone.
	if code, body := ask(1, own, request{http.MethodGet, "/vela/v0/sessions/NOBODYHASTHISNOBODYHASTHIS", ""}); code != http.StatusNotFound || !strings.Contains(body, "session_not_found") {
		t.Errorf("a playback that nobody has: %d %s", code, body)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE plex_sessions SET node_id='gone' WHERE id=?`, velaPlan.SessionID); err != nil {
		t.Fatal(err)
	}
	// The table naming a server that is gone moves nothing: the play's own
	// record says who has it. Its viewer is still answered by that server, and
	// nobody else is.
	if code, body := ask(1, own, state); code != http.StatusOK {
		t.Errorf("the viewer's own app, with a gone server in the table: %d %s", code, body)
	}
	for _, header := range []http.Header{vela("wrong", "vela-own"), vela(token(stranger, "vela", "vela-later"), "vela-own")} {
		for _, r := range plays[0].requests {
			if code, body := ask(1, header, r); code < 400 {
				route, _, _ := strings.Cut(r.path, "?")
				t.Errorf("a stranger gets %s %s with a gone server in the table: %d %s", r.method, route, code, body)
			}
		}
	}
	if !a.frontends.broker.HasBinding(velaPlan.SessionID) || pair.apps[1].frontends.broker.HasBinding(velaPlan.SessionID) {
		t.Error("the play left the server that has it")
	}
	// The table names a server that doesn't have it: one hop, and an end.
	if _, err := a.db.ExecContext(ctx, `UPDATE plex_sessions SET node_id=? WHERE id=?`, pair.apps[1].cluster.Self().ID, siloPlan.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plex_sessions(id,node_id,user_id,session_key,data,updated_at,protocol,surface,device_id,active,broker_managed) VALUES('LOSTLOSTLOSTLOSTLOSTLOST22',?,?,991,'{}',?,'vela','vela','lost',1,1)`, pair.apps[0].cluster.Self().ID, pair.owner, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if code, body := ask(1, own, request{http.MethodGet, "/vela/v0/sessions/LOSTLOSTLOSTLOSTLOSTLOST22", ""}); code != http.StatusNotFound {
		t.Errorf("a playback that its server has lost: %d %s", code, body)
	}
	for _, server := range pair.apps {
		for _, s := range server.playback.Sessions() {
			server.playback.Stop(s.ID)
		}
	}
}

type heldAnswer struct {
	*httptest.ResponseRecorder
	relayed bool
}

func (w *heldAnswer) Relayed() { w.relayed = true }

// A writer hears of another server's answer only when that answer goes out.
// One that is refused or never comes leaves this server to serve the play, and
// its writers to treat the answer as their own.
func TestOnlyAnAnswerThatGoesOutCountsAsRelayed(t *testing.T) {
	pair := newServerPair(t)
	ctx := t.Context()
	a, b := pair.apps[0], pair.apps[1]
	const session = "one-play"
	forward := func() (bool, error) {
		w := &heldAnswer{ResponseRecorder: httptest.NewRecorder()}
		err := b.forwardSessionRequest(w, httptest.NewRequest(http.MethodGet, "/jellyfin/System/Info/Public", nil), a.cluster.Self().ID, session, "jellyfin")
		return w.relayed, err
	}
	if relayed, err := forward(); !relayed || err != nil {
		t.Fatalf("an answer: relayed %t, %v", relayed, err)
	}
	var ends []func()
	for range carriedPerSession {
		end, ok := a.carried.begin(session)
		if !ok {
			t.Fatal("refused below the limit")
		}
		ends = append(ends, end)
	}
	if relayed, err := forward(); relayed || err == nil {
		t.Errorf("a refusal: relayed %t, %v", relayed, err)
	}
	for _, end := range ends {
		end()
	}
	if _, err := b.db.ExecContext(ctx, "UPDATE cluster_nodes SET internal_address='https://127.0.0.1:1' WHERE id=?", a.cluster.Self().ID); err != nil {
		t.Fatal(err)
	}
	b.members.Store(nil)
	if relayed, err := forward(); relayed || err == nil {
		t.Errorf("no answer: relayed %t, %v", relayed, err)
	}
}
