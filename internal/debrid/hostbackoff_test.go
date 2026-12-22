package debrid

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestHostBackoffEndsWhenTheHostAnswers(t *testing.T) {
	const host, other = "edge.example", "other.example"
	for _, tc := range []struct {
		name string
		do   func(b *hostBackoff, cancel context.CancelFunc) // two seconds into the wait
		want time.Duration
		err  error
	}{
		{"nothing happens", func(*hostBackoff, context.CancelFunc) {}, 16 * time.Second, nil},
		{"the host answers another request", func(b *hostBackoff, _ context.CancelFunc) { b.success(host) }, 2 * time.Second, nil},
		{"another host answers", func(b *hostBackoff, _ context.CancelFunc) { b.success(other) }, 16 * time.Second, nil},
		{"the request is cancelled", func(_ *hostBackoff, cancel context.CancelFunc) { cancel() }, 2 * time.Second, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newHostBackoff(nil)
				for range 6 {
					b.failure(host)
				}
				b.failure(other)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				began := time.Now()
				type result struct {
					took time.Duration
					err  error
				}
				done := make(chan result, 2)
				for range cap(done) {
					go func() {
						err := b.wait(ctx, host)
						done <- result{time.Since(began), err}
					}()
				}
				time.Sleep(2 * time.Second)
				tc.do(b, cancel)
				for range cap(done) {
					if r := <-done; r.took != tc.want || !errors.Is(r.err, tc.err) {
						t.Errorf("waited %v, %v; want %v, %v", r.took, r.err, tc.want, tc.err)
					}
				}
			})
		})
	}

	// A host that fails again after it answered starts from the first step.
	synctest.Test(t, func(t *testing.T) {
		b := newHostBackoff(nil)
		for range 6 {
			b.failure(host)
		}
		b.success(host)
		b.failure(host)
		began := time.Now()
		if err := b.wait(t.Context(), host); err != nil || time.Since(began) != hostBackoffBase {
			t.Errorf("waited %v, %v; want %v", time.Since(began), err, hostBackoffBase)
		}
	})
}
