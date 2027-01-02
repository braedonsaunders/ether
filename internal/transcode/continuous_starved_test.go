package transcode

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The decoder waits for pictures. Only when the sound goes on arriving
// meanwhile, and pictures go in that don't come out, has the input changed.
func TestADecoderWithoutPictures(t *testing.T) {
	const tick = 40 * time.Millisecond
	always := func(time.Duration) bool { return true }
	never := func(time.Duration) bool { return false }
	until := func(d time.Duration) func(time.Duration) bool {
		return func(at time.Duration) bool { return at < d }
	}
	burst := func(at time.Duration) bool { return at >= time.Second && at < 1240*time.Millisecond }
	from := func(d time.Duration) func(time.Duration) bool {
		return func(at time.Duration) bool { return at >= d }
	}
	for _, tc := range []struct {
		name     string
		queued   int                      // sound that waits already
		sound    func(time.Duration) bool // it arrives at this moment
		pictures func(time.Duration) bool // they go into the decoder; nil: nobody counts them
		back     time.Duration            // when a picture comes out again, 0 never
		changed  time.Duration            // when the change is told at the latest, 0 never
		early    time.Duration            // and not before
		full     time.Duration            // from when on full pictures go in
		stopped  time.Duration            // when the input is stopped because the picture's time began anew
		card     bool                     // and it says something about the card
	}{
		{name: "sound and picture stop, the queue is full", queued: 32, sound: never, pictures: never, back: 2 * time.Second},
		{name: "sound and picture stop, some sound still comes", queued: 20, sound: until(150 * time.Millisecond), pictures: never, back: 2 * time.Second},
		{name: "sound and picture stop, nobody counts pictures", queued: 32, sound: never, back: 2 * time.Second},
		{name: "the picture changes its kind", queued: 4, sound: always, pictures: always, changed: 1200 * time.Millisecond, card: true},
		{name: "the picture changes its kind, the queue is full", queued: 32, sound: always, pictures: always, changed: 1200 * time.Millisecond, card: true},
		{name: "the picture changes its kind, nobody counts", queued: 16, sound: always, changed: 800 * time.Millisecond, card: true},
		{name: "the picture changes its kind, sound in bursts", queued: 4, sound: func(at time.Duration) bool { return at%(2*time.Second) < 300*time.Millisecond }, pictures: always, changed: 4500 * time.Millisecond, card: true},
		{name: "all stop, a short burst comes, all stop again", queued: 20, sound: burst, pictures: burst, back: 3260 * time.Millisecond},
		{name: "the picture is away for half a second", queued: 4, sound: always, pictures: never, back: 500 * time.Millisecond},
		{name: "the picture is away for ten seconds", queued: 4, sound: always, pictures: from(10 * time.Second), back: 10100 * time.Millisecond},
		{name: "the picture comes a second late, no full one yet", queued: 4, sound: always, pictures: from(time.Second), full: 9 * time.Second, back: 1100 * time.Millisecond},
		{name: "the picture is back and does not come out", queued: 4, sound: always, pictures: from(4 * time.Second), full: 6 * time.Second, early: 7 * time.Second, changed: 7500 * time.Millisecond},
		{name: "the picture's time begins anew while it is away", queued: 4, sound: always, pictures: never, stopped: 2 * time.Second, early: 2 * time.Second, changed: 2200 * time.Millisecond},
		{name: "a picture goes in every eight seconds", queued: 4, sound: always, pictures: func(at time.Duration) bool { return at%(8*time.Second) < tick }, back: 16100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer func() {
					cancel()
					time.Sleep(20 * time.Second)
				}()
				p := &continuousProcess{ctx: ctx, done: make(chan struct{}), stderr: newTailBuffer(1)}
				time.AfterFunc(20*time.Second, func() { close(p.done); cancel() }) // it waits for good
				start, in := time.Now(), atomic.Int64{}
				d := &continuousDecoder{continuousProcess: p}
				if tc.pictures != nil {
					d.picturesIn = func() (PictureCount, bool) {
						n := PictureCount{All: in.Load(), Full: 7}
						if at := time.Since(start); at < tc.full {
							return n, true
						} else if tc.stopped > 0 && at >= tc.stopped {
							n.Anew = 188
						}
						n.Full += n.All
						return n, true
					}
				}
				if tc.pictures != nil { // as the relay counts them
					go func() {
						for ctx.Err() == nil {
							if tc.pictures(time.Since(start)) {
								in.Add(1)
							}
							time.Sleep(tick)
						}
					}()
				}
				vq, aq := make(chan decoderBuffer, 8), make(chan decoderBuffer, 32)
				put := func() { // as the reader of the socket does
					b := decoderBuffer{data: []byte{byte(d.reads[1].Add(1) - 1)}}
					select {
					case aq <- b:
					case <-ctx.Done():
					}
				}
				for range tc.queued {
					put()
				}
				go func() {
					for ctx.Err() == nil {
						if tc.sound(time.Since(start)) {
							put()
						}
						time.Sleep(tick)
					}
				}()
				if tc.back > 0 {
					time.AfterFunc(tc.back, func() { d.reads[0].Add(1); vq <- decoderBuffer{data: []byte{1}} })
				}
				var told atomic.Bool
				go func() {
					for ctx.Err() == nil && !told.Load() {
						if starved, _ := d.StarvingErrors(); starved >= 500*time.Millisecond {
							told.Store(true)
						}
						time.Sleep(tick)
					}
				}()
				_, err := d.receive(p, vq, aq, true, liveVideoStarved)
				took := time.Since(start)
				if tc.changed == 0 {
					if err != nil || told.Load() {
						t.Fatalf("after %v: %v, another decoder asked for: %v", took, err, told.Load())
					}
				} else if !errors.Is(err, ErrInputChanged) || took > tc.changed || took < tc.early {
					t.Fatalf("after %v: %v", took, err)
				}
				if d.videoStarved.Load() != tc.card {
					t.Errorf("says something about the card: %v, want %v", !tc.card, tc.card)
				}
				var back PictureBackError
				if is := errors.As(err, &back); is != (tc.early > 0) || (back.At == 188) != (tc.stopped > 0) {
					t.Errorf("told as a picture that was away: %v, stopped at %d", is, back.At)
				}
				// ffmpeg was never kept from reading on.
				sound := d.reads[1].Load()
				if tc.early > 0 && sound < int64(took/tick) {
					t.Errorf("%d of %d pieces of sound were taken", sound, int64(took/tick))
				}
				if tc.early > 0 {
					return
				}
				// The sound comes out as it went in, wherever it waited.
				for want := range sound {
					b, err := d.receive(p, aq, vq, true, liveAudioStarved)
					if err != nil || b.data[0] != byte(want) {
						t.Fatalf("sound %d comes as %v, %v", want, b.data, err)
					}
				}
			})
		})
	}
}
