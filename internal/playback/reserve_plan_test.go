package playback

import (
	"cmp"
	"math"
	"testing"
	"time"
)

const (
	mbps20 = 2_500_000  // bytes per second
	mbps80 = 10_000_000 // bytes per second
)

// cbrMap is a constant-bitrate two-hour file.
func cbrMap(bytesPerSecond int64) TimeMap {
	return TimeMap{Size: bytesPerSecond * 7200, Duration: 2 * time.Hour}
}

// vbrMap runs at 10 MB/s to 600 s, 40 MB/s to 700 s, then 5 MB/s to the end.
// Its whole-file average (about 5.9 MB/s) is far from the scene at 600 s.
func vbrMap() TimeMap {
	return TimeMap{Size: 10_000_000_000 + 6500*5_000_000, Duration: 2 * time.Hour, Points: []IndexPoint{
		{Offset: 6_000_000_000, Time: 600 * time.Second},
		{Offset: 10_000_000_000, Time: 700 * time.Second},
	}}
}

func secs(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

func adaptiveBudget(media, rate float64) func(int64) int64 {
	return func(limit int64) int64 {
		n, _ := sourceReserveBudget(limit, media, rate)
		return n
	}
}

// The rule pinned here: an enabled direct-play reserve aims for
// max(floor, readAhead); its bytes are the time-map delta from the playhead
// to that target, bounded only by the cache share and an explicit debrid
// read-ahead; until is what the planned bytes reach, never the unmet target.
func TestPlanReserveSizesDirectPlayFromTime(t *testing.T) {
	const GB = 1_000_000_000
	const MB = 1_000_000
	tail80 := int64(4 * mbps80)
	cases := []struct {
		name      string
		tm        TimeMap
		pos       time.Duration
		duration  time.Duration // media duration; zero means the map's
		readAhead time.Duration
		floor     time.Duration
		cache     int64 // UsageLimit; zero value means unbounded here
		holders   int
		noCache   bool
		chunks    int
		chunk     int64
		inexact   bool
		budget    func(int64) int64
		capped    bool
		wantN     int64
		wantUntil time.Duration
		wantShort int64
	}{
		{name: "20 Mbit/s 1 min floor 90 s", tm: cbrMap(mbps20), readAhead: time.Minute, floor: 90 * time.Second,
			wantN: 225*MB + 4*mbps20, wantUntil: 690 * time.Second},
		{name: "80 Mbit/s 1 min floor 90 s", tm: cbrMap(mbps80), readAhead: time.Minute, floor: 90 * time.Second,
			wantN: 900*MB + tail80, wantUntil: 690 * time.Second},
		{name: "80 Mbit/s 1 min floor 120 s", tm: cbrMap(mbps80), readAhead: time.Minute, floor: 120 * time.Second,
			wantN: 1200*MB + tail80, wantUntil: 720 * time.Second},
		{name: "80 Mbit/s default 5 min", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			wantN: 3*GB + tail80, wantUntil: 900 * time.Second},
		{name: "80 Mbit/s 30 min maximum", tm: cbrMap(mbps80), readAhead: 30 * time.Minute, floor: 90 * time.Second,
			wantN: 18*GB + tail80, wantUntil: 2400 * time.Second},
		{name: "off", tm: cbrMap(mbps80), readAhead: 0, floor: 90 * time.Second},

		// Cache share: limit / (4 x direct-play reserves).
		{name: "1 session 12 GB cache fits 5 min exactly", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			cache: 12 * GB, holders: 1, wantN: 3 * GB, wantUntil: 900 * time.Second},
		{name: "1 session 10 GB cache", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			cache: 10 * GB, holders: 1, wantN: 2500 * MB, wantUntil: 850 * time.Second, wantShort: 500 * MB},
		{name: "3 sessions 10 GB cache", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			cache: 10 * GB, holders: 3, wantN: 833_333_333, wantUntil: secs(683.3333333), wantShort: 3*GB - 833_333_333},
		{name: "tiny 100 MB cache", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			cache: 100 * MB, holders: 1, wantN: 25 * MB, wantUntil: secs(602.5), wantShort: 3*GB - 25*MB},
		{name: "share covers target and tail", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			cache: 4 * (3*GB + tail80), holders: 1, wantN: 3*GB + tail80, wantUntil: 900 * time.Second},
		{name: "share one byte short of the tail keeps the lead", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			cache: 4*(3*GB+tail80) - 4, holders: 1, wantN: 3*GB + tail80 - 1, wantUntil: 900 * time.Second},
		{name: "zero headroom skips", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			noCache: true, cache: 0, holders: 1, wantShort: 3 * GB},

		// The owner's fixed debrid read-ahead stays an explicit ceiling.
		{name: "fixed debrid below 256 MiB", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			chunks: 4, chunk: 8 << 20, wantN: 32 << 20, wantUntil: secs(603.3554432)},
		{name: "fixed debrid above 256 MiB", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			chunks: 64, chunk: 8 << 20, wantN: 512 << 20, wantUntil: secs(653.6870912)},
		{name: "fixed debrid default chunk size", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			chunks: 2, wantN: 16 << 20, wantUntil: secs(601.6777216)},
		{name: "fixed debrid above the target", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			chunks: 1000, chunk: 8 << 20, wantN: 3*GB + tail80, wantUntil: 900 * time.Second},
		{name: "fixed debrid and cache share", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			chunks: 64, chunk: 8 << 20, cache: 1200 * MB, holders: 1, wantN: 300 * MB, wantUntil: 630 * time.Second, wantShort: (512 << 20) - 300*MB},
		{name: "capped after a run that was not kept", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			capped: true, wantN: 256 << 20, wantUntil: secs(626.8435456)},
		{name: "capped keeps a fixed debrid limit above the cap", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			capped: true, chunks: 64, chunk: 8 << 20, wantN: 512 << 20, wantUntil: secs(653.6870912)},
		{name: "debrid read-ahead disabled", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second, chunks: -1},

		// End of file: the target and its tail clip at the duration.
		{name: "target past the end", tm: cbrMap(mbps80), pos: 7100 * time.Second, readAhead: 5 * time.Minute, floor: 90 * time.Second,
			wantN: 1 * GB, wantUntil: 2 * time.Hour},
		{name: "tail past the end", tm: cbrMap(mbps80), pos: 6898 * time.Second, readAhead: 5 * time.Minute, floor: 90 * time.Second,
			wantN: 302 * 10 * MB, wantUntil: 7198 * time.Second},

		// The media ends before the time map does: the remaining bytes are
		// planned, not the offset of the clamped end.
		{name: "media shorter than the map", tm: cbrMap(mbps80), duration: 7000 * time.Second, pos: 6900 * time.Second, readAhead: 5 * time.Minute, floor: 90 * time.Second,
			wantN: 3 * GB, wantUntil: 7000 * time.Second},
		{name: "media shorter than the map under a cache share", tm: cbrMap(mbps80), duration: 7000 * time.Second, pos: 6900 * time.Second, readAhead: 5 * time.Minute, floor: 90 * time.Second,
			cache: 4 * GB, holders: 1, wantN: 1 * GB, wantUntil: secs(6933.3333333), wantShort: 2 * GB},
		{name: "media longer than the map", tm: cbrMap(mbps80), duration: 7300 * time.Second, pos: 7100 * time.Second, readAhead: 5 * time.Minute, floor: 90 * time.Second,
			wantN: 1 * GB, wantUntil: 7300 * time.Second},
		{name: "cache share cuts a run before the end", tm: cbrMap(mbps80), pos: 7100 * time.Second, readAhead: 5 * time.Minute, floor: 90 * time.Second,
			cache: 2 * GB, holders: 1, wantN: 500 * MB, wantUntil: 7150 * time.Second, wantShort: 500 * MB},

		// Raw positions and settings: a negative playhead plans from the
		// start; a huge read-ahead or floor does not wrap.
		{name: "negative position", tm: cbrMap(mbps80), pos: -5 * time.Second, readAhead: 5 * time.Minute, floor: 90 * time.Second,
			wantN: 3*GB + tail80, wantUntil: 300 * time.Second},
		{name: "largest read-ahead", tm: cbrMap(mbps80), readAhead: math.MaxInt64, floor: 90 * time.Second,
			wantN: 66 * GB, wantUntil: 2 * time.Hour},
		{name: "largest floor", tm: cbrMap(mbps80), readAhead: time.Minute, floor: math.MaxInt64,
			wantN: 66 * GB, wantUntil: 2 * time.Hour},
		{name: "largest read-ahead under a huge fixed limit", tm: cbrMap(mbps80), readAhead: math.MaxInt64, floor: 90 * time.Second,
			chunks: math.MaxInt, chunk: math.MaxInt64, wantN: 66 * GB, wantUntil: 2 * time.Hour},

		// Variable bitrate follows the index points, not the average.
		{name: "VBR high-bitrate scene", tm: vbrMap(), pos: 600 * time.Second, readAhead: time.Minute, floor: 90 * time.Second,
			wantN: 3600*MB + 160*MB, wantUntil: 690 * time.Second},
		{name: "VBR scene boundary", tm: vbrMap(), pos: 650 * time.Second, readAhead: time.Minute, floor: 90 * time.Second,
			wantN: 2200*MB + 20*MB, wantUntil: 740 * time.Second},
		{name: "VBR under cache share", tm: vbrMap(), pos: 600 * time.Second, readAhead: time.Minute, floor: 90 * time.Second,
			cache: 4 * GB, holders: 1, wantN: 1 * GB, wantUntil: 625 * time.Second, wantShort: 2600 * MB},

		// Warm start: slack before the playhead is paid from the limit but
		// is not lead; slack that would use the whole limit is dropped.
		{name: "warm slack unbounded", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second, inexact: true,
			wantN: 4<<20 + 3*GB + tail80, wantUntil: 900 * time.Second},
		{name: "warm slack within fixed limit", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second, inexact: true,
			chunks: 4, chunk: 8 << 20, wantN: 32 << 20, wantUntil: secs(602.9360128)},
		{name: "warm slack equal to limit snaps to playhead", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second, inexact: true,
			chunks: 1, chunk: 4 << 20, wantN: 4 << 20, wantUntil: secs(600.4194304)},
		{name: "keyframe slack larger than cache share", inexact: true, readAhead: 5 * time.Minute, floor: 90 * time.Second,
			tm:    TimeMap{Size: mbps80 * 7200, Duration: 2 * time.Hour, Points: []IndexPoint{{Offset: 595 * mbps80, Time: 595 * time.Second}}},
			cache: 120 * MB, holders: 1, wantN: 30 * MB, wantUntil: 603 * time.Second, wantShort: 3*GB - 30*MB},

		// A delivery-reporting source keeps its adaptive budget: the target
		// does not raise a run above 18 s of media or 8 MiB cold.
		{name: "adaptive cold", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			budget: adaptiveBudget(mbps80, 0), wantN: 8 << 20, wantUntil: secs(600.8388608)},
		{name: "adaptive measured fast 5 min", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			budget: adaptiveBudget(mbps80, 1e9), wantN: 180 * MB, wantUntil: 618 * time.Second},
		{name: "adaptive measured fast 30 min", tm: cbrMap(mbps80), readAhead: 30 * time.Minute, floor: 90 * time.Second,
			budget: adaptiveBudget(mbps80, 1e9), wantN: 180 * MB, wantUntil: 618 * time.Second},
		{name: "adaptive measured slow", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			budget: adaptiveBudget(mbps80, 2_000_000), wantN: 25_200_000, wantUntil: secs(602.52)},
		{name: "adaptive under cache share", tm: cbrMap(mbps80), readAhead: 5 * time.Minute, floor: 90 * time.Second,
			budget: adaptiveBudget(mbps80, 1e9), cache: 400 * MB, holders: 1, wantN: 100 * MB, wantUntil: 610 * time.Second, wantShort: 80 * MB},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pos := tc.pos
			if pos == 0 {
				pos = 600 * time.Second
			}
			cache := tc.cache
			if cache == 0 && !tc.noCache {
				cache = -1
			}
			duration := cmp.Or(tc.duration, tc.tm.Duration)
			p := planReserve(reserveInput{tm: tc.tm, duration: duration, position: pos, floor: tc.floor, readAhead: tc.readAhead,
				direct: true, exact: !tc.inexact, cacheLimit: cache, holders: tc.holders, chunks: tc.chunks, chunkBytes: tc.chunk, budget: tc.budget, capped: tc.capped})
			if p.n != tc.wantN || !nearDuration(p.until, tc.wantUntil) || p.short != tc.wantShort {
				t.Fatalf("plan = %d bytes until %v short %d, want %d bytes until %v short %d", p.n, p.until, p.short, tc.wantN, tc.wantUntil, tc.wantShort)
			}
			if p.n > 0 {
				if end := tc.tm.TimeAt(p.lo + p.n); p.lo+p.n < tc.tm.Size && p.until > end {
					t.Fatalf("until %v is past the planned bytes (%v)", p.until, end)
				}
				if p.until > addDuration(max(0, pos), max(tc.floor, tc.readAhead)) {
					t.Fatalf("until %v is past the target", p.until)
				}
			}
		})
	}
}

// What a run reaches never falls as its bytes grow, also where the media
// ends before its time map and only the end of the file reaches the end.
func TestPlanReserveReachGrowsWithItsBytes(t *testing.T) {
	const GB = 1_000_000_000
	for _, duration := range []time.Duration{7000 * time.Second, 7200 * time.Second} {
		in := reserveInput{tm: cbrMap(mbps80), duration: duration, position: 6900 * time.Second, floor: 90 * time.Second,
			readAhead: 5 * time.Minute, direct: true, exact: true, holders: 1}
		var last time.Duration
		for cache := int64(4 * 10_000_000); cache <= 4*4*GB; cache += 4 * 25_000_000 {
			in.cacheLimit = cache
			p := planReserve(in)
			if p.until < last {
				t.Fatalf("duration %v: %d bytes reach %v, fewer reached %v", duration, p.n, p.until, last)
			}
			if p.lo+p.n < in.tm.Size && p.until >= duration {
				t.Fatalf("duration %v: %d bytes short of the end of file advertise the end", duration, p.n)
			}
			if wanted := in.tm.Size - in.tm.OffsetAt(in.position); p.wanted != wanted && duration < in.tm.Duration {
				t.Fatalf("wanted %d, want the rest of the file %d", p.wanted, wanted)
			}
			last = p.until
		}
	}
}

// A valid time map answers what confirmed bytes reach, also near the end:
// with 100 s and 1 GB left and the first 100 MB covering 50 s, those bytes
// reach 50 s, not a tenth of the remaining time.
func TestReserveReachFollowsAValidTimeMap(t *testing.T) {
	tm := TimeMap{Size: 1_900_000_000, Duration: 1000 * time.Second, Points: []IndexPoint{
		{Offset: 900_000_000, Time: 900 * time.Second},
		{Offset: 1_000_000_000, Time: 950 * time.Second},
	}}
	in := reserveInput{tm: tm, duration: tm.Duration, position: 900 * time.Second, readAhead: 5 * time.Minute, floor: 90 * time.Second, direct: true, exact: true, holders: 1}
	if got := in.reach(tm.Duration, 900_000_000, 100_000_000); got != 950*time.Second {
		t.Fatalf("100 MB reach %v, want 950s", got)
	}
	var last time.Duration
	for cache := int64(4 * 10_000_000); cache <= 4*1_000_000_000; cache += 4 * 10_000_000 {
		in.cacheLimit = cache
		p := planReserve(in)
		if p.lo+p.n < tm.Size && p.until != tm.TimeAt(p.lo+p.n) {
			t.Fatalf("%d bytes reach %v, the map says %v", p.n, p.until, tm.TimeAt(p.lo+p.n))
		}
		if p.until < last {
			t.Fatalf("%d bytes reach %v, fewer reached %v", p.n, p.until, last)
		}
		last = p.until
	}
}

// legacyReservePlan is the previous sizing of every reserve before
// direct play followed the read-ahead, copied unchanged from maintainReserve.
func legacyReservePlan(tm TimeMap, duration, position, floor, readAhead time.Duration, chunks int, chunkBytes int64, exact bool, budget func(int64) int64) (int64, int64, time.Duration) {
	maxBytes := int64(256 << 20)
	if chunks > 0 {
		chunk := chunkBytes
		if chunk <= 0 {
			chunk = 8 << 20
		}
		if chunk < maxBytes {
			maxBytes = min(maxBytes, chunk*min(int64(chunks), maxBytes/chunk))
		}
	}
	reserve := min(floor, readAhead)
	if budget != nil {
		maxBytes = budget(maxBytes)
	}
	lo := tm.WarmOffsetAt(position)
	if exact {
		lo = tm.OffsetAt(position)
	}
	if current := tm.OffsetAt(position); current-lo >= maxBytes {
		lo = current
	}
	wantedUntil := min(duration, position+reserve)
	hi := tm.OffsetAt(min(duration, wantedUntil+4*time.Second))
	n := min(max(0, hi-lo), maxBytes)
	until := min(wantedUntil, tm.TimeAt(lo+n))
	return lo, n, until
}

// Encoder sessions keep their own buffer: outside direct play the reserve
// is exactly the previous one, and the cache share does not apply to it.
func TestPlanReserveOutsideDirectPlayIsUnchanged(t *testing.T) {
	maps := map[string]TimeMap{"20": cbrMap(mbps20), "80": cbrMap(mbps80), "vbr": vbrMap(), "short": {Size: 100_000_000, Duration: 100 * time.Second}}
	debrid := []struct {
		chunks int
		chunk  int64
	}{{0, 0}, {1, 1 << 20}, {4, 8 << 20}, {64, 8 << 20}, {1, 300 << 20}, {2, 0}}
	budgets := map[string]func(int64) int64{"none": nil, "cold": adaptiveBudget(mbps80, 0), "fast": adaptiveBudget(mbps80, 1e9)}
	for mapName, tm := range maps {
		for _, pos := range []time.Duration{-3 * time.Second, 0, 10 * time.Second, 600 * time.Second, 7100 * time.Second} {
			for _, ra := range []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute} {
				for _, floor := range []time.Duration{90 * time.Second, 2 * time.Minute} {
					for _, d := range debrid {
						for budgetName, budget := range budgets {
							for _, exact := range []bool{false, true} {
								for _, cache := range []int64{-1, 0, 100_000_000} {
									for _, duration := range []time.Duration{tm.Duration, tm.Duration - 50*time.Second, tm.Duration + 50*time.Second} {
										lo, n, until := legacyReservePlan(tm, duration, pos, floor, ra, d.chunks, d.chunk, exact, budget)
										p := planReserve(reserveInput{tm: tm, duration: duration, position: pos, floor: floor, readAhead: ra,
											exact: exact, cacheLimit: cache, holders: 1, chunks: d.chunks, chunkBytes: d.chunk, budget: budget})
										if p.lo != lo || p.n != n || (n > 0 && p.until != until) || p.short != 0 {
											t.Fatalf("%s pos=%v duration=%v ra=%v floor=%v debrid=%v budget=%s exact=%v cache=%d: plan lo=%d n=%d until=%v short=%d, previous lo=%d n=%d until=%v",
												mapName, pos, duration, ra, floor, d, budgetName, exact, cache, p.lo, p.n, p.until, p.short, lo, n, until)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	// The 80 Mbit/s case from the report: 256 MiB, about 27 s.
	p := planReserve(reserveInput{tm: cbrMap(mbps80), duration: 2 * time.Hour, position: 600 * time.Second, floor: 90 * time.Second, readAhead: 5 * time.Minute, exact: true, cacheLimit: -1})
	if p.n != 256<<20 || !nearDuration(p.until, secs(626.8435456)) {
		t.Fatalf("encoder-session reserve = %d bytes until %v", p.n, p.until)
	}
}

func TestReserveCacheBytesSharesTheLimit(t *testing.T) {
	for _, tc := range []struct {
		limit   int64
		holders int
		want    int64
	}{
		{-1, 1, -1}, {-1, 5, -1}, {0, 1, 0}, {0, 3, 0},
		{12_000_000_000, 1, 3_000_000_000}, {10_000_000_000, 3, 833_333_333},
		{10_000_000_000, 0, 2_500_000_000}, {3, 1, 0},
	} {
		if got := reserveCacheBytes(tc.limit, tc.holders); got != tc.want {
			t.Fatalf("reserveCacheBytes(%d, %d) = %d, want %d", tc.limit, tc.holders, got, tc.want)
		}
	}
}
