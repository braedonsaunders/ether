package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// Publication never waits on storage: with the DVR disk stalled, every
// segment PUT by the encoder is published and served from memory at once,
// and the history reaches the disk once it recovers.
func TestContinuousStorePublishesThroughAStalledDisk(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	e := &continuousEncoder{continuousProcess: &continuousProcess{ctx: ctx}, dir: dir, req: EncoderRequest{Source: RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1}, SegmentDuration: 2 * time.Second, LiveSource: true}}
	index := newContinuousSegmentIndex(e)
	e.index = index
	store, err := newContinuousStore(dir, 4, index.kick)
	if err != nil {
		t.Fatal(err)
	}
	stalled := make(chan struct{})
	store.writeFile = func(name string, b storeBody) error {
		<-stalled
		return writeStoreFile(name, b)
	}
	e.store = store
	go index.watch()
	index.setStart(time.Now())
	store.put(InitSegmentName, testInit("vide", 90000, 0, avc1Entry(1920, 1080, 0x64, 0, 0x28)))
	client := &http.Client{Timeout: time.Minute}
	for n := int64(0); n < 8; n++ {
		for _, name := range []string{index.ts(n), index.mp4(n)} {
			req, _ := http.NewRequest(http.MethodPut, store.url()+name, strings.NewReader(fmt.Sprintf("body %d", n)))
			res, err := client.Do(req)
			if err != nil || res.StatusCode != http.StatusCreated {
				t.Fatalf("PUT %s: %v %v", name, err, res)
			}
			res.Body.Close()
		}
		wait, stop := context.WithTimeout(ctx, time.Minute)
		seg, err := index.Wait(wait, n-1)
		stop()
		if err != nil || seg.Seq != n {
			t.Fatalf("segment %d not published with the disk stalled: %v", n, err)
		}
		rec := httptest.NewRecorder()
		index.ServeTS(rec, httptest.NewRequest(http.MethodGet, "/", nil), n)
		if rec.Code != http.StatusOK || rec.Body.String() != fmt.Sprintf("body %d", n) {
			t.Fatalf("segment %d not served from memory: %d %q", n, rec.Code, rec.Body.String())
		}
	}
	close(stalled)
	waitDisk(t, dir, index.ts(7), index.mp4(7))
	store.close()
}

func TestContinuousSegmentWaitReportsEncoderFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := &continuousEncoder{continuousProcess: &continuousProcess{ctx: ctx, cancel: cancel}}
	index := &continuousSegmentIndex{enc: e}
	failure := errors.New("input option rejected")
	e.fail(failure)
	if _, err := index.Wait(t.Context(), -1); !errors.Is(err, failure) {
		t.Fatalf("Wait error = %v, want %v", err, failure)
	}
}

func TestContinuousSegmentIndexStartSeq(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	const startSeq int64 = 14
	e := &continuousEncoder{
		continuousProcess: &continuousProcess{ctx: ctx},
		dir:               dir,
		req: EncoderRequest{
			Source:          RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1},
			SegmentDuration: 2 * time.Second,
			StartSeq:        startSeq,
		},
	}
	index := newContinuousSegmentIndex(e)
	e.index = index
	store, err := newContinuousStore(dir, 6, index.kick)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	e.store = store
	go index.watch()

	anchor := time.Date(2026, 11, 22, 22, 0, 30, 0, time.UTC)
	index.setStart(anchor)
	store.put(InitSegmentName, testInit("vide", 90000, 0, avc1Entry(1920, 1080, 0x64, 0, 0x28)))
	index.recordPolicy(0, []any{"p0"})
	index.recordPolicy(60, []any{"p1"})

	client := &http.Client{Timeout: time.Minute}
	for offset := int64(0); offset < 3; offset++ {
		seq := startSeq + offset
		for _, name := range []string{index.ts(seq), index.mp4(seq)} {
			req, _ := http.NewRequest(http.MethodPut, store.url()+name, strings.NewReader(fmt.Sprintf("seg %d", seq)))
			res, err := client.Do(req)
			if err != nil || res.StatusCode != http.StatusCreated {
				t.Fatalf("PUT %s: %v %v", name, err, res)
			}
			res.Body.Close()
		}
		after := seq - 1
		if offset == 0 {
			after = -1
		}
		wait, stop := context.WithTimeout(ctx, time.Minute)
		seg, err := index.Wait(wait, after)
		stop()
		if err != nil {
			t.Fatalf("Wait(after=%d): %v", after, err)
		}
		if seg.Seq != seq {
			t.Fatalf("seg.Seq = %d, want %d", seg.Seq, seq)
		}
		wantStart := anchor.Add(time.Duration(offset) * 2 * time.Second)
		if !seg.Start.Equal(wantStart) || seg.Duration != 2*time.Second {
			t.Fatalf("seg %d start/dur = %v/%v, want %v/2s", seq, seg.Start, seg.Duration, wantStart)
		}
		if offset == 0 && (len(seg.PolicyTags) != 1 || seg.PolicyTags[0] != "p0") {
			t.Fatalf("seg %d policy tags = %v, want [p0]", seq, seg.PolicyTags)
		}
		if offset == 1 && (len(seg.PolicyTags) != 1 || seg.PolicyTags[0] != "p1") {
			t.Fatalf("seg %d policy tags = %v, want [p1]", seq, seg.PolicyTags)
		}
	}
}

// ffmpeg ends without waiting for the answer to its last upload. The next encoder starts
// only when that is stored, or its segment would be left out though it was finished.
func TestAnEndedEncodersLastUploadIsWaitedFor(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := &continuousEncoder{continuousProcess: &continuousProcess{ctx: ctx}, req: EncoderRequest{Source: RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1}, SegmentDuration: 2 * time.Second, LiveSource: true}}
	index := newContinuousSegmentIndex(e)
	e.index = index
	store, err := newContinuousStore(t.TempDir(), 4, index.kick)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	e.store = store
	index.setStart(time.Now())
	base, err := url.Parse(store.url())
	if err != nil {
		t.Fatal(err)
	}
	store.put(InitSegmentName, testInit("vide", 90000, 0, avc1Entry(1920, 1080, 0x64, 0, 0x28)))
	store.put(index.ts(0), []byte("video"))
	conn, err := net.Dial("tcp", base.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: store\r\nContent-Length: 10\r\n\r\nfirst", base.Path+index.mp4(0)); err != nil {
		t.Fatal(err)
	}
	for !store.uploading() {
		time.Sleep(time.Millisecond)
	}
	ended := make(chan struct{})
	close(ended)
	child := &continuousChild{video: make(chan continuousPicture), audio: make(chan []byte), draining: make(chan struct{}),
		proc: &continuousProcess{ctx: ctx, cancel: func() {}, done: ended}}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		child.drainInputsAndWait(e, 1)
	}()
	select {
	case <-drained:
		t.Fatal("the next encoder starts while the last segment is still coming in")
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := conn.Write([]byte("rest!")); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	<-drained
	if next := index.nextSeq(); next != 1 {
		t.Fatalf("the next segment is %d: the last one was lost", next)
	}
}

type uploadReader struct {
	io.Reader
	largest int
}

func (r *uploadReader) Read(p []byte) (int, error) {
	r.largest = max(r.largest, len(p))
	return r.Reader.Read(p)
}

func TestContinuousStoreReadsInPieces(t *testing.T) {
	const name = "seg-000000000.ts"
	store := &continuousStore{token: "run", run: "run", files: map[string]*storeFile{}, budgeted: true, keep: 4}
	data := bytes.Repeat([]byte("0123456789abcdefg"), 100000)
	put := func(body io.Reader, size int64) int {
		r := httptest.NewRequest(http.MethodPut, "/run/"+name, body)
		r.ContentLength = size
		w := httptest.NewRecorder()
		store.serveHTTP(w, r)
		return w.Code
	}
	for _, size := range []int64{-1, int64(len(data))} {
		body := &uploadReader{Reader: bytes.NewReader(data)}
		if code := put(body, size); code != http.StatusCreated {
			t.Fatalf("upload %d: %d", size, code)
		}
		if body.largest > 64<<10 {
			t.Errorf("upload %d asked for %d bytes at once", size, body.largest)
		}
		if got := store.size(name); got != len(data) {
			t.Fatalf("published %d bytes, want %d", got, len(data))
		}
		private, ok := store.read(name)
		if !ok || !bytes.Equal(private, data) {
			t.Fatal("could not read segment for track extraction")
		}
		private[65536] ^= 1 // DASH edits must not change the shared media.
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Range", "bytes=65529-196611")
		w := httptest.NewRecorder()
		index := &continuousSegmentIndex{enc: &continuousEncoder{store: store}}
		index.serveFile(w, r, name, false)
		if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), data[65529:196612]) {
			t.Fatalf("range across pieces: status %d, %d bytes", w.Code, w.Body.Len())
		}
	}
	// EOF arriving with exactly one full piece still falls short.
	if code := put(iotest.DataErrReader(bytes.NewReader(data[:65536])), int64(len(data))); code != http.StatusBadRequest {
		t.Fatalf("truncated on a piece boundary: %d", code)
	}
	for _, size := range []int64{-1, int64(len(data)), storeMaxBody + 1} {
		body := io.MultiReader(strings.NewReader("unfinished"), iotest.ErrReader(io.ErrUnexpectedEOF))
		if code := put(body, size); code != http.StatusBadRequest {
			t.Fatalf("incomplete upload %d: %d", size, code)
		}
	}
	var tooLarge []io.Reader
	for n := 0; n <= storeMaxBody; n += len(data) {
		tooLarge = append(tooLarge, bytes.NewReader(data))
	}
	if code := put(io.MultiReader(tooLarge...), -1); code != http.StatusBadRequest {
		t.Fatalf("oversized chunked upload: %d", code)
	}
	if got, ok := store.read(name); !ok || !bytes.Equal(got, data) {
		t.Fatal("a failed upload changed the finished segment")
	}
}
