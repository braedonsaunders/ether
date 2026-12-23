package localmedia

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestRunnerKickAfterClose(t *testing.T) {
	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	runner := NewRunner(svc, RunnerOptions{})
	runner.Close()
	runner.Kick("1")
	runner.KickScan("1")
	runner.KickDir("1", "movies")
	runner.Close() // Drain any work a regression allowed through.

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.roots) != 0 {
		t.Fatal("a kick registered a root after Close")
	}
}

func TestRunnerCloseDrainsQueuedKickWithoutStart(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	finished := make(chan struct{})
	runner := NewRunner(svc, RunnerOptions{
		OnScanFinished: func(context.Context, Root) { close(finished) },
	})
	t.Cleanup(runner.Close)
	closed := make(chan struct{})
	func() {
		// Hold the lifecycle lock until Close has canceled the base
		// context so the accepted scan cannot start ahead of shutdown.
		life := runner.lifecycle(root.ID)
		life.mu.Lock()
		defer life.mu.Unlock()
		runner.KickScan(strconv.FormatInt(root.ID, 10))
		go func() {
			runner.Close()
			close(closed)
		}()
		select {
		case <-runner.baseCtx.Done():
		case <-ctx.Done():
			t.Fatal("Close did not cancel the base context")
		}
	}()

	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("Close did not drain the queued scan")
	}
	select {
	case <-finished:
	default:
		t.Fatal("Close returned before the queued scan finished")
	}
}

func TestRunnerCloseCancelsKickAfterStart(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	scanErr := make(chan error, 1)
	runner := NewRunner(svc, RunnerOptions{
		BeginIdentify: func(scanCtx context.Context) context.Context {
			close(entered)
			select {
			case <-scanCtx.Done():
				scanErr <- scanCtx.Err()
			case <-ctx.Done():
				scanErr <- ctx.Err()
			}
			return scanCtx
		},
	})
	t.Cleanup(runner.Close)
	if err := runner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// Start with no roots so the only scan comes from the kick.
	root, err := svc.CreateRoot(ctx, 7, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runner.KickScan(strconv.FormatInt(root.ID, 10))
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("kicked scan did not reach identification")
	}
	runner.Close()

	select {
	case err := <-scanErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("scan context error = %v, want context.Canceled", err)
		}
	default:
		t.Fatal("Close returned before the kicked scan left identification")
	}
}
