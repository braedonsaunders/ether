package segcache

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type benchFilePool struct {
	fixedFilePool
	mu sync.Mutex
}

func (p *benchFilePool) WithAllocation(ctx context.Context, fn func(int64, int64, FileCandidates) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fixedFilePool.WithAllocation(ctx, fn)
}

// Each round starts full. A viewer stops after two writes. The continuing
// viewer writes new pieces, catching up with each picture next turn.
func BenchmarkPreviewPlayback(b *testing.B) {
	for _, mode := range []string{"alone", "pictures"} {
		b.Run(mode, func(b *testing.B) {
			for range b.N {
				measurePreviewPlayback(b, mode == "pictures")
			}
		})
	}
}

func measurePreviewPlayback(b *testing.B, pictures bool) {
	b.StopTimer()
	const budget, whole = 100 << 20, 80 << 20
	dir := b.TempDir()
	data := make([]byte, 512<<10)
	f, err := os.Create(filepath.Join(dir, "whole"))
	if err != nil {
		b.Fatal(err)
	}
	for range whole / len(data) {
		if _, err = f.Write(data); err != nil {
			f.Close()
			b.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	c := openT(b, dir, budget)
	c.SetFilePool(&benchFilePool{fixedFilePool: fixedFilePool{accounted: whole}})
	if err := c.Account(b.Context()); err != nil {
		b.Fatal(err)
	}
	for _, id := range []string{"stopping", "film"} {
		if err := c.Pin(id, livePlaybackPin); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 38 {
		mustPut(b, c, "stopping", i, data)
	}
	mustPut(b, c, "film", 0, data)
	mustPut(b, c, "old", 0, data)
	data = data[:64<<10]
	times := make([]time.Duration, 100)
	stopped, picture := make(chan error, 1), make(chan error, 1)
	var wrote, refused int
	var failures error
	ctx := b.Context()
	b.StartTimer()
	for i := range times {
		if i == 2 {
			go func() {
				stopped <- errors.Join(c.Unpin("stopping", livePlaybackPin), c.Remove("stopping"))
			}()
		}
		// Keep four puts beside the stop, then let its disk work finish.
		// Otherwise a fast caller can spend every sample on a full pool.
		if i == 6 {
			failures = errors.Join(failures, <-stopped)
		}
		if pictures {
			ready := make(chan struct{})
			go func() {
				close(ready)
				picture <- c.PutPreviewParts(ctx, "film", i+1, [8]byte{1}, nil, data)
			}()
			<-ready
		}
		begin := time.Now()
		err := c.Put("film", i, data)
		times[i] = time.Since(begin)
		if errors.Is(err, ErrPoolFull) {
			refused++
		} else if err != nil {
			failures = errors.Join(failures, err)
		}
		if pictures {
			if err := <-picture; err == nil {
				wrote++
			} else if !errors.Is(err, core.ErrPreviewBusy) && !errors.Is(err, core.ErrPreviewTaken) {
				failures = errors.Join(failures, err)
			}
		}
	}
	b.StopTimer()
	if failures != nil {
		b.Fatal(failures)
	}
	c.waitEvict()
	if err := c.Close(); err != nil {
		b.Fatal(err)
	}
	var disk int64
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err == nil {
			disk += info.Size()
		}
		return err
	}); err != nil {
		b.Fatal(err)
	}
	slices.Sort(times)
	b.ReportMetric(float64(times[98].Nanoseconds()), "p99-ns")
	b.ReportMetric(float64(times[99].Nanoseconds()), "max-ns")
	b.ReportMetric(float64(wrote), "pictures")
	b.ReportMetric(float64(refused), "refused")
	b.ReportMetric(float64(disk), "disk-B")
	b.ReportMetric(budget, "limit-B")
}
