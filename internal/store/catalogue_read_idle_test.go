package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
)

func TestCatalogueWaitForClientIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gate CatalogueReadGate
		first := sync.OnceFunc(gate.ClientRequest())
		second := sync.OnceFunc(gate.ClientRequest())
		defer first()
		defer second()
		admitted := make(chan error, 1)
		go func() { admitted <- gate.WaitForClientIdle(t.Context()) }()
		assertWaiting := func() {
			t.Helper()
			synctest.Wait()
			select {
			case err := <-admitted:
				t.Fatalf("background work admitted while a request was active: %v", err)
			default:
			}
		}
		assertWaiting()
		first()
		assertWaiting()

		ctx, cancel := context.WithCancel(t.Context())
		cancelled := make(chan error, 1)
		go func() { cancelled <- gate.WaitForClientIdle(ctx) }()
		synctest.Wait()
		cancel()
		if err := <-cancelled; !errors.Is(err, context.Canceled) {
			t.Fatalf("background wait after cancellation: %v", err)
		}
		second()
		if err := <-admitted; err != nil {
			t.Fatalf("background wait after the last request finished: %v", err)
		}
	})
}
