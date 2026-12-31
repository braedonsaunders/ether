package webfolder

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func partOf(body io.Reader, length int64) Range {
	return Range{Body: io.NopCloser(body), Length: length, Size: 1000}
}

func TestPiece(t *testing.T) {
	loaded := func(body string, length int64, err error, size ...int64) *Piece {
		p := LoadPiece(t.Context(), 100, 7, 1000, func(context.Context) (Range, error) {
			from := partOf(strings.NewReader(body), length)
			if len(size) > 0 {
				from.Size = size[0]
			}
			return from, err
		})
		p.Wait()
		return p
	}
	got := make([]byte, 10)
	for name, tc := range map[string]struct {
		piece *Piece
		off   int64
		want  string
		to    int64
	}{
		"its start":       {loaded("the end", 7, nil), 100, "the end", 107},
		"further in":      {loaded("the end", 7, nil), 104, "end", 107},
		"before it":       {loaded("the end", 7, nil), 99, "", 107},
		"after it":        {loaded("the end", 7, nil), 107, "", 107},
		"more than asked": {loaded("the end and more", 16, nil), 100, "the end", 107},
		"less than asked": {loaded("the end", 3, nil), 100, "the", 103},
		"it broke off":    {loaded("the", 7, nil), 100, "", 100},
		"of another film": {loaded("the end", 7, nil, 1001), 100, "", 100},
		"it didn't come":  {loaded("the end", 7, errors.New("no")), 100, "", 100},
		"there is none":   {nil, 100, "", 0},
	} {
		if n := tc.piece.Read(t.Context(), got, tc.off); string(got[:n]) != tc.want {
			t.Errorf("%s: %q, want %q", name, got[:n], tc.want)
		}
		if _, to := tc.piece.Span(); to != tc.to {
			t.Errorf("%s: ends at %d, want %d", name, to, tc.to)
		}
	}
	if start, err := loaded("the end", 7, nil).Start(t.Context(), 3); string(start) != "the" || err != nil {
		t.Errorf("%q, %v", start, err)
	}
	if _, err := loaded("the end", 7, nil, 1001).Start(t.Context(), 3); err != Different {
		t.Errorf("the start of another film: %v", err)
	}
	if _, err := loaded("the", 7, nil).Start(t.Context(), 5); err != NoAnswer {
		t.Errorf("a start that breaks off: %v", err)
	}
	if _, err := loaded("", 0, NotFound).Start(t.Context(), 5); err != NotFound {
		t.Errorf("a start that didn't come: %v", err)
	}
	(*Piece)(nil).Stop()
	(*Piece)(nil).StopUnread()
	(*Piece)(nil).Wait()
}

// What has come of a piece can be read before the rest does.
func TestPieceIsReadWhileItLoads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		from, to := io.Pipe()
		p := LoadPiece(t.Context(), 0, 7, 1000, func(ctx context.Context) (Range, error) {
			context.AfterFunc(ctx, func() { _ = to.CloseWithError(ctx.Err()) })
			return partOf(from, 7), nil
		})
		go func() {
			for _, part := range []string{"the", " en"} {
				time.Sleep(time.Second)
				_, _ = to.Write([]byte(part))
			}
		}()
		began, heard, got := time.Now(), 0, make([]byte, 10)
		ctx := core.WithReceived(t.Context(), func(n int) { heard += n })
		for _, want := range []string{"the", " en"} {
			at := int64(strings.Index("the end", want))
			if n := p.Read(ctx, got, at); string(got[:n]) != want {
				t.Errorf("%q, want %q", got[:n], want)
			}
		}
		if time.Since(began) != 2*time.Second || heard != 6 || p.Here(0) != 6 || !p.Loading() {
			t.Errorf("after %v heard of %d bytes, %d are here", time.Since(began), heard, p.Here(0))
		}
		ctx, giveUp := context.WithTimeout(t.Context(), time.Second)
		defer giveUp()
		if n := p.Read(ctx, got, 6); n != 0 || time.Since(began) != 3*time.Second {
			t.Errorf("%d bytes for a read that was given up, after %v", n, time.Since(began))
		}
		waits := make(chan int)
		go func() { waits <- p.Read(t.Context(), make([]byte, 1), 6) }()
		synctest.Wait()
		p.StopUnread()
		if !p.Loading() {
			t.Error("the piece was taken from a read")
		}
		p.Stop()
		if n := <-waits; n != 0 || p.Loading() || p.Here(0) != 0 {
			t.Errorf("after the end: %d bytes, %d are here", n, p.Here(0))
		}
	})
}
