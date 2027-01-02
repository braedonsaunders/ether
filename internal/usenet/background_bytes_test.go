package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// A background BODY read reserves the worst case for the provider's largest
// article (about 128 MiB by default) but must settle to what it moved, or the
// default 512 MiB daily allowance admits only three reads (#791).
func TestBackgroundBodyReadsSettleToBytesMoved(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	data := bytes.Repeat([]byte("ether"), 150<<10) // 750 KiB: CheckBodyPart abandons it after the header
	for i := range 6 {
		addSeg(t, s, fmt.Sprintf("a%d@x", i), data)
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{})
	const limit = 512 << 20
	var mu sync.Mutex
	var used int64
	ctx := core.WithBackgroundBudget(context.Background(), func(_ context.Context, resource, _ string, n int64) error {
		mu.Lock()
		defer mu.Unlock()
		if resource == "bytes" && n > 0 && used > limit-n {
			return core.ErrBudgetExhausted
		}
		used += n
		return nil
	})
	for i := range 6 {
		id := fmt.Sprintf("a%d@x", i)
		if err := f.CheckBodyPart(ctx, id, nil, core.PriorityPrefetch, core.ArticlePart{}); err != nil {
			t.Fatalf("check %d: %v", i, err)
		}
		if _, _, err := f.BodyPart(ctx, id, nil, core.PriorityPrefetch); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
	}
	// Six full reads moved at least the decoded bytes; the six probes are
	// charged at most the worst-case remainder of the part they abandoned.
	if lo, hi := int64(6*len(data)), int64(6*(4*len(data)+(1<<20))); used < lo || used > hi {
		t.Fatalf("allowance used %d, want between %d and %d", used, lo, hi)
	}
}

func TestBackgroundHeaderProbeRefundsUnusedBytes(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	s.AddArticle("bad@x", []byte("invalid header\r\n"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{})
	var used int64
	ctx := core.WithBackgroundBudget(t.Context(), func(_ context.Context, resource, _ string, n int64) error {
		if resource == "bytes" {
			used += n
		}
		return nil
	})
	for _, ctx := range []context.Context{ctx, core.WithMeteredUsenetBody(ctx)} {
		used = 0
		if err := f.CheckBody(ctx, "missing@x", nil, core.PriorityPrefetch); !errors.Is(err, core.ErrArticleMissing) {
			t.Fatalf("missing article: %v", err)
		}
		if used != 0 {
			t.Fatalf("missing BODY charged %d bytes", used)
		}
		if err := f.CheckBody(ctx, "bad@x", nil, core.PriorityPrefetch); err == nil {
			t.Fatal("invalid header accepted")
		}
		if used <= 0 || used >= 256<<10 {
			t.Fatalf("invalid header charged %d bytes, want only the short reply", used)
		}
	}
}

func TestMismatchedBodyChargesReceivedBytes(t *testing.T) {
	_, body, _ := strings.Cut(pipelineReply(t, "payload"), "\r\n")
	reply := "222 0 <other@test>\r\n" + body
	for _, mode := range []string{"probe", "metered", "pipeline"} {
		t.Run(mode, func(t *testing.T) {
			var active atomic.Int32
			f := newFetcher(t, []config.UsenetProvider{stallTestProvider("p", false)}, Options{
				DialContext: stallTestDial(&active, func(string) string { return reply }), Retries: -1,
			})
			var used atomic.Int64
			ctx := core.WithBackgroundBudget(t.Context(), func(_ context.Context, resource, _ string, n int64) error {
				if resource == "bytes" {
					used.Add(n)
				}
				return nil
			})
			var err error
			if mode == "pipeline" {
				_, err = f.Body(ctx, "asked@test", nil, core.PriorityPrefetch)
			} else {
				if mode == "metered" {
					ctx = core.WithMeteredUsenetBody(ctx)
				}
				err = f.CheckBody(ctx, "asked@test", nil, core.PriorityPrefetch)
			}
			if err == nil || used.Load() != int64(len(reply)) {
				t.Fatalf("rejected BODY: %v, charged %d bytes, want %d", err, used.Load(), len(reply))
			}
		})
	}
}
