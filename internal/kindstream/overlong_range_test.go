package kindstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

// A host that states the whole file's length on a range it confirms is read to
// the end of that range.
func TestRangeWithTheWholeFilesLength(t *testing.T) {
	payload := make([]byte, 1<<20)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer host.Close()
	tmpl, err := ParseURLTemplate(host.URL+"/media.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	client, closeIdle := safefetch.CloneRangeHTTPClient(&http.Client{Transport: &http.Transport{}}, 1)
	defer closeIdle()
	reader, err := newHTTPReaderAt(context.Background(), httpReaderConfig{Connections: 1, Template: tmpl, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for _, off := range []int{600_000, len(payload) - 1} {
		p := make([]byte, min(1000, len(payload)-off))
		if n, err := reader.ReadAt(p, int64(off)); n != len(p) || string(p) != string(payload[off:off+n]) {
			t.Fatalf("read at %d: %d bytes, %v", off, n, err)
		}
	}
}
