package keep

import (
	"context"
	"sync/atomic"
	"testing"
)

// While the record is paused it still follows changes, but makes no hourly
// read; MarkAll after the pause starts that again.
func TestMirrorPaused(t *testing.T) {
	w := newReadyWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	w.account("p", "cred", "a")
	k, _ := w.readyFilm(1, "p", "a")
	var paused atomic.Bool
	paused.Store(true)
	m := w.mirror()
	m.Paused = paused.Load
	m.seams = &mirrorSeams{timer: (&fakeTimers{}).timer}
	t.Cleanup(m.Attach(w.s, nil, nil))
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx, w.s, nil, nil) }()
	defer func() { cancel(); <-done }()
	settled := func(what string, titles int, hourly bool) {
		t.Helper()
		waitFor(t, what, func() bool {
			return m.Status().Built && !m.hasWork() && m.Len() == titles && (m.nextFull.Load() != 0) == hourly
		})
	}
	settled("the first read", 1, false)
	w.readyFilm(2, "p", "a")
	settled("a change while paused", 2, false)
	paused.Store(false)
	m.MarkAll()
	settled("the read after the pause", 2, true)
	paused.Store(true)
	m.MarkAll()
	settled("the read as it is paused", 2, false)
	if _, ok := m.Lookup(k.TitleKey, AutoSlot); !ok {
		t.Error("the record answers nothing")
	}
}
