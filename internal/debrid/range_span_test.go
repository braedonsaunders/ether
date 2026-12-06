package debrid

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestHostSpanUsesTransferCost(t *testing.T) {
	const base = 8 << 20
	now := time.Unix(1000, 0)
	var spans hostSpans
	for _, tc := range []struct {
		host     string
		startup  time.Duration
		transfer time.Duration // 8 MiB body
		want     int64
	}{
		{"fast", 200 * time.Millisecond, 40 * time.Millisecond, base},
		{"slow", 1200 * time.Millisecond, 160 * time.Millisecond, 64 << 20},
		{"slow-link", 1200 * time.Millisecond, 2 * time.Second, base},
		{"intermediate", 500 * time.Millisecond, 150 * time.Millisecond, 32 << 20},
		{"capped", 1200 * time.Millisecond, 10 * time.Millisecond, 64 << 20},
	} {
		spans.record(tc.host, now, tc.startup, tc.transfer, base)
		if got := spans.span(tc.host, now, base); got != tc.want {
			t.Errorf("%s: got %d MiB, want %d MiB", tc.host, got>>20, tc.want>>20)
		}
		t.Logf("%s: %d MiB", tc.host, tc.want>>20)
	}
	if got := spans.span("unknown", now, base); got != base {
		t.Errorf("unknown host: got %d, want %d", got, base)
	}
	if got := spans.span("slow", now.Add(spanSampleTTL), base); got != base {
		t.Errorf("expired sample: got %d, want %d", got, base)
	}
	if got := spans.span("fast", now, 32<<20); got != 32<<20 {
		t.Errorf("configured span: got %d, want %d", got, 32<<20)
	}
}

func TestAdaptiveReadAheadKeepsFirstRangeSmall(t *testing.T) {
	const size, seek = 16 << 20, 4 << 20
	r := newEngineRig(t, size, -1)
	payload, err := DecodePayload(r.pl)
	if err != nil {
		t.Fatal(err)
	}
	r.eng.spans.record(urlHost(payload.URL), r.eng.now(), 1200*time.Millisecond, 160*time.Millisecond, 8<<20)
	ranges := make(chan string, 8)
	client := *r.eng.hc
	transport := client.Transport
	client.Transport = deliveryTransport(func(req *http.Request) (*http.Response, error) {
		select {
		case ranges <- req.Header.Get("Range"):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return transport.RoundTrip(req)
	})
	r.eng.hc = &client
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	src, err := r.eng.Open(ctx, r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.(readAtContexter).ReadAtContext(ctx, make([]byte, 1), seek); err != nil {
		t.Fatal(err)
	}
	foregroundEnd := seek + freshRunBlocks*testBlock
	for _, want := range []string{fmt.Sprintf("bytes=%d-%d", seek, foregroundEnd-1), fmt.Sprintf("bytes=%d-%d", foregroundEnd, size-1)} {
		select {
		case got := <-ranges:
			if got != want {
				t.Fatalf("range %s, want %s", got, want)
			}
			t.Log(got)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
