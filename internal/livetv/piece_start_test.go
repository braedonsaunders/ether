package livetv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Where a copy meets a gap that Apple's player can't take, the encoder goes on with the
// first picture that was not handed out: nothing is missing and nothing comes twice,
// however far the copy has read and however young the channel is.
func TestTheEncoderBeginsWithThePieceTheCopyCouldNotList(t *testing.T) {
	const second = 25 // pictures
	for _, tc := range []struct {
		name  string
		keys  []int // seconds
		until int   // how much the provider has sent
		taken time.Duration
		begin int // the full picture the encoder begins with; -1 none is found
		gap   time.Duration
	}{
		{"the gap has only begun", []int{0, 2, 4, 6}, 9, 6 * time.Second, 6, 3 * time.Second},
		{"the long piece has been read", []int{0, 2, 4, 10, 12}, 13, 4 * time.Second, 4, 6 * time.Second},
		{"the gap lies ahead", []int{0, 2, 4, 6, 8, 18}, 19, 4 * time.Second, 4, 10 * time.Second},
		{"every piece keeps to the target", []int{0, 2, 4, 6, 8, 10}, 11, 6 * time.Second, 6, 2 * time.Second},
		{"the count is a little off", []int{0, 2, 4, 6}, 9, 6*time.Second - 300*time.Millisecond, 6, 3 * time.Second},
		{"the count leads nowhere", []int{0, 2, 4, 14}, 15, 9 * time.Second, -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gen := &tsGen{cc: map[int]byte{}, gop: 1 << 30, dts: 900000}
			tap, feed := keyStartTap()
			entry := map[int]int64{}
			for f, k := 0, 0; f < tc.until*second; f++ {
				gen.frame = 1
				if k < len(tc.keys) && f == tc.keys[k]*second {
					gen.frame, k = 0, k+1
				}
				feed(gen.next())
			}
			n := 0
			for _, m := range tap.marks {
				if m.key {
					entry[tc.keys[n]], n = m.entry, n+1
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ss := &session{ctx: ctx}
			g := &inputGrant{ctx: ctx, cancel: func() {}, reserve: 12 * time.Second, tap: tap}
			s := &Service{ctx: ctx}
			s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
			p := &relayProducer{s: s, startedAt: time.Now(), ingest: &hlsIngest{taken: tc.taken}}
			p.sess.Store(ss)
			tap.mu.Lock()
			copied := tap.addReaderLocked(g, entry[0])
			copied.pace.anchored, copied.pace.wall = true, time.Now().Add(-time.Hour)
			copied.off = tap.written
			tap.mu.Unlock()

			next := p.nextPiece()
			if tc.begin < 0 {
				if next != nil {
					t.Fatalf("found one at %d", next.entry)
				}
				return
			}
			if next == nil || next.entry != entry[tc.begin] {
				t.Fatalf("found %+v, want the full picture of second %d", next, tc.begin)
			}
			if d := next.gap - tc.gap; d < -100*time.Millisecond || d > 100*time.Millisecond {
				t.Fatalf("the longest gap is %s, want %s", next.gap, tc.gap)
			}
			if got, want := next.tooLong(2*time.Second), tc.gap > 2500*time.Millisecond; got != want {
				t.Errorf("too long for a target of 2 s: %t", got)
			}
			join := func() int64 {
				tap.mu.Lock()
				defer tap.mu.Unlock()
				return tap.joinLocked(g, "")
			}
			usual := join()
			next.join()
			if at := join(); at != entry[tc.begin] {
				t.Errorf("the encoder begins at %d, want %d", at, entry[tc.begin])
			}
			if copied.pace.anchored {
				t.Error("the encoder goes on with what the copy may read ahead")
			}
			if at := join(); at != usual {
				t.Errorf("whoever comes after it begins at %d, want %d", at, usual)
			}
			next.join()
			next.leave()
			if at := join(); at != usual {
				t.Errorf("an encoder that did not start left its place at %d", at)
			}
		})
	}
}

// countedOrigin lists pieces of the given lengths. Those without a length are listed
// but can't be fetched, and take two seconds.
type countedOrigin struct {
	first int
	cuts  []float64
}

func (o countedOrigin) media(context.Context) ([]byte, *url.URL, error) {
	list := fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n", o.first)
	for i, d := range o.cuts {
		list += fmt.Sprintf("#EXTINF:%.3f,\n%d.ts\n", cmp.Or(d, 2), o.first+i)
	}
	return []byte(list), nil, nil
}

func (o countedOrigin) get(_ context.Context, uri string, _, _ int64) ([]byte, error) {
	n, _ := strconv.Atoi(strings.TrimSuffix(uri, ".ts"))
	if o.cuts[n-o.first] == 0 {
		return nil, errors.New("gone")
	}
	return slateTS(0), nil
}

func (countedOrigin) label() string { return "counted" }

// Every piece that is behind the reader counts, also one that was not listed, and none
// behind the one that ends the copy. After a jump in the numbers the count is no use.
func TestTheCountOfACopysPieces(t *testing.T) {
	for _, tc := range []struct {
		name      string
		looks     []countedOrigin
		taken     time.Duration
		uncounted bool
	}{
		{"all listed", []countedOrigin{{0, []float64{2, 2}}, {0, []float64{2, 2, 1.5}}}, 5500 * time.Millisecond, false},
		{"more at once than it begins with", []countedOrigin{{0, []float64{2, 2, 2, 2, 2}}}, 10 * time.Second, false},
		{"a long one with two behind it", []countedOrigin{{0, []float64{2, 2}}, {0, []float64{2, 2, 4, 2, 2}}}, 4 * time.Second, false},
		{"one can't be fetched", []countedOrigin{{0, []float64{2, 2}}, {0, []float64{2, 2, 0, 2}}, {0, []float64{2, 2, 0, 2}}, {0, []float64{2, 2, 0, 2}}}, 8 * time.Second, false},
		{"numbers are missing", []countedOrigin{{0, []float64{2, 2}}, {5, []float64{2, 2}}}, 8 * time.Second, true},
		{"it doesn't begin at the first", []countedOrigin{{3, []float64{2, 2}}}, 4 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tl := newOwnedTimeline("count", slog.New(slog.DiscardHandler), nil, 0, nil)
			tl.expectStart(1, 2*time.Second)
			in := newHLSIngest(tl, nil, slog.New(slog.DiscardHandler), 0, 2)
			in.live = true
			in.copyFits = func(parts []*ownedSegment) bool { return parts[0].dur < 3*time.Second }
			for _, look := range tc.looks {
				in.origin = look
				_, _ = in.step(t.Context())
			}
			if in.taken != tc.taken || in.uncounted != tc.uncounted {
				t.Fatalf("counted %s, no use %t; want %s, %t", in.taken, in.uncounted, tc.taken, tc.uncounted)
			}
		})
	}
}
