package frontend

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// How long the copies of a version a viewer picked have to open, counted from the press.
const (
	// PickedVersionWait is all they get, and what they get while no other version is
	// known to be ready.
	PickedVersionWait = 10 * time.Second
	// PickedSilentWait is what they get when one is, unless a copy delivers by then.
	PickedSilentWait = 4 * time.Second
	// SilentTitleWait is what they get once another copy of the title sent nothing.
	SilentTitleWait = 3 * time.Second
)

// SilentCopies is what the playback manager knows of copies that send nothing during this start.
type SilentCopies interface {
	// CopySilent is for the title: a picked version then gets SilentTitleWait.
	CopySilent(*core.User, core.RatingKey, core.ClientCaps) bool
	// NoteReleaseSilent ends what this viewer's app still prepares of it: the next
	// press asks it anew.
	NoteReleaseSilent(*core.User, core.RatingKey, core.ClientCaps, core.Release)
}

// ReadyInstead reports that another listed version of a title can take over for a picked
// one at once: its copy is known to be at hand and not known to be broken. A picture much
// smaller than the picked one is no reason to hurry, unless Auto itself would play it.
func ReadyInstead(row core.ReleaseVariant, selector string, picked core.Release, broken func(core.Release) bool) bool {
	id := row.ID
	if id == "" {
		id = row.Release.ID
	}
	return (row.Availability == core.VersionInstant || row.Availability == core.VersionCached) &&
		row.Release.ID != "" && !strings.HasPrefix(row.Release.ID, core.VersionSelectorPrefix) &&
		row.Release.ID != picked.ID && id != selector &&
		(row.Auto || row.Release.Info.ResolutionTier() >= min(720, picked.Info.ResolutionTier())) &&
		(broken == nil || !broken(row.Release))
}

// PickedPress is one press of Play on a version the viewer picked. Its clock stands still
// while an own file waits for its disk: one that sleeps takes 10 to 15 seconds, and the
// next copy would only wait for the same disk.
type PickedPress struct {
	mu      sync.Mutex
	began   time.Time
	counted time.Time     // up to when waits for a disk are counted
	disk    time.Duration // never more than one full wait: a disk that hangs is broken
}

func NewPickedPress(now time.Time) *PickedPress { return &PickedPress{began: now} }

// Took is how long the press has gone on, without the waits for a disk.
func (p *PickedPress) Took(now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return now.Sub(p.began) - p.disk
}

// waitedForDisk takes a wait off the clock and reports whether there is time for more.
func (p *PickedPress) waitedForDisk(from, to time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if from.Before(p.counted) {
		from = p.counted
	}
	if d := to.Sub(from); d > 0 {
		p.disk = min(p.disk+d, core.LocalStartupLimit)
		p.counted = to
	}
	return p.disk < core.LocalStartupLimit
}

// Limit ends the returned context when the press has gone on for last, or for silent when
// no copy gets anywhere by then; silent 0 is never. look says whether one does, and
// whether an own file waits for its disk. It has to say twice in a row that nothing comes:
// a copy that has just opened delivers nothing for a moment either.
//
// Both limits are for a copy that is still being opened. Once it is open (NoteCopyOpened)
// nothing more has to arrive, and what is left would look silent: the context then ends
// only with its caller.
func (p *PickedPress) Limit(ctx context.Context, silent, last time.Duration, look func() (arriving, disk bool)) (context.Context, context.CancelFunc) {
	const every = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(ctx)
	opened := make(chan struct{})
	ctx = core.OnCopyOpened(ctx, sync.OnceFunc(func() { close(opened) }))
	go func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		quiet := false
		for before := time.Now(); ; {
			select {
			case <-ctx.Done():
				return
			case <-opened:
				return
			case <-tick.C:
			}
			arriving, disk := look()
			now := time.Now()
			disk = disk && p.waitedForDisk(before, now)
			before = now
			was := quiet
			quiet = !arriving && !disk
			took := p.Took(now)
			if last > 0 && took >= last || silent > 0 && took >= silent && quiet && was {
				cancel()
				return
			}
		}
	}()
	return ctx, cancel
}
