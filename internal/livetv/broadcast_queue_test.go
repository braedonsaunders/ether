package livetv

import (
	"context"
	"encoding/binary"
	"runtime/debug"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestBroadcastFrameQueuePreservesPCMDuringDip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newBroadcastFrameQueue(30)
		origin := time.Now()
		done := make(chan struct{})
		repeated := 0
		longest, held := 0, 0
		go func() {
			defer close(done)
			var previous byte
			for tick := 0; tick < 300; tick++ {
				if tick == 60 {
					time.Sleep(4 * time.Second)
				}
				frame, ok := q.pop(context.Background())
				if !ok || int(binary.LittleEndian.Uint32(frame.PCM)) != tick {
					t.Errorf("audio lost or reordered at tick %d", tick)
					return
				}
				if tick > 0 && frame.Video[0] == previous {
					repeated++
					held++
				} else {
					held = 1
				}
				longest = max(longest, held)
				if tick == 100 && frame.Video[0] != 100 {
					t.Error("element cut lost its exact picture during pressure")
				}
				previous = frame.Video[0]
			}
		}()
		for tick := 0; tick < 300; tick++ {
			pcm := make([]byte, 4)
			binary.LittleEndian.PutUint32(pcm, uint32(tick))
			q.push(transcode.RawFrame{Video: []byte{byte(tick)}, PCM: pcm}, tick == 100, false)
			time.Sleep(time.Until(origin.Add(time.Duration(tick+1) * time.Second / 30)))
		}
		<-done
		if longest > 3 {
			t.Fatalf("pressure froze the picture for %d ticks", longest)
		}
		if repeated == 0 {
			t.Fatal("slow encoder did not select repeated video")
		}
		q.mu.Lock()
		defer q.mu.Unlock()
		if len(q.frames)-q.head != 0 || q.repeating {
			t.Fatal("encoder did not catch up after the dip")
		}
	})
}

// Deep backlog does not retain each incoming raw picture. Up to queueWaits, audio and the exact
// picture on an element cut survive and motion continues while the pictures fit.
func TestBroadcastDeepDipBoundsPictures(t *testing.T) {
	q := newBroadcastFrameQueue(30)
	for tick := 0; tick < queueWaits*30; tick++ {
		pcm := make([]byte, 4)
		binary.LittleEndian.PutUint32(pcm, uint32(tick))
		q.push(transcode.RawFrame{Video: append([]byte(nil), pcm...), PCM: pcm}, tick == 200, false)
	}
	pictures := map[*byte]bool{}
	longest := 0
	for tick := 0; tick < queueWaits*30; tick++ {
		frame, ok := q.pop(context.Background())
		if !ok || int(binary.LittleEndian.Uint32(frame.PCM)) != tick {
			t.Fatal("audio lost in deep backlog", tick)
		}
		pictures[&frame.Video[0]] = true
		longest = max(longest, tick-int(binary.LittleEndian.Uint32(frame.Video)))
		if tick == 200 && binary.LittleEndian.Uint32(frame.Video) != 200 {
			t.Fatal("element cut lost in deep backlog")
		}
	}
	t.Logf("%d queued pictures, longest repeat %d ticks", len(pictures), longest)
	if longest >= 9 {
		t.Errorf("old picture repeated for %d ticks", longest)
	}
	// 30 at full rate, 50 at one in three, 20 at one in nine, plus the cut.
	if len(pictures) > 101 {
		t.Fatalf("deep backlog retained %d distinct pictures", len(pictures))
	}
}

// Below-realtime picture ingestion must adapt before accumulating enough lag
// to exhaust a cold viewer's first segment. Every PCM tick and cut survives.
func TestBroadcastSlowEncoderPreservesOpeningCushion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newBroadcastFrameQueue(30)
		origin := time.Now()
		done := make(chan struct{})
		repeated := 0
		go func() {
			defer close(done)
			for tick := 0; tick < 300; tick++ {
				frame, ok := q.pop(t.Context())
				if !ok || int(binary.LittleEndian.Uint32(frame.PCM)) != tick {
					t.Errorf("audio lost at tick%d", tick)
					return
				}
				if tick == 100 && frame.Video[0] != 100 {
					t.Error("cut picture lost")
				}
				cost := 40 * time.Millisecond
				if frame.RepeatVideo {
					repeated++
					cost = time.Millisecond
				}
				time.Sleep(cost)
			}
		}()
		for tick := 0; tick < 300; tick++ {
			pcm := make([]byte, 4)
			binary.LittleEndian.PutUint32(pcm, uint32(tick))
			_, _, pending := q.push(transcode.RawFrame{Video: []byte{byte(tick)}, PCM: pcm}, tick == 100, true)
			if pending >= 15 {
				t.Fatalf("slow picture ingress exhausted opening cushion: %d ticks", pending)
			}
			time.Sleep(time.Until(origin.Add(time.Duration(tick+1) * time.Second / 30)))
		}
		<-done
		if repeated == 0 {
			t.Fatal("slow encoder never adapted")
		}
	})
}

// An encoder that is late once does not cost a picture, however far the decoders work
// ahead. One that hangs takes no other channel's room, and all together stay under
// the limit.
func TestALateEncoderHasRoomForItsPictures(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(previous)
	const mb = 1 << 20
	for _, tc := range []struct {
		name     string
		fps      int
		channels int
		limit    int64 // of all waiting pictures
		late     time.Duration
		idle     bool // the decoders have nothing ahead
		hangs    bool // the first encoder takes nothing any more
		uhd      bool
	}{
		{"one channel, 50 a second, nothing decoded ahead", 50, 1, 270 * mb, 500 * time.Millisecond, true, false, false},
		{"one channel, 50 a second", 50, 1, 270 * mb, 500 * time.Millisecond, false, false, false},
		{"one channel, 60 a second", 60, 1, 270 * mb, 500 * time.Millisecond, false, false, false},
		{"one channel, enough memory", 60, 1, 1024 * mb, time.Second - time.Second/60, false, false, false},
		{"four channels, 50 a second", 50, 4, 512 * mb, 300 * time.Millisecond, false, false, false},
		{"four channels, 60 a second", 60, 4, 512 * mb, 300 * time.Millisecond, false, false, false},
		{"four channels, one hangs", 60, 4, 512 * mb, 300 * time.Millisecond, false, true, false},
		{"one 4K channel, 50 a second", 50, 1, 540 * mb, 400 * time.Millisecond, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			debug.SetMemoryLimit(8 * tc.limit)
			f := transcode.RawFormat{Width: 1920, Height: 1080, FPSNum: tc.fps, FPSDen: 1}
			if tc.uhd {
				f.Width, f.Height = 3840, 2160
			}
			size := rawPictureBytes(f)
			over, cancel := context.WithCancel(t.Context())
			cancel()
			var ahead []*transcode.RawElastic
			var queues []*broadcastFrameQueue
			held := make([]int, tc.channels)
			for i := range tc.channels {
				share := transcode.NewRawShare(f)
				defer share.Close()
				e := share.Elastic(size, broadcastInputFree, 3*tc.fps, func() int { return held[i] })
				defer e.Close()
				q := newBroadcastFrameQueue(tc.fps)
				q.guarantee(broadcastGuaranteedPictures, size)
				defer q.close()
				ahead, queues = append(ahead, e), append(queues, q)
			}
			decode := func() {
				for i := range held {
					for !tc.idle && held[i] < 3*tc.fps && ahead[i].Acquire(over) == nil {
						held[i]++
					}
				}
			}
			decode()
			for i, n := range held {
				if !tc.idle && n < tc.fps/4 {
					t.Errorf("the decoder of channel %d may hold only %d pictures", i, n)
				}
			}
			pictures := make([]byte, int(size)+64*tc.fps)
			push := func(q *broadcastFrameQueue, n int) (repeated int) {
				for i := range n {
					decode()
					q.push(transcode.RawFrame{Video: pictures[i : i+int(size)]}, false, false)
					sum := int64(0)
					for i, q := range queues {
						sum += int64(max(0, held[i]-broadcastInputFree)+broadcastGuaranteedPictures) * size
						for _, frame := range q.frames[q.head:] {
							sum += frame.charge
						}
					}
					if sum > tc.limit {
						t.Fatalf("%d MB wait, the limit is %d", sum/mb, tc.limit/mb)
					}
				}
				for _, frame := range q.frames[q.head:] {
					if frame.frame.RepeatVideo {
						repeated++
					}
				}
				return repeated
			}
			late := queues
			if tc.hangs {
				push(queues[0], 3*tc.fps)
				late = queues[1:]
			}
			for i, q := range late {
				n := int(tc.late * time.Duration(tc.fps) / time.Second)
				if repeated := push(q, n); repeated != 0 {
					t.Errorf("channel %d repeats %d of %d pictures", i, repeated, n)
				}
			}
		})
	}
}

// What waits for an encoder that is too slow is mostly one picture again and again. Up
// to twelve seconds of it are encoded as before, so that a pause of the encoder costs no
// sound. More is left out in whole segments, sound and picture together, and as soon as
// the encoder has room again the person sees what is on now.
func TestWhatWaitsTooLongIsLeftOut(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fps       int
		piece     int64 // ticks
		tolerance int
		slow      int // seconds
		rate      int // ticks it takes for every hundred
		left      bool
	}{
		{"the encoder stands for ten seconds", 50, 100, 0, 10, 0, false},
		{"three quarters for half a minute", 50, 100, 0, 30, 75, false},
		{"three quarters for five minutes", 50, 100, 0, 300, 75, true},
		{"two fifths for five minutes", 50, 100, 0, 300, 40, true},
		{"it stands for five minutes", 50, 100, 0, 300, 0, true},
		{"29.97 pictures, three quarters for five minutes", 30, 60, 0, 300, 75, true},
		{"29.97 pictures, four-second segments, well ahead", 30, 120, 67, 300, 75, true},
		{"59.94 pictures, well ahead", 60, 120, 131, 300, 75, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fps := tc.fps
			q := newBroadcastFrameQueue(fps)
			q.guarantee(broadcastGuaranteedPictures, 1000)
			q.setTolerance(tc.tolerance)
			q.pieceAt = func(tick int64) (int64, int64) { return (tick + tc.piece - 1) / tc.piece * tc.piece, tc.piece }
			defer q.close()
			// The encoder counts for itself, and refuses a sound that isn't the next.
			credit, count, lost, waited, fresh, breaks := 0, int64(0), int64(0), 0, int64(-1), 0
			run := func(from, ticks, rate int) (new int) {
				for i := from; i < from+ticks; i++ {
					video, pcm := make([]byte, 1000), make([]byte, 8)
					binary.BigEndian.PutUint64(video, uint64(i))
					binary.BigEndian.PutUint64(pcm, uint64(i))
					q.push(transcode.RawFrame{Video: video, PCM: pcm}, false, false)
					waited = max(waited, q.pending())
					for credit += rate; credit >= 100 && q.pending() > 0; credit -= 100 {
						f, _ := q.pop(t.Context())
						if f.LeftOut%tc.piece != 0 || f.LeftOut > 0 && count%tc.piece != 0 {
							t.Fatalf("%d ticks are left out before tick %d, segments have %d", f.LeftOut, count, tc.piece)
						}
						count, lost = count+f.LeftOut, lost+f.LeftOut
						if f.LeftOut > 0 {
							breaks++
						}
						sound, picture := int64(binary.BigEndian.Uint64(f.PCM)), int64(binary.BigEndian.Uint64(f.Video))
						if sound != count || picture > sound || !f.RepeatVideo && picture != sound {
							t.Fatalf("at tick %d came sound %d with picture %d", count, sound, picture)
						}
						if count++; !f.RepeatVideo {
							fresh, new = picture, new+1
						}
					}
					if q.pending() == 0 {
						credit = 0
					}
				}
				return new
			}
			n := tc.slow * fps
			run(0, n, tc.rate)
			if limit := max(queueWaits*fps, tc.tolerance+6*fps) + int(tc.piece); waited > limit {
				t.Fatalf("%d ticks waited", waited)
			}
			if breaks > 3*tc.slow/60 {
				t.Errorf("%d breaks in %d s, each with a new encoder", breaks, tc.slow)
			}
			t.Logf("%d breaks in %d s", breaks, tc.slow)
			if tc.left {
				if minute := run(n, 60*fps, tc.rate); tc.rate > 0 && minute < 60*fps/6 {
					t.Errorf("%d new pictures in a minute", minute)
				}
				n += 60 * fps
			}
			seconds := 0
			for ; seconds == 0 || fresh < int64(n-fps); seconds++ { // the load goes away
				run(n, fps, 250)
				n += fps
			}
			t.Logf("a new picture %d s after the load went away, %d of %d ticks left out", seconds, lost, n)
			if tc.left && seconds > 8 {
				t.Errorf("a new picture only %d s after the load went away", seconds)
			}
			run(n, 20*fps, 250)
			n += 20 * fps
			if (lost > 0) != tc.left || count+int64(q.pending()) != int64(n) {
				t.Errorf("%d ticks were left out, the encoder is at %d of %d", lost, count, n)
			}
			if fresh < int64(n-3) {
				t.Errorf("in the end the newest picture is %d ticks old", int64(n)-fresh)
			}
		})
	}
}

// Two sizes of one channel, and one of them has left ten seconds out. Whoever goes from
// one to the other, either way, sees nothing twice and waits for nothing, and his list
// has every number, the right time and a marked break where something is missing.
func TestASizeThatLeftSomethingOutKeepsItsPlaceBesideTheOther(t *testing.T) {
	origin := time.Unix(10_000, 0)
	at := func(seq int64) time.Time { return origin.Add(time.Duration(seq) * 2 * time.Second) }
	setup := func() (short, whole *stagedIndex, publish func(until int64)) {
		short, whole = &stagedIndex{name: "short"}, &stagedIndex{name: "whole"}
		short.run(nil, 0, at(0), 5, 1080)
		whole.run(nil, 0, at(0), 5, 720)
		next, ran := int64(5), false
		return short, whole, func(until int64) {
			for ; next < until; next++ {
				publishMore(whole, at(next), next)
				if next >= 10 && !ran {
					short.run(nil, 10, at(10), 1, 1080)
					ran = true
				} else if next > 10 {
					publishMore(short, at(next), next)
				}
			}
		}
	}
	check := func(t *testing.T, view *broadcastTimeline, missing time.Duration, breaks int) {
		t.Helper()
		listed := view.window(time.Time{}, deliveryEnd)
		gap, spans := time.Duration(0), 1
		for i, s := range listed[1:] {
			before := listed[i]
			if s.Seq != before.Seq+1 {
				t.Fatalf("number %d follows %d", s.Seq, before.Seq)
			}
			step := s.Start.Sub(before.Start.Add(before.Duration))
			if step < 0 || step > 0 && s.span == before.span {
				t.Fatalf("number %d begins %s after the one before, break: %v", s.Seq, step, s.span != before.span)
			}
			gap += step
			if s.span != before.span {
				spans++
			}
		}
		if last := listed[len(listed)-1]; gap != missing || spans != breaks+1 || !last.Start.Equal(at(14)) {
			t.Fatalf("%s are missing, %d breaks, the last begins at %s", gap, spans-1, last.Start.Sub(origin))
		}
	}
	t.Run("he stays", func(t *testing.T) {
		short, _, publish := setup()
		view := &broadcastTimeline{}
		view.follow(short, 0, nil)
		publish(15)
		view.follow(short, 0, nil)
		check(t, view, 10*time.Second, 1)
	})
	t.Run("from the short one to the whole one", func(t *testing.T) {
		short, whole, publish := setup()
		view := &broadcastTimeline{}
		view.follow(short, 0, nil)
		publish(14)
		publishMore(whole, at(14), 14)
		view.follow(whole, 0, nil)
		check(t, view, 10*time.Second, 2) // it had left them out before he went
	})
	t.Run("from the short one to the whole one, before", func(t *testing.T) {
		short, whole, publish := setup()
		view := &broadcastTimeline{}
		view.follow(short, 0, nil)
		publish(8)
		view.follow(whole, 0, nil)
		publish(15)
		view.follow(whole, 0, nil)
		check(t, view, 0, 1)
	})
	t.Run("from the whole one to the short one", func(t *testing.T) {
		short, whole, publish := setup()
		view := &broadcastTimeline{}
		publish(8)
		view.follow(whole, 0, nil)
		view.follow(short, 0, nil) // it has nothing yet that he has not seen
		publish(10)
		view.follow(whole, 0, nil)
		publish(14)
		publishMore(short, at(14), 14)
		view.follow(short, 0, nil)
		check(t, view, 0, 1)
	})
}

// Every break is a new run in a viewer's list. On a server that stays too slow there are
// many, and the hour behind him stays all the same.
func TestTheHourBehindOutlivesManyBreaks(t *testing.T) {
	origin := time.Unix(10_000, 0)
	at := func(seq int64) time.Time { return origin.Add(time.Duration(seq) * 2 * time.Second) }
	index, view := &stagedIndex{name: "one"}, &broadcastTimeline{}
	index.run(nil, 0, at(0), 300, 1080) // ten minutes
	view.follow(index, 0, nil)
	for i := range int64(20) {
		seq := 305 + 10*i
		index.run(nil, seq, at(seq), 5, 1080)
		view.follow(index, 0, nil)
	}
	view.keepFrom(at(0))
	listed := view.window(at(0), deliveryEnd)
	if len(listed) != 400 || !listed[0].Start.Equal(at(0)) {
		t.Fatalf("%d segments are listed, from %s", len(listed), listed[0].Start.Sub(origin))
	}
	for i, s := range listed {
		if span, got, ok := view.find(s.Seq); s.Seq != int64(i) || !ok || span != s.span || !got.Start.Equal(s.Start) {
			t.Fatalf("number %d at place %d: found %v", s.Seq, i, ok)
		}
	}
	view.keepFrom(at(310).Add(deliveryRetention))
	if first := view.window(time.Time{}, deliveryEnd)[0]; first.Start.Before(at(305)) {
		t.Fatalf("what lies behind the window is still kept from %s", first.Start.Sub(origin))
	}
	for i := range int64(deliverySpanLimit) {
		other := &stagedIndex{name: "other"}
		other.run(nil, 500+i, at(500+i), 1, 1080)
		view.follow(other, 0, nil)
	}
	if n := len(view.spans); n != deliverySpanLimit {
		t.Fatalf("%d outputs are kept", n)
	}
}

func publishMore(i *stagedIndex, at time.Time, seq int64) {
	last := i.segments[len(i.segments)-1]
	last.Seq, last.Start = seq, at
	i.segments = append(i.segments, last)
}

func TestBroadcastFiveSecondsBehind(t *testing.T) {
	q := newBroadcastFrameQueue(30)
	defer q.close()
	for tick := range 450 {
		b := binary.LittleEndian.AppendUint32(nil, uint32(tick))
		q.push(transcode.RawFrame{Video: b, PCM: b}, false, false)
		if tick >= 150 {
			f, _ := q.pop(t.Context())
			f.ReleaseVideo()
		}
	}
	for tick := 300; tick < 450; tick++ {
		f, _ := q.pop(t.Context())
		if got := int(binary.LittleEndian.Uint32(f.Video)); got != tick-tick%3 || int(binary.LittleEndian.Uint32(f.PCM)) != tick {
			t.Fatalf("tick %d got picture %d, want %d", tick, got, tick-tick%3)
		}
		f.ReleaseVideo()
	}
}

func TestBroadcastDeepDipWithoutRoom(t *testing.T) {
	const size, ticks = 1920 * 1080 * 3 / 2, queueWaits * 30
	previous := debug.SetMemoryLimit(4 << 30)
	defer debug.SetMemoryLimit(previous)
	q := newBroadcastFrameQueue(30)
	q.guarantee(broadcastGuaranteedPictures, size)
	defer q.close()
	// Offset the slices so each tick has a distinct picture identity.
	data := make([]byte, size+ticks)
	for tick := range ticks {
		q.push(transcode.RawFrame{Video: data[tick : tick+size], PCM: binary.LittleEndian.AppendUint32(nil, uint32(tick))}, tick == 350, false)
	}
	charged := int64(broadcastGuaranteedPictures * size)
	for _, f := range q.frames {
		charged += f.charge
	}
	if charged > 512<<20 {
		t.Fatalf("charged %d above shared ceiling", charged)
	}
	refused := 0
	for tick := range ticks {
		f, _ := q.pop(t.Context())
		if int(binary.LittleEndian.Uint32(f.PCM)) != tick || tick == 350 && &f.Video[0] != &data[tick] {
			t.Fatalf("lost sound or cut at %d", tick)
		}
		if tick >= 180 && tick%9 == 0 && f.RepeatVideo {
			refused++
		}
		f.ReleaseVideo()
	}
	t.Logf("charged %d bytes, %d fresh pictures refused in the last six seconds", charged, refused)
	if refused == 0 {
		t.Fatal("did not exercise a full queue budget")
	}
}
