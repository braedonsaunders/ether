package livetv

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// slowBody is a provider's answer in held time: each part comes a gap after the one
// before, and after the last one nothing more. It ends when its request is given up.
type slowBody struct {
	ctx   context.Context
	parts [][]byte
	gap   time.Duration
	ends  bool // after the last part, instead of standing still
}

func (b *slowBody) Read(p []byte) (int, error) {
	if len(b.parts) == 0 {
		if b.ends {
			return 0, io.EOF
		}
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-time.After(b.gap):
	}
	n := copy(p, b.parts[0])
	if b.parts[0] = b.parts[0][n:]; len(b.parts[0]) == 0 {
		b.parts = b.parts[1:]
	}
	return n, nil
}
func (b *slowBody) Close() error { return nil }

// openSlowTap opens a tap on such an answer and returns how long that took.
func openSlowTap(t *testing.T, ctx context.Context, client *http.Client, body slowBody) (*upstreamTap, time.Duration) {
	t.Helper()
	client.Transport = lifecycleTransport(func(r *http.Request) (*http.Response, error) {
		b := body
		b.ctx = r.Context()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: &b, Request: r}, nil
	})
	s := testService(t, Options{HTTPClient: client})
	g := &inputGrant{origin: "http://provider.invalid", headers: http.Header{}, ctx: s.serviceContext()}
	tap, _, _ := s.inputRelay.taps.acquire("test", "", 0, g)
	t.Cleanup(func() { tap.close(nil) })
	began := time.Now()
	s.openTap(tap, g, "http://provider.invalid/live", http.Header{}, ctx)
	return tap, time.Since(began)
}

func TestTapStartupBodyIdleAndCancellation(t *testing.T) {
	for _, prefix := range []string{"", "#EXTM3U\n"} {
		t.Run(prefix, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := slowBody{}
				if prefix != "" {
					body.parts = [][]byte{[]byte(prefix)}
				}
				if _, took := openSlowTap(t, context.Background(), &http.Client{}, body); took != relayIOTimeout {
					t.Fatalf("gave up on a silent body after %s, want %s", took, relayIOTimeout)
				}
			})
		})
	}
}

func TestTapReadDeadlineWakesWithoutProviderBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tap := &upstreamTap{}
		tap.cond = sync.NewCond(&tap.mu)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		began := time.Now()
		_, _, err := tap.read(ctx, 0, make([]byte, 188))
		if took := time.Since(began); !errors.Is(err, context.DeadlineExceeded) || took != 20*time.Millisecond {
			t.Fatalf("the reader went on for %s: %v", took, err)
		}
	})
}

func TestTapSlowTransportStreamUsesIdleNotTotalTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := slowBody{gap: relayIOTimeout - time.Second, ends: true}
		for range 8 {
			packet := make([]byte, 188)
			packet[0] = 0x47
			body.parts = append(body.parts, packet)
		}
		tap, _ := openSlowTap(t, context.Background(), &http.Client{Timeout: 10 * time.Millisecond}, body)
		var off int64
		for off < 8*188 {
			n, next, err := tap.read(context.Background(), off, make([]byte, 188))
			off = next
			if err != nil && err != io.EOF {
				t.Fatal(err)
			}
			if n == 0 {
				break
			}
		}
		if off != 8*188 {
			t.Fatalf("lost slow TS bytes: %d", off)
		}
	})
}

func TestTapOpeningDeadlineIncludesFirstBodyByte(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, took := openSlowTap(t, ctx, &http.Client{}, slowBody{}); took != 3*time.Second {
			t.Fatalf("the opening went on for %s after response headers, its limit is 3s", took)
		}
	})
}
