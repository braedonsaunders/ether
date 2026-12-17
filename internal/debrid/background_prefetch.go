package debrid

import (
	"context"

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
			data, err := f.block(ctx, idx, fetchPrefetch, min(maxRun, end-idx), ctx, nil)
			if err != nil {
				return err
			}
			core.AddPrefetchBytes(ctx, len(data))
		}
	}
	return ctx.Err()
}
