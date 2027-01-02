package core

import (
	"context"
)

// SearchCacheRefiller requests best-effort, non-blocking candidate recovery for
// an open detail page. Unattended callers use WarmupSearchCacheRefiller.
// It searches only; it must not resolve or replace a playback source.
// The resolver owns the work independently of request/warm-up cancellation
// and joins it on Close.
// A nil signal means skipped; otherwise the signal closes when the existing
// or newly admitted refill finishes (not necessarily successfully).
type SearchCacheRefiller interface {
	RefillSearchCache(*Title) <-chan struct{}
}

// WarmupSearchCacheRefiller recovers picker candidates for unattended work
// from caches and retained evidence.
type WarmupSearchCacheRefiller interface {
	RefillWarmupSearchCache(*Title) <-chan struct{}
}

// ReleaseBlockChecker lets stored source consumers honor durable owner blocks.
// Errors must prevent reuse, rather than silently bypassing the blocklist.
type ReleaseBlockChecker interface {
	ReleaseBlocked(context.Context, string) (bool, error)
}

// ReleaseBatchBlockChecker batches ReleaseBlocked across many release IDs so
// list pages do not execute one blocklist SELECT per remembered resume row.
type ReleaseBatchBlockChecker interface {
	ReleasesBlocked(context.Context, []string) (map[string]bool, error)
}

// PreferenceFallbackObserver records when another copy played in place of a pick.
type PreferenceFallbackObserver interface {
	RecordPreferenceFallback(context.Context, ResolveRequest, string, string)
}
