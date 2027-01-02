package livetv

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

func TestRelayTransportCounters(t *testing.T) {
	data := make([]byte, 5*tsPacket+7)
	for i, header := range []byte{0x1c, 0x17, 0x21, 0x25, 0x1f} {
		p := data[i*tsPacket:]
		p[0], p[1], p[3] = 0x47, 1, header
		if header&0x20 != 0 {
			p[4] = tsPacket - 5
		}
	}
	data[tsPacket+2] = 1      // another PID
	data[3*tsPacket+5] = 0x80 // announced break
	copy(data[5*tsPacket:], "trailer")
	want := bytes.Clone(data)
	want[2*tsPacket+3] = 0x2c
	for _, mode := range []string{"plain", "archive"} {
		t.Run(mode, func(t *testing.T) {
			tap := &upstreamTap{ring: make([]byte, len(data)+1)}
			tap.cond = sync.NewCond(&tap.mu)
			body := iotest.OneByteReader(bytes.NewReader(data))
			if mode == "archive" {
				idle := time.NewTimer(time.Hour)
				defer idle.Stop()
				tap.fillArchive(body, idle)
			} else {
				tap.fill(body)
			}
			if !bytes.Equal(tap.ring[:tap.written], want) {
				t.Fatalf("relayed %d bytes, counter %x", tap.written, tap.ring[2*tsPacket+3])
			}
		})
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live.m3u8" {
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\na.ts\n#EXTINF:4,\nb.ts\n#EXTINF:4,\nc.ts\n")
			return
		}
		w.Write(data)
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ss := &session{ctx: ctx, cancel: cancel, info: SessionInfo{ID: "counters", Channel: Channel{ID: "h", Kind: "iptv"}}}
	if err := s.grantSteadyInput(ss, StreamSource{ID: "a", URL: up.URL + "/live.m3u8"}, http.Header{}); err != nil {
		t.Fatal(err)
	}
	defer s.revokeInput(ss)
	input, _ := s.relayInput(ss)
	_, _, playlist := relayGet(t, input, nil)
	url := regexp.MustCompile(`http://\S+`).FindString(playlist)
	for _, headers := range []http.Header{nil, {"Range": {"bytes=0-"}}} {
		if code, _, got := relayGet(t, url, headers); code != 200 || !bytes.Equal([]byte(got), want) {
			t.Errorf("HLS %v: status %d, %d bytes, wrong segment", headers, code, len(got))
		}
	}
}
