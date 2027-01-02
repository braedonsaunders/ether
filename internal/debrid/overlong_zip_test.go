package debrid

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// The archive reader takes a range whose stated length is the whole archive's
// without waiting for a byte past it.
func TestZipRangeWithTheWholeArchivesLength(t *testing.T) {
	const size = 4096
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, end-start+1))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer host.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	reader := &httpZipReaderAt{ctx: ctx, hc: host.Client(), rawURL: host.URL, size: size}
	p := make([]byte, 100)
	if n, err := reader.ReadAt(p, 1000); n != len(p) || err != nil {
		t.Fatalf("read %d bytes, %v", n, err)
	}
}
