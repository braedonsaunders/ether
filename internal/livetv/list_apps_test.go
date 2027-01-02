package livetv

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
)

// listServer is Ether as an app for lists sees it: the links of an M3U list or an Xtream
// sign-in, the broker behind them, and Live TV.
type listServer struct {
	*httptest.Server
	t        *testing.T
	s        *Service
	broker   *sessions.Broker
	protocol core.Protocol
	links    frontend.LazyStreams
	from     atomic.Pointer[netip.Addr] // where the televisions are; nil at home
}

type listGrants struct{ protocol core.Protocol }

func (g listGrants) GrantReference(context.Context, string, string) (string, *core.Viewer, error) {
	return "grant", &core.Viewer{ID: 1}, nil
}
func (g listGrants) ValidateGrantReference(context.Context, string, string, int64) error { return nil }

type listLive struct{ s *Service }

func (listLive) Allowed(context.Context, *core.Viewer, string) error { return nil }
func (l listLive) Tune(ctx context.Context, u *core.Viewer, id string, caps core.ClientCaps, _ string) (string, error) {
	info, err := l.s.Tune(ctx, u, id, caps)
	return info.ID, err
}
func (l listLive) Stop(ctx context.Context, u *core.Viewer, id string) error {
	return l.s.Stop(ctx, id, u)
}
func (l listLive) Running(id string) bool { return l.s.Running(id) }
func (l listLive) OpenFilm(ctx context.Context, u *core.Viewer, caps core.ClientCaps, open func(context.Context) error) error {
	return l.s.OpenFilm(ctx, u, caps, open)
}
func (l listLive) Serve(w http.ResponseWriter, r *http.Request, u *core.Viewer, id, tail, base string) {
	var n int
	if tail == "stream.ts" {
		if !l.s.ServeContinuous(w, r, id, u) {
			http.Error(w, "not one stream", http.StatusTemporaryRedirect)
		}
	} else if _, err := fmt.Sscanf(tail, "relay/%d", &n); err == nil {
		l.s.ServeRelaySegment(w, r, id, n, u)
	} else {
		list := httptest.NewRecorder()
		l.s.ServePlaylist(list, r, id, u)
		for name, values := range list.Header() {
			w.Header()[name] = values
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(list.Code)
		_, _ = w.Write(bytes.ReplaceAll(list.Body.Bytes(), []byte("/livetv/sessions/"+id+"/0/"), []byte(base)))
	}
}

type noFilms struct{ core.Playback }

func (noFilms) Sessions() []*core.PlaySession            { return nil }
func (noFilms) Session(string) (*core.PlaySession, bool) { return nil, false }

type noProgress struct{ sessions.ProgressWriter }

// newListServer gives viewer 1 a limit, and an Xtream sign-in one of its own.
func newListServer(t *testing.T, o Options, p *strictProvider, protocol core.Protocol, known, limit, login int) *listServer {
	t.Helper()
	l := &listServer{t: t, protocol: protocol}
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,username,title,active,created_at,updated_at,stream_limit) VALUES(1,'viewer','Viewer',1,0,0,?)`, limit); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires,xtream_stream_limit) VALUES('grant',1,?,'list','','','',0,0,?,?)`, string(protocol), time.Now().Add(time.Hour).UnixMilli(), login); err != nil {
		t.Fatal(err)
	}
	o.StreamLimit = func(*core.User) int { return limit }
	o.SessionExpired = func(id string) { go l.broker.CleanupStoppedLive(context.Background(), id) }
	l.s = strictService(t, o, p, known, false)
	viewer := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id, Username: "viewer"}, nil
	}
	events := sessions.NewEventBus(nil, viewer)
	t.Cleanup(events.Close)
	var err error
	l.broker, err = sessions.NewBroker(sessions.BrokerDeps{DB: db, SurfacePolicy: func(core.Protocol) core.SessionPolicy { return core.SessionPolicy{} },
		Live: listLive{l.s}, Events: events, Playback: noFilms{}, Progress: noProgress{}, ActiveViewer: viewer, Now: time.Now,
		CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 },
		StreamLimit: func(*core.Viewer) int { return limit },
		OnTimeline:  func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
			return nil, core.ErrNotFound
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.broker.Close(context.Background()) })
	if l.links, err = sessions.NewLazyStreams(db, l.broker, protocol, listGrants{protocol}, time.Hour, func(*http.Request) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if err := sessions.EnableStatelessLazyLinks(l.links, []byte("a key for the links of this test")); err != nil {
		t.Fatal(err)
	}
	l.links.(interface {
		SetClientIP(func(*http.Request) (netip.Addr, bool), func(netip.Addr) bool)
	}).SetClientIP(func(r *http.Request) (netip.Addr, bool) {
		if ip := l.from.Load(); ip != nil {
			return *ip, true
		}
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		ip, err := netip.ParseAddr(host)
		return ip, err == nil
	}, func(netip.Addr) bool { return true })
	l.Server = httptest.NewServer(l.links.(http.Handler))
	t.Cleanup(l.Server.Close)
	return l
}

// link is the address of a channel in the list, which ends in "index.m3u8" or "stream.ts".
func (l *listServer) link(channel, ending string) string {
	l.t.Helper()
	id := strictChannel(l.t, l.s, channel)
	req := frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "list"}, Protocol: l.protocol, Caps: iptvCaps(l.protocol, channel)}
	req.Caps.ClientID = "list"
	if ending == "stream.ts" {
		req.Caps.HLSContainers = []string{"mpegts"}
	}
	var path string
	var err error
	if l.protocol == "m3u" {
		path, err = l.links.(frontend.LineupStreams).IssueLineup(l.t.Context(), "password", req)
		path += base64.RawURLEncoding.EncodeToString([]byte(id)) + "/live/"
	} else {
		req.Channel, req.Caps.App, req.Device.ID = id, "list", "list-"+channel+"."+ending
		req.Caps.ClientID = req.Device.ID
		path, err = l.links.Issue(l.t.Context(), "password", req)
		path = strings.TrimSuffix(path, "index.m3u8")
	}
	if err != nil {
		l.t.Fatal(err)
	}
	return l.URL + path + ending
}

// television plays one channel of the list until stop.
type television struct {
	stop   func()
	status int
	text   string
	took   time.Duration // until the first piece of the channel
	pieces chan int      // of each that came
}

func (l *listServer) television(channel, ending string) *television {
	l.t.Helper()
	ctx, stop := context.WithCancel(l.t.Context())
	tv := &television{stop: stop, pieces: make(chan int, 1000)}
	ask := func(address string) (*http.Response, error) {
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		return l.Client().Do(r)
	}
	address, began := l.link(channel, ending), time.Now()
	first, err := ask(address)
	if err != nil {
		l.t.Fatal(err)
	}
	tv.status = first.StatusCode
	if first.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(first.Body)
		first.Body.Close()
		tv.text, tv.took = strings.TrimSpace(string(text)), time.Since(began)
		return tv
	}
	done := make(chan struct{})
	l.t.Cleanup(func() { stop(); <-done })
	if ending == "stream.ts" {
		piece := make([]byte, 188*100)
		if _, err := io.ReadFull(first.Body, piece); err != nil {
			tv.status, tv.text = 0, "no picture: "+err.Error()
		}
		tv.took = time.Since(began)
		go func() {
			defer close(done)
			defer first.Body.Close()
			for {
				n, err := io.ReadFull(first.Body, piece)
				if err != nil {
					return
				}
				tv.pieces <- n
			}
		}()
		return tv
	}
	seen := map[string]bool{}
	next := func(list *http.Response) bool {
		defer list.Body.Close()
		body, err := io.ReadAll(list.Body)
		if err != nil || list.StatusCode != http.StatusOK {
			return false
		}
		for line := range strings.Lines(string(body)) {
			line = strings.TrimSpace(line)
			if line == "" || line[0] == '#' || seen[line] {
				continue
			}
			seen[line] = true
			if piece, err := ask(address[:strings.LastIndex(address, "/")+1] + strings.TrimPrefix(line, "./")); err == nil {
				n, _ := io.Copy(io.Discard, piece.Body)
				piece.Body.Close()
				if piece.StatusCode == http.StatusOK && n > 0 {
					tv.pieces <- int(n)
				}
			}
		}
		return true
	}
	if !next(first) || len(tv.pieces) == 0 {
		tv.status, tv.text = 0, "no picture"
	}
	tv.took = time.Since(began)
	go func() {
		defer close(done)
		for sleepCtx(ctx, time.Second) {
			if list, err := ask(address); err == nil {
				next(list)
			}
		}
	}()
	return tv
}

// plays reports whether the picture goes on: something new comes.
func (tv *television) plays(t *testing.T) bool {
	t.Helper()
	for len(tv.pieces) > 0 {
		<-tv.pieces
	}
	select {
	case <-tv.pieces:
		return true
	case <-time.After(30 * time.Second):
		return false
	}
}

var listApps = []struct {
	protocol core.Protocol
	ending   string
}{{"m3u", "index.m3u8"}, {"m3u", "stream.ts"}, {"xtream", "index.m3u8"}, {"xtream", "stream.ts"}}

// At their limit, whether that is the viewer's or the Xtream sign-in's own, somebody goes
// from A to B and back to A: a picture each time, with a line to spare and without one.
func TestAListAppGoesToAndFro(t *testing.T) {
	o, media := strictMedia(t)
	for _, app := range listApps {
		for _, lines := range []int{1, 3} {
			for _, own := range []bool{false, true} {
				if own && app.protocol != "xtream" {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/lines=%d/own=%t", app.protocol, app.ending, lines, own), func(t *testing.T) {
					t.Parallel()
					limit, login := 1, 0
					if own {
						limit, login = 0, 1
					}
					l := newListServer(t, o, newStrictProvider(t, media, lines, http.StatusForbidden, 0), app.protocol, lines, limit, login)
					for n, channel := range []string{"C0", "C1", "C0", "C1", "C0"} {
						tv := l.television(channel, app.ending)
						t.Logf("%s after %s", channel, tv.took.Round(100*time.Millisecond))
						if tv.status != http.StatusOK {
							t.Fatalf("change %d: %d %s", n, tv.status, tv.text)
						}
						tv.stop()
					}
				})
			}
		}
	}
}

// Of three televisions with one address at a limit of two, the third is told why it can't
// play, and the other two go on.
func TestTheThirdTelevisionOfAListIsRefused(t *testing.T) {
	o, media := strictMedia(t)
	for _, app := range listApps {
		for _, known := range []int{0, 3} {
			for _, own := range []bool{false, true} {
				if own && app.protocol != "xtream" {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/known=%d/own=%t", app.protocol, app.ending, known, own), func(t *testing.T) {
					t.Parallel()
					limit, login := 2, 0
					if own {
						limit, login = 0, 2
					}
					l := newListServer(t, o, newStrictProvider(t, media, 3, http.StatusForbidden, 0), app.protocol, known, limit, login)
					one, two := l.television("C0", app.ending), l.television("C1", app.ending)
					if one.status != http.StatusOK || two.status != http.StatusOK {
						t.Fatal(one.status, one.text, two.status, two.text)
					}
					third := l.television("C2", app.ending)
					t.Logf("third: %d %q after %s", third.status, third.text, third.took.Round(100*time.Millisecond))
					if third.status != http.StatusServiceUnavailable || third.text == "" {
						t.Errorf("third: %d %q", third.status, third.text)
					}
					if !one.plays(t) || !two.plays(t) {
						t.Error("a television that was watched ended")
					}
				})
			}
		}
	}
}

// A phone changes networks in the middle of a channel and goes on with it. It is still the
// one that changes the channel afterwards: no other player counts beside it.
func TestAPhoneChangesTheChannelOnAnotherNetwork(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"m3u", "xtream"} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			l := newListServer(t, o, newStrictProvider(t, media, 1, http.StatusForbidden, 0), protocol, 1, 1, 0)
			first := l.television("C0", "index.m3u8")
			if first.status != http.StatusOK {
				t.Fatal(first.status, first.text)
			}
			street := netip.MustParseAddr("203.0.113.7")
			l.from.Store(&street)
			for range 3 {
				if !first.plays(t) {
					t.Fatal("the channel ended on the way")
				}
			}
			first.stop()
			if next := l.television("C1", "index.m3u8"); next.status != http.StatusOK {
				t.Errorf("the next channel: %d %s", next.status, next.text)
			}
		})
	}
}

// Two televisions with one sign-in and address watch the same channel, in the same format or
// not, one after the other or at once. Neither ends the other, and one goes on when the other
// leaves.
func TestTwoTelevisionsWatchOneChannel(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"xtream", "m3u"} {
		for _, formats := range [][2]string{{"stream.ts", "stream.ts"}, {"index.m3u8", "index.m3u8"}, {"stream.ts", "index.m3u8"}, {"index.m3u8", "stream.ts"}} {
			if protocol == "m3u" && formats != [2]string{"index.m3u8", "index.m3u8"} {
				continue // a list has one address of a channel, in pieces
			}
			for _, atOnce := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s,%s/at once=%t", protocol, formats[0], formats[1], atOnce), func(t *testing.T) {
					t.Parallel()
					limit := 1
					if formats[0] != formats[1] {
						limit = 2 // they are two streams
					}
					l := newListServer(t, o, newStrictProvider(t, media, 2, http.StatusForbidden, 0), protocol, 2, limit, 0)
					var both [2]*television
					var all sync.WaitGroup
					for i, format := range formats {
						all.Go(func() { both[i] = l.television("C0", format) })
						if !atOnce {
							all.Wait()
						}
					}
					all.Wait()
					one, two := both[0], both[1]
					if one.status != http.StatusOK || two.status != http.StatusOK || !one.plays(t) || !two.plays(t) || !one.plays(t) {
						t.Fatal("one of them ended", one.status, one.text, two.status, two.text)
					}
					one.stop()
					for began := time.Now(); time.Since(began) < 10*time.Second; {
						if !two.plays(t) {
							t.Fatal("the second ended with the first")
						}
					}
				})
			}
		}
	}
}

// A television goes over from one stream to pieces, or back, at a limit of one stream.
func TestATelevisionChangesTheFormat(t *testing.T) {
	o, media := strictMedia(t)
	for _, protocol := range []core.Protocol{"xtream", "m3u"} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			l := newListServer(t, o, newStrictProvider(t, media, 1, http.StatusForbidden, 0), protocol, 1, 1, 0)
			for n, format := range []string{"stream.ts", "index.m3u8", "stream.ts"} {
				tv := l.television("C0", format)
				t.Logf("%s after %s", format, tv.took.Round(100*time.Millisecond))
				if tv.status != http.StatusOK || !tv.plays(t) {
					t.Fatalf("change %d: %d %s", n, tv.status, tv.text)
				}
				tv.stop()
			}
		})
	}
}
