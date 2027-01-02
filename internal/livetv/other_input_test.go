package livetv

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAnotherInputSurvivesBusyAccount(t *testing.T) {
	ctx := t.Context()
	var a, b atomic.Int32
	ready := make(chan struct{})
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			a.Add(1)
			fmt.Fprint(w, "Too many connections")
			return
		case "/b":
			if b.Add(1) == 1 {
				close(ready)
				select {
				case <-release:
				case <-r.Context().Done():
				}
				w.WriteHeader(503)
				return
			}
		case "/media.ts":
			w.Write(makeValidTSPacket())
			return
		}
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nmedia.ts\n")
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	defer s.Close()
	c := Channel{ID: "pair", Name: "Pair", Number: "10", Kind: "iptv", Enabled: true, Screens: &ChannelScreens{NoSignal: "error"}, OwnerStreamSources: true}
	for i, id := range []string{"a", "b"} {
		_, err := s.ImportSource(ctx, Source{ID: id, Name: id, MaxConnections: 1, Playlist: "#EXTM3U\n#EXTINF:-1," + id + "\n" + up.URL + "/other" + id + "\n"})
		if err != nil {
			t.Fatal(err)
		}
		c.StreamSources = append(c.StreamSources, StreamSource{ID: id, AuthSourceID: id, URL: up.URL + "/" + id, Enabled: true, Priority: i})
	}
	list, err := s.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var other string
	for _, v := range list {
		if v.Name == "a" {
			other = v.ID
		}
	}
	c, err = s.SaveChannel(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	// The first source says full. While B is answering the first
	// request, another viewer takes the last line on A.
	result := make(chan error, 1)
	go func() {
		first := &core.User{ID: 1}
		info, err := s.Tune(ctx, first, c.ID, core.ClientCaps{ClientID: "first"})
		if err == nil {
			w := httptest.NewRecorder()
			s.ServeRelaySegment(w, httptest.NewRequest("GET", "/", nil), info.ID, 0, first)
			t.Logf("first media=%d/%d", w.Code, w.Body.Len())
			if w.Code != 200 || w.Body.Len() == 0 {
				err = fmt.Errorf("first media %d size %d", w.Code, w.Body.Len())
			}
		}
		result <- err
	}()
	select {
	case <-ready:
	case err := <-result:
		t.Fatalf("before B %v", err)
	}
	u := &core.User{ID: 2}
	v, err := s.Tune(ctx, u, other, core.ClientCaps{ClientID: "other"})
	close(release)
	if err != nil {
		t.Fatal("other channel", err)
	}
	err = <-result
	w := httptest.NewRecorder()
	s.ServeRelaySegment(w, httptest.NewRequest("GET", "/", nil), v.ID, 0, u)
	t.Logf("A=%d B=%d other=%d/%d tune=%v", a.Load(), b.Load(), w.Code, w.Body.Len(), err)
	if a.Load() != 1 || b.Load() != 2 || w.Code != 200 || w.Body.Len() == 0 || err != nil {
		t.Fail()
	}
}
