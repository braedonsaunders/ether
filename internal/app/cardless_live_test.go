package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

// homedOn is a channel ID that two servers without a card read on the first one.
func homedOn(name string, on, other *App) string {
	for n := 0; ; n++ {
		id := fmt.Sprintf("%s-%d", name, n)
		if livetv.ViewerRoute(id, on.cluster.Self().ID) < livetv.ViewerRoute(id, other.cluster.Self().ID) {
			return id
		}
	}
}

// oneLinePair is two servers without a video card that share an account with
// one provider line.
type oneLinePair struct {
	t       *testing.T
	pair    *serverPair
	channel string
	// channels are all of the source's, channel the first of them.
	channels []string
	viewer   *core.User
	leave    [2]func() // ends a server's Live TV placement

	// Connections to the provider's channel, of a lineStream account.
	open, most atomic.Int32
}

type lineOptions struct {
	pair  pairOptions
	lines string // the account's connections; "1" if empty
	// single saves the source as one plain sign-in, not as a pool of them.
	single bool
	// stream gives the channel as one endless connection, not as a list of pieces.
	stream bool
	// channels is how many the source has; one if zero.
	channels int
	// lineless makes channel one that was added by its address alone, which counts
	// against no provider's lines.
	lineless bool
	// films offers the source's films too.
	films bool
}

// answerEachOther gives the servers addresses at which they reach each other, with
// the gate for an absent database, as under App.Run. The setting is the cluster's,
// so each advertises both; only the server a question names answers it.
func (o *oneLinePair) answerEachOther() (doors []string) {
	t := o.t
	t.Helper()
	apps := o.pair.apps[:]
	for _, app := range apps {
		door := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { app.dbOutage.Serve(app.Handler(), w, r) }))
		t.Cleanup(door.Close)
		doors = append(doors, door.URL)
	}
	if err := apps[0].cfg.Update(func(c *config.Config) error { c.Plex.CustomURLs = doors; return nil }); err != nil {
		t.Fatal(err)
	}
	until(t, "each server knows where the others answer", func() bool {
		for n, app := range apps {
			others := app.placeServers.Load()
			if others == nil || len(*others) != len(apps)-1 {
				return false
			}
			for m, other := range apps {
				if m != n && !slices.ContainsFunc(*others, func(node cluster.Node) bool {
					return node.ID == other.cluster.Self().ID && slices.Contains(node.Addrs, doors[m])
				}) {
					return false
				}
			}
		}
		return true
	})
	return doors
}

func newOneLinePair(t *testing.T, o ...lineOptions) *oneLinePair {
	t.Helper()
	t.Setenv(cardlessEnv, "1")
	var options lineOptions
	if len(o) > 0 {
		options = o[0]
	}
	out := &oneLinePair{t: t}
	p := newServerPairWith(t, options.pair)
	ctx := t.Context()
	a, b := p.apps[0], p.apps[1]
	seconds, format := 4, "m3u8"
	if options.stream {
		seconds, format = 120, "ts"
	}
	media, err := exec.CommandContext(ctx, p.ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=24", "-f", "lavfi", "-i", "sine=frequency=440", "-t", strconv.Itoa(seconds), "-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	opening := time.Now()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/player_api.php" && r.URL.Query().Get("action") == "get_live_streams":
			streams := []string{`{"stream_id":1,"name":"News","stream_type":"live"}`}
			for n := 2; n <= options.channels; n++ {
				streams = append(streams, fmt.Sprintf(`{"stream_id":%d,"name":"News %d","stream_type":"live"}`, n, n))
			}
			fmt.Fprintf(w, "[%s]", strings.Join(streams, ","))
		case r.URL.Path == "/player_api.php" && r.URL.Query().Get("action") != "":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/player_api.php":
			fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active","max_connections":%q,"allowed_output_formats":[%q]},"server_info":{}}`, cmp.Or(options.lines, "1"), format)
		case r.URL.Path == "/xmltv.php":
			fmt.Fprint(w, `<?xml version="1.0"?><tv></tv>`)
		case strings.HasSuffix(r.URL.Path, ".ts"):
			w.Header().Set("Content-Type", "video/mp2t")
			if !options.stream {
				w.Write(media)
				return
			}
			for open := out.open.Add(1); ; {
				most := out.most.Load()
				if open <= most || out.most.CompareAndSwap(most, open) {
					break
				}
			}
			defer out.open.Add(-1)
			// Three seconds at once, then as fast as it plays.
			tick := len(media) / seconds / 10 / 188 * 188
			for at, n := 0, 30*tick; ; at, n = at+n, tick {
				if at+n > len(media) {
					at = 0
				}
				if _, err := w.Write(media[at : at+n]); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		default:
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			n := int(time.Since(opening) / (4 * time.Second))
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:4,\n/s%d.ts\n#EXTINF:4,\n/s%d.ts\n#EXTINF:4,\n/s%d.ts\n", n, n, n+1, n+2)
		}
	}))
	t.Cleanup(up.Close)
	var leave [2]func()
	for n, s := range p.apps {
		if err := s.cfg.Update(func(c *config.Config) error {
			c.LiveTV.DVR.MinFreeGB = -1 // the test's disk is small
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		leave[n] = s.startLiveTVPlacement(context.WithoutCancel(ctx))
		t.Cleanup(leave[n])
	}
	until(t, "live placement", func() bool {
		return a.liveTVWorkAllowed() && b.liveTVWorkAllowed() && a.playStore().Enabled() && b.playStore().Enabled()
	})
	if _, err := a.livetv.ImportSource(ctx, livetv.Source{ID: "limited", Name: "Limited", Auth: &livetv.SourceAuth{Type: "xtream", Server: up.URL, Username: "u", Password: "p"}, LoginPool: !options.single, TuneGapSeconds: -1, VOD: options.films}); err != nil {
		t.Fatal(err)
	}
	if options.lineless {
		if _, err := a.livetv.SaveChannel(ctx, livetv.Channel{Name: "Aerial", Number: "900", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/aerial.ts"}); err != nil {
			t.Fatal(err)
		}
	}
	b.livetv.LineupWritten(ctx)
	list, err := a.livetv.Channels(ctx)
	if options.lineless {
		out.channels = []string{""}
		list = slices.DeleteFunc(list, func(c livetv.Channel) bool {
			if c.Name != "Aerial" {
				return false
			}
			out.channels[0] = c.ID
			return true
		})
	}
	if err != nil || len(list) != max(options.channels, 1) {
		t.Fatal("expected the source's channels", len(list), err)
	}
	for _, c := range list {
		out.channels = append(out.channels, c.ID)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	until(t, "each server can call the other", func() bool {
		for n, s := range p.apps {
			nodes, err := s.cluster.Nodes(ctx)
			if err != nil || len(nodes) != 2 {
				return false
			}
			for _, node := range nodes {
				if node.ID == p.apps[1-n].cluster.Self().ID && (!liveRelayMember(node) || !s.livePortReady(node) || node.Caps.LiveTVRecorder == "") {
					return false
				}
			}
		}
		return true
	})
	out.pair, out.channel, out.viewer, out.leave = p, out.channels[0], viewer, leave
	return out
}

// home is the server the channel is read on when both are there.
func (o *oneLinePair) home() int {
	if livetv.ViewerRoute(o.channel, o.pair.apps[1].cluster.Self().ID) < livetv.ViewerRoute(o.channel, o.pair.apps[0].cluster.Self().ID) {
		return 1
	}
	return 0
}

// watch tunes the channel on one server for a device of its own, reads its
// list and returns how to stop it.
func (o *oneLinePair) watch(server int, device string) (stop func()) {
	t := o.t
	t.Helper()
	ctx := t.Context()
	s := surfaceLiveTV{app: o.pair.apps[server], surface: "plex"}
	info, err := s.TuneWithSession(ctx, o.viewer, o.channel, core.ClientCaps{ClientID: device}, device)
	if err != nil {
		t.Fatalf("%s on server %d: %v", device, server, err)
	}
	w := httptest.NewRecorder()
	s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, "GET", "/live/index.m3u8", nil), info.ID, o.viewer)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTINF:") {
		t.Fatalf("%s on server %d: playlist %d %.180s", device, server, w.Code, w.Body.String())
	}
	return func() {
		if err := s.Stop(context.WithoutCancel(ctx), info.ID, o.viewer); err != nil {
			t.Error(err)
		}
	}
}

func (o *oneLinePair) oneLine() {
	o.t.Helper()
	var lines int
	if err := o.pair.apps[0].db.QueryRowContext(o.t.Context(), "SELECT count(*) FROM livetv_login_slots").Scan(&lines); err != nil || lines != 1 {
		o.t.Fatalf("%d provider lines in use: %v", lines, err)
	}
}

// record asks for the channel to be recorded and wakes the given server first.
func (o *oneLinePair) record(first int) {
	t := o.t
	t.Helper()
	ctx := t.Context()
	job := dvr.Job{ID: "show", UserID: o.viewer.ID, Programme: dvr.Programme{ID: "show", ChannelID: o.channel, Title: "Evening News", Start: time.Now(), End: time.Now().Add(10 * time.Minute)}}
	if err := o.pair.apps[0].liveDVRLibrary.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	o.pair.apps[first].livetv.WakeRecorder()
}

func (o *oneLinePair) recorded() {
	t := o.t
	t.Helper()
	var last dvr.Job
	defer func() {
		if t.Failed() {
			t.Logf("recording: %s %q", last.Status, last.Reason)
		}
	}()
	until(t, "the recording has media", func() bool {
		j, err := o.pair.apps[0].liveDVRLibrary.store.Job(t.Context(), "show")
		last = j
		return err == nil && j.Status == dvr.JobRecording && j.RecordingID != ""
	})
}

// A viewer at the other door joins the channel that is already read, at once.
func TestCardlessChannelIsReadOnce(t *testing.T) {
	for first := range 2 {
		t.Run(fmt.Sprintf("first_on_%d", first), func(t *testing.T) {
			o := newOneLinePair(t)
			defer o.watch(first, "one")()
			defer o.watch(1-first, "two")()
			o.oneLine()
		})
	}
}

// Someone watches a channel and it is due to be recorded: the server that
// reads it records it, whichever server looks first.
func TestCardlessRecordingJoinsViewer(t *testing.T) {
	for server := range 2 {
		t.Run(fmt.Sprintf("viewer_on_%d", server), func(t *testing.T) {
			o := newOneLinePair(t)
			defer o.watch(server, "one")()
			reading := 0
			if len(o.pair.apps[1].livetv.ViewingSessions()) > 0 {
				reading = 1
			}
			o.record(1 - reading)
			o.recorded()
			o.oneLine()
		})
	}
}

// A recording runs; viewers at either door join it.
func TestCardlessViewerJoinsRecording(t *testing.T) {
	o := newOneLinePair(t)
	o.record(0)
	o.recorded()
	defer o.watch(0, "one")()
	defer o.watch(1, "two")()
	o.oneLine()
}

// A server that gives Live TV up has ended what it read, and says so: the
// server a viewer is on takes the channel on at once, while the other is still
// there. A plain 503 would be a fault, and faults are waited out.
func TestReleasedServerHandsItsChannelOn(t *testing.T) {
	o := newOneLinePair(t)
	ctx := t.Context()
	home := o.home()
	gone, stays := o.pair.apps[home], o.pair.apps[1-home]
	s := surfaceLiveTV{app: stays, surface: "plex"}
	info, err := s.TuneWithSession(ctx, o.viewer, o.channel, core.ClientCaps{ClientID: "tv"}, "tv")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.WithoutCancel(ctx), info.ID, o.viewer)
	read := func() {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, "GET", "/live/index.m3u8", nil), info.ID, o.viewer)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTINF:") {
			t.Fatalf("playlist %d %.180s", w.Code, w.Body.String())
		}
	}
	read()
	if len(gone.livetv.ViewingSessions()) != 1 || len(stays.livetv.ViewingSessions()) != 0 {
		t.Fatal("the channel is not read by the server it is at home on")
	}

	o.leave[home]()

	p, current := stays.routedPlay(info.ID)
	if p == nil {
		t.Fatal("no play to hand on")
	}
	if _, err := sendLiveTVWorker[bool](ctx, stays, "running", liveTVWorkRequest{ID: current}); !errors.Is(err, errLiveReleased) {
		t.Fatalf("the server that gave Live TV up answered: %v", err)
	}
	until(t, "the server that stays reads the channel", func() bool {
		read()
		return len(stays.livetv.ViewingSessions()) == 1
	})
	o.oneLine()
}

// A door goes on with its play of a channel only so long without the database,
// unless no server reaches it. A request that asked just before it knew that
// goes on when it does, not when its app gives up.
func TestDoorStopsAskingWhenNoServerHasTheDatabase(t *testing.T) {
	var freeze func(bool)
	o := newOneLinePair(t, lineOptions{pair: pairOptions{through: func(database string) string {
		return throughProxy(t, database, &freeze)
	}}})
	ctx := t.Context()
	home := o.home()
	door := o.pair.apps[1-home]
	s := surfaceLiveTV{app: door, surface: "plex"}
	info, err := s.TuneWithSession(ctx, o.viewer, o.channel, core.ClientCaps{ClientID: "tv"}, "tv")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := door.routedPlay(info.ID)
	if p == nil {
		t.Fatal("the door has no play")
	}
	record := p.snapshotRecord()

	freeze(true)
	defer freeze(false)
	until(t, "the door needs the database for its play", func() bool {
		return door.dbAvail.Down() && !door.playStore().Readable(ctx, record)
	})
	found := make(chan error, 1)
	go func() {
		kept, _, err := door.findLive(ctx, info.ID)
		if err == nil && kept != p {
			err = errors.New("another play")
		}
		found <- err
	}()
	until(t, "the request waits for the record", func() bool {
		stacks := make([]byte, 4<<20)
		for _, g := range strings.Split(string(stacks[:runtime.Stack(stacks, true)]), "\n\n") {
			if strings.Contains(g, "(*App).findLive") && strings.Contains(g, "(*PlayStore).Lookup") {
				return true
			}
		}
		return false
	})
	door.noteRound(&placeRound{asked: time.Now(), since: door.dbAvail.State().DownSince})
	until(t, "the door goes on with its play", func() bool {
		select {
		case err = <-found:
			return true
		default:
			return false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// throughProxy is address with a proxy in front that freeze cuts.
func throughProxy(t *testing.T, address string, freeze *func(bool)) string {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	u.Host, *freeze = freezableProxy(t, u.Host)
	return u.String()
}

// A server that is alive but cut off from the door keeps its line while it keeps
// its place, however long it says nothing. The door takes the channel on once
// that place has run out, and by then the other has closed its connection.
func TestCutOffServerIsTakenOverOnlyWithItsPlace(t *testing.T) {
	for name, single := range map[string]bool{"several sign-ins": false, "one sign-in": true} {
		t.Run(name, func(t *testing.T) {
			var database, link [2]func(bool)
			// The account has a second line free, so nothing but the rule keeps the
			// door from using it.
			o := newOneLinePair(t, lineOptions{lines: "2", single: single, stream: true, pair: pairOptions{apart: func(server int, address string) string {
				return throughProxy(t, address, &database[server])
			}}})
			ctx := t.Context()
			home := o.home()
			door := o.pair.apps[1-home]
			var private [2]string
			for n, s := range o.pair.apps {
				private[n] = throughProxy(t, s.deployment.getBoundInternalAddr(), &link[n])
				s.deployment.setBoundInternalAddr(private[n])
			}
			until(t, "each server calls the other through its proxy", func() bool {
				for n, s := range o.pair.apps {
					kept := s.members.Load()
					if kept == nil || !slices.ContainsFunc(kept.nodes, func(node cluster.Node) bool { return node.InternalAddress == private[1-n] && s.livePortReady(node) }) {
						return false
					}
				}
				return true
			})
			s := surfaceLiveTV{app: door, surface: "plex"}
			info, err := s.TuneWithSession(ctx, o.viewer, o.channel, core.ClientCaps{ClientID: "tv"}, "tv")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop(context.WithoutCancel(ctx), info.ID, o.viewer)
			// ask is a player that goes on asking, whatever it is told.
			ask := func() {
				w := httptest.NewRecorder()
				s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, "GET", "/live/index.m3u8", nil), info.ID, o.viewer)
				time.Sleep(200 * time.Millisecond)
			}
			p, _ := door.routedPlay(info.ID)
			if p == nil {
				t.Fatal("the door has no play")
			}
			until(t, "the door has a list from the server that reads", func() bool {
				ask()
				p.mu.Lock()
				defer p.mu.Unlock()
				return p.last != nil
			})
			if len(o.pair.apps[home].livetv.ViewingSessions()) != 1 || len(door.livetv.ViewingSessions()) != 0 {
				t.Fatal("the channel is not read by the server it is at home on")
			}
			place := func() (until int64) {
				if err := door.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(until_ms),0) FROM livetv_login_slots").Scan(&until); err != nil {
					t.Fatal(err)
				}
				return until
			}
			alone := func(when string) {
				t.Helper()
				if most := o.most.Load(); most != 1 {
					t.Fatalf("%s: %d connections to the provider at once", when, most)
				}
			}
			alone("before the cut")

			for _, cut := range link {
				cut(true)
				defer cut(false)
			}
			cutAt := place()
			until(t, "the server that is cut off keeps its place for longer than one is written for", func() bool {
				ask()
				alone("cut off from the door")
				return place() > cutAt+8000
			})
			if n := len(door.livetv.ViewingSessions()); n != 0 {
				t.Fatal("the door reads a channel whose server keeps its place")
			}

			database[home](true)
			defer database[home](false)
			until(t, "the door reads the channel", func() bool {
				ask()
				alone("cut off from the database too")
				return len(door.livetv.ViewingSessions()) == 1 && o.open.Load() == 1
			})
		})
	}
}

// A database that says nothing holds no request for a channel whose server
// answers: the place is looked up beside it.
func TestSilentDatabaseHoldsNoLiveRequest(t *testing.T) {
	for _, silent := range []string{"door", "reader", "both"} {
		t.Run(silent, func(t *testing.T) {
			var database [2]func(bool)
			o := newOneLinePair(t, lineOptions{pair: pairOptions{apart: func(server int, address string) string {
				return throughProxy(t, address, &database[server])
			}}})
			ctx := t.Context()
			home := o.home()
			door := o.pair.apps[1-home]
			s := surfaceLiveTV{app: door, surface: "plex"}
			info, err := s.TuneWithSession(ctx, o.viewer, o.channel, core.ClientCaps{ClientID: "tv"}, "tv")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop(context.WithoutCancel(ctx), info.ID, o.viewer)
			// The playlist as the front door hands it to the app: through the
			// gate that knows media, with the check Plex makes of every request.
			// The gate keeps that answer for a database that stops answering.
			serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !s.VisibleTo(r.Context(), o.viewer) {
					http.NotFound(w, r)
					return
				}
				s.ServePlaylist(w, r, info.ID, o.viewer)
			})
			ask := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				door.dbOutage.Serve(serve, w, httptest.NewRequestWithContext(ctx, "GET", "/livetv/sessions/"+info.ID+"/0/index.m3u8?X-Plex-Token=test-owner", nil))
				return w
			}
			p, _ := door.routedPlay(info.ID)
			if p == nil {
				t.Fatal("the door has no play")
			}
			until(t, "the door knows the place of the server that reads", func() bool {
				ask()
				p.mu.Lock()
				defer p.mu.Unlock()
				return p.holder != ""
			})

			if silent != "reader" {
				database[1-home](true)
				defer database[1-home](false)
			}
			if silent != "door" {
				database[home](true)
				defer database[home](false)
			}
			// From the first moment, before it knows of its database, the server
			// that reads answers for its channel in time.
			_, running := door.routedPlay(info.ID)
			if answered, lost := door.askLiveWorker(ctx, running); !answered || lost {
				t.Fatalf("right after the silence began: answered=%v lost=%v", answered, lost)
			}
			// Longer between two requests than the door goes without looking
			// at the place.
			time.Sleep(3100 * time.Millisecond)
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() { answered <- ask() }()
			var w *httptest.ResponseRecorder
			defer func() {
				if t.Failed() {
					stacks := make([]byte, 8<<20)
					for _, g := range strings.Split(string(stacks[:runtime.Stack(stacks, true)]), "\n\n") {
						if strings.Contains(g, "relayLiveTVMedia") || strings.Contains(g, "recoverLive") {
							t.Log(g)
						}
					}
				}
			}()
			until(t, "the request is answered", func() bool {
				select {
				case w = <-answered:
					return true
				default:
					return false
				}
			})
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTINF:") {
				t.Fatalf("playlist %d %.180s", w.Code, w.Body.String())
			}
			// The server that reads answers for its channel, with its database or not.
			_, current := door.routedPlay(info.ID)
			if answered, _ := door.askLiveWorker(ctx, current); !answered {
				t.Fatal("the server that reads gave no answer for its channel")
			}
			// One without its database stops reading by itself as its place runs
			// out, and may say so by now. One that has it goes on.
			if silent != "door" {
				return
			}
			lost := make(chan bool, 1)
			go func() { lost <- door.lostLiveWorker(ctx, p, current) }()
			until(t, "the server that reads is asked", func() bool {
				select {
				case got := <-lost:
					if got {
						t.Fatal("a server that answers is taken for lost")
					}
					return true
				default:
					return false
				}
			})
		})
	}
}

// With every database silent and both servers alive the channel goes on: the one
// that reads goes on publishing and the door goes on handing its pieces out, long
// after the places and the play's record would have run out.
func TestChannelGoesOnWithEveryDatabaseSilent(t *testing.T) {
	for name, single := range map[string]bool{"several sign-ins": false, "one sign-in": true} {
		t.Run(name, func(t *testing.T) {
			var database [2]func(bool)
			o := newOneLinePair(t, lineOptions{single: single, stream: true, pair: pairOptions{apart: func(server int, address string) string {
				return throughProxy(t, address, &database[server])
			}}})
			ctx := t.Context()
			o.answerEachOther()
			door := o.pair.apps[1-o.home()]
			s := surfaceLiveTV{app: door, surface: "plex"}
			info, err := s.TuneWithSession(ctx, o.viewer, o.channel, core.ClientCaps{ClientID: "tv"}, "tv")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop(context.WithoutCancel(ctx), info.ID, o.viewer)
			serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !s.VisibleTo(r.Context(), o.viewer) {
					http.NotFound(w, r)
					return
				}
				s.ServePlaylist(w, r, info.ID, o.viewer)
			})
			// newest is the last piece of the list a player gets, which it gives
			// up on after ten seconds, as Plex's apps do.
			newest := func() string {
				call, done := context.WithTimeout(ctx, 10*time.Second)
				defer done()
				w := httptest.NewRecorder()
				door.dbOutage.Serve(serve, w, httptest.NewRequestWithContext(call, "GET", "/livetv/sessions/"+info.ID+"/0/index.m3u8?X-Plex-Token=test-owner", nil))
				lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
				piece, _, _ := strings.Cut(lines[len(lines)-1], "?")
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "#EXTINF:") {
					t.Logf("playlist %d %.100q", w.Code, w.Body.String())
					return ""
				}
				return piece
			}
			until(t, "the door has a list", func() bool { return newest() != "" })

			for _, freeze := range database {
				freeze(true)
				defer freeze(false)
			}
			silent, seen, fresh := time.Now(), "", 0
			until(t, "new pieces still come long into the silence", func() bool {
				time.Sleep(4 * time.Second) // a player between two lists
				if piece := newest(); piece != "" && piece != seen {
					if seen = piece; time.Since(silent) > 20*time.Second {
						fresh++
					}
				}
				if most, open := o.most.Load(), o.open.Load(); most != 1 || open != 1 {
					t.Fatalf("%s into the silence: %d connections to the provider, %d at once", time.Since(silent).Round(time.Second), open, most)
				}
				return fresh == 4
			})
		})
	}
}
