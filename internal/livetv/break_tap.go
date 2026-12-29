package livetv

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type breakObservation struct {
	input  markers.BreakInput
	points []markers.BreakPoint
}
type breakTapDecoder struct {
	transcode.Decoder
	mu     sync.Mutex
	once   sync.Once
	closed bool
	tap    *markers.BreakTap
	input  markers.BreakInput
	format transcode.RawFormat
	at     time.Duration
	output chan<- breakObservation
}

func (d *breakTapDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	frame, err := d.Decoder.Next(ctx)
	if err != nil {
		return frame, err
	}
	d.mu.Lock()
	if !d.closed {
		span := time.Duration(d.format.FPSDen) * time.Second / time.Duration(d.format.FPSNum)
		d.tap.Frame(d.at, span, frame.Video, frame.PCM, d.format.Width, d.format.Height)
		d.at += span
	}
	d.mu.Unlock()
	return frame, nil
}
func (d *breakTapDecoder) Close() error {
	d.once.Do(func() {
		d.mu.Lock()
		d.closed = true
		points := append(d.tap.Points(), markers.ChapterBreaks(d.input.Info)...)
		d.mu.Unlock()
		if len(points) > 0 {
			select {
			case d.output <- breakObservation{d.input, points}:
			default:
			}
		}
	})
	return d.Decoder.Close()
}

// storeBreakObservation merges what an airing showed with what earlier ones did, and
// saves the result with the channels.
func (s *Service) storeBreakObservation(observed breakObservation) {
	ctx, cancel := context.WithTimeout(s.serviceContext(), 5*time.Second)
	defer cancel()
	if err := s.o.BreakPoints.ObservePoints(ctx, observed.input, observed.points); err != nil {
		s.o.Logger.Debug("act breaks not stored", "key", observed.input.Key, "error", err)
		return
	}
	merged, err := s.o.BreakPoints.CachedBreakPoints(ctx, observed.input)
	if err != nil || len(merged) == 0 {
		return // an episode of estimated length stores nothing
	}
	s.publishBreaks(observed.input.Key, merged, observed.input.Info.Duration.Milliseconds(), observed.input.ReleaseID, observed.input.Revision)
}
