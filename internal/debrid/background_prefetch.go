package debrid

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// Finish a run before starting the next one. A rejected run ends the job
// without sending any of its remaining ranges into the cooldown.
func (f *remoteFile) prefetchSerial(ctx context.Context, ranges [][2]int64, maxRun int64) error {
	for _, r := range ranges {
		end := min((r[1]+f.e.block-1)/f.e.block, f.nblocks)
		for idx := r[0] / f.e.block; r[1] > r[0] && idx < end; idx++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !isTailPrefetch(ctx) && f.playback.Load() > 0 {
				return nil
			}
			f.bmu.Lock()
			present := f.presentLocked(idx)
			f.bmu.Unlock()
			if present {
				continue
			}
			data, err := f.prefetchBlock(ctx, idx, min(maxRun, end-idx))
			if err != nil {
				return err
			}
			core.AddPrefetchBytes(ctx, len(data))
		}
	}
	return ctx.Err()
}

// backgroundRun uses 128 MiB when the owner leaves the request size on
// automatic. The caller still bounds the run to the bytes it needs.
func (f *remoteFile) backgroundRun(maxRun int64) int64 {
	if f.e.cache != nil && f.e.svc.Config().ChunkBytes <= 0 {
		return max(maxRun, (128<<20)/f.e.block)
	}
	return maxRun
}

func (f *remoteFile) prefetchBlock(ctx context.Context, idx, blocks int64) ([]byte, error) {
	blocks = f.limitLargeRun(blocks)
	plain := max(1, int64(defaultMaxRunBytes)/f.e.block)
	if blocks <= plain {
		return f.block(ctx, idx, fetchPrefetch, blocks, ctx, nil)
	}
	run := context.WithValue(ctx, spanFallbackKey{}, plain)
	run = context.WithValue(run, refillBatchKey{}, int64(1))
	data, err := f.block(ctx, idx, fetchPrefetch, blocks, run, nil)
	if errors.Is(err, core.ErrBudgetExhausted) && ctx.Err() == nil {
		return f.block(ctx, idx, fetchPrefetch, plain, ctx, nil)
	}
	if clipped := f.limitLargeRun(blocks); errors.Is(err, errRunCancelled) && ctx.Err() == nil && clipped < blocks {
		return f.block(ctx, idx, fetchPrefetch, clipped, ctx, nil)
	}
	return data, err
}

func (s *httpSource) downloadAhead(caller, epoch context.Context, from, end, maxRun int64) {
	f := s.f
	run := f.limitLargeRun(f.backgroundRun(maxRun))
	last := min(f.nblocks-1, (end-1)/f.e.block, from+s.aheadBudget()/f.e.block)
	for idx := from + 1; idx <= last; idx++ {
		f.bmu.Lock()
		present, active := f.presentLocked(idx), f.runCount
		f.bmu.Unlock()
		if active > 0 {
			return
		}
		if present {
			continue
		}
		select {
		case f.raSlots <- struct{}{}:
		default:
			return
		}
		ctx, cancel := context.WithCancel(inheritReadPriority(epoch, caller))
		ctx = core.WithReadOrigin(ctx, "download.original", "sequential transfer")
		stop := context.AfterFunc(caller, cancel)
		release := context.CancelFunc(func() { stop(); cancel() })
		ctx = context.WithValue(ctx, runDoneKey{}, release)
		ctx = context.WithValue(ctx, refillBatchKey{}, int64(1))
		ctx = context.WithValue(ctx, spanFallbackKey{}, maxRun)
		if _, started := f.startRun(ctx, idx, min(run, last-idx+1), fetchReadAhead, true); !started {
			release()
			<-f.raSlots
		}
		return
	}
}
