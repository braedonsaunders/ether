package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestPreviewAheadGivesWay(t *testing.T) {
	var busy atomic.Bool
	places := 1
	slot := func(ctx context.Context) (context.Context, func(), error) {
		if places == 0 {
			return nil, nil, transcode.ErrTooManyTranscodes
		}
		places--
		return ctx, func() { places++ }, nil
	}
	busy.Store(true)
	if _, _, err := admitPreviewAhead(t.Context(), busy.Load, slot); !errors.Is(err, transcode.ErrTooManyTranscodes) || places != 1 {
		t.Fatalf("beside a start or a slow conversion: %v, %d places", err, places)
	}
	busy.Store(false)
	job, release, err := admitPreviewAhead(t.Context(), busy.Load, slot)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := admitPreviewAhead(t.Context(), busy.Load, slot); !errors.Is(err, transcode.ErrTooManyTranscodes) {
		t.Errorf("without a free place: %v", err)
	}
	busy.Store(true)
	select {
	case <-job.Done():
	case <-time.After(10 * time.Second):
		t.Error("the frame in work goes on when playback needs the processor")
	}
	release()
	if places != 1 {
		t.Errorf("%d places after it", places)
	}
}
