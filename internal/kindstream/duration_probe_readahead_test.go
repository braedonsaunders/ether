package kindstream

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// slowRangeSource serves payload with Range support, sleeping latency before
// every request (a remote host that costs a round trip per ranged GET) and
// counting the ranged requests it receives.
func slowRangeSource(t *testing.T, payload []byte, latency time.Duration) (*HTTPReaderAt, *atomic.Int64) {
	t.Helper()
	var ranged atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			ranged.Add(1)
		}
		time.Sleep(latency)
		http.ServeContent(w, r, "a.bin", time.Time{}, bytes.NewReader(payload))
	}))
	t.Cleanup(srv.Close)
	tmpl, err := ParseURLTemplate(srv.URL+"/a.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	t.Cleanup(client.CloseIdleConnections)
	hr, err := newHTTPReaderAt(context.Background(), httpReaderConfig{
		Connections: 1, Template: tmpl, Client: client, Name: "a.bin", KnownSize: int64(len(payload)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hr.Close() })
	return hr, &ranged
}

func flacWithPicture(pictureBytes, total int) []byte {
	b := make([]byte, total)
	copy(b, "fLaC")
	b[4] = 0x00 // STREAMINFO, not last
	b[7] = 34
	b[4+4+34] = 0x80 | 6 // PICTURE, last block
	n := pictureBytes
	b[4+4+34+1], b[4+4+34+2], b[4+4+34+3] = byte(n>>16), byte(n>>8), byte(n)
	return b
}

func mp3WithID3(tagBytes, total int) []byte {
	b := make([]byte, total)
	copy(b, "ID3\x04\x00\x00")
	b[6], b[7], b[8], b[9] = byte(tagBytes>>21)&0x7f, byte(tagBytes>>14)&0x7f, byte(tagBytes>>7)&0x7f, byte(tagBytes)&0x7f
	return b
}

// fakeFFprobe stands in for ffprobe: one HTTP GET against the loopback URL,
// reading the first headerBytes in 32 KiB reads like a sequential demuxer.
func fakeFFprobe(headerBytes int) func(context.Context, string) (*core.MediaInfo, error) {
	return func(ctx context.Context, u string) (*core.MediaInfo, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if _, err := io.CopyN(io.Discard, resp.Body, int64(headerBytes)); err != nil {
			return nil, err
		}
		return &core.MediaInfo{Duration: 200 * time.Second}, nil
	}
}

func TestProbeViaLoopbackCoalescesUpstreamRequests(t *testing.T) {
	const latency = 100 * time.Millisecond
	cases := []struct {
		name        string
		payload     []byte
		headerBytes int
		maxRequests int64
	}{
		// 239 KB cover block (the measured em1f15b9 shape): 8 x 32 KiB reads.
		{"flac_picture", flacWithPicture(239_130, 6<<20), 244_090, 4},
		// 754 KB ID3v2 tag with no Xing header (em24607 shape): ~23 reads.
		{"mp3_id3", mp3WithID3(753_654, 6<<20), 753_664, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hr, ranged := slowRangeSource(t, tc.payload, latency)
			base := ranged.Load() // requests spent opening the source
			start := time.Now()
			info, err := ProbeByteSource(context.Background(), hr, fakeFFprobe(tc.headerBytes))
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			if info == nil || info.Duration <= 0 {
				t.Fatalf("no duration: %+v", info)
			}
			got := ranged.Load() - base
			t.Logf("%s: %d upstream ranged requests, %s", tc.name, got, elapsed)
			if got > tc.maxRequests {
				t.Fatalf("upstream requests = %d, want <= %d", got, tc.maxRequests)
			}
		})
	}
}

// TestProbeReadAheadReaderCountsRequests needs no loopback or ffprobe: a
// sequence of 32 KiB reads through the wrapped reader.
func TestProbeReadAheadReaderCountsRequests(t *testing.T) {
	payload := mp3WithID3(753_654, 4<<20)
	hr, ranged := slowRangeSource(t, payload, 0)
	base := ranged.Load()
	ra := newProbeReadAheadReader(context.Background(), hr, int64(len(payload)))
	buf := make([]byte, 32<<10)
	var off int64
	for off < 800_000 {
		n, err := ra.ReadMetadataAtContext(context.Background(), buf, off)
		if err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
		if !bytes.Equal(buf[:n], payload[off:off+int64(n)]) {
			t.Fatalf("data mismatch at %d", off)
		}
		off += int64(n)
	}
	got := ranged.Load() - base
	t.Logf("%d sequential 32 KiB reads -> %d upstream requests", off/(32<<10), got)
	if got > 3 {
		t.Fatalf("upstream requests = %d, want <= 3", got)
	}
	// A seek far away still returns correct bytes.
	n, err := ra.ReadMetadataAtContext(context.Background(), buf[:100], 3<<20)
	if err != nil || !bytes.Equal(buf[:n], payload[3<<20:3<<20+n]) {
		t.Fatalf("seek read: n=%d err=%v", n, err)
	}
}

func patterned(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i>>8)
	}
	return b
}

func TestProbeReadAheadReaderSeekEndAndBack(t *testing.T) {
	payload := patterned(3 << 20)
	hr, ranged := slowRangeSource(t, payload, 0)
	base := ranged.Load()
	ra := newProbeReadAheadReader(context.Background(), hr, int64(len(payload)))
	check := func(off int64, n int) {
		t.Helper()
		buf := make([]byte, n)
		got, err := ra.ReadMetadataAtContext(context.Background(), buf, off)
		if err != nil && err != io.EOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		if !bytes.Equal(buf[:got], payload[off:off+int64(got)]) {
			t.Fatalf("bytes differ at %d", off)
		}
	}
	for off := int64(0); off < 100<<10; off += 32 << 10 {
		check(off, 32<<10)
	}
	check(int64(len(payload))-128, 128) // ID3v1-style tail read
	check(int64(len(payload))-(64<<10), 64<<10)
	check(0, 32<<10)
	check(100<<10, 32<<10)
	if got := ranged.Load() - base; got > 5 {
		t.Fatalf("upstream requests = %d, want <= 5", got)
	}
}

func TestProbeViaLoopbackConcurrentRequests(t *testing.T) {
	payload := patterned(3 << 20)
	hr, _ := slowRangeSource(t, payload, 5*time.Millisecond)
	fetch := func(ctx context.Context, u string, from, n int) error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("Range", "bytes="+itoa(from)+"-"+itoa(from+n-1))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, payload[from:from+n]) {
			return io.ErrUnexpectedEOF
		}
		return nil
	}
	_, err := probeViaLoopback(context.Background(), hr, int64(len(payload)), "a.flac", func(ctx context.Context, u string) (*core.MediaInfo, error) {
		errs := make(chan error, 2)
		go func() { errs <- fetch(ctx, u, 0, 700<<10) }()
		go func() { errs <- fetch(ctx, u, 2<<20, 500<<10) }()
		for i := 0; i < 2; i++ {
			if err := <-errs; err != nil {
				return nil, err
			}
		}
		return &core.MediaInfo{Duration: time.Second}, nil
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// blockingSource blocks every read until its context ends.
type blockingSource struct {
	ByteSource
	started chan struct{}
	reads   atomic.Int64
}

func (b *blockingSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if b.reads.Add(1) == 1 {
		close(b.started)
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

func (b *blockingSource) ReadAt(p []byte, off int64) (int, error) {
	return b.ReadAtContext(context.Background(), p, off)
}

func TestProbeViaLoopbackCancelStopsUpstreamRead(t *testing.T) {
	payload := patterned(1 << 20)
	hr, _ := slowRangeSource(t, payload, 0)
	src := &blockingSource{ByteSource: hr, started: make(chan struct{})}
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := probeViaLoopback(ctx, src, int64(len(payload)), "a.flac", fakeFFprobe(100<<10))
		done <- err
	}()
	select {
	case <-src.started:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream read never started")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want error after cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("probe did not stop after cancel")
	}
	if n := src.reads.Load(); n != 1 {
		t.Fatalf("upstream reads = %d, want 1", n)
	}
	http.DefaultClient.CloseIdleConnections()
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines %d -> %d after cancel", before, after)
	}
}
