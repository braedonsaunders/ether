package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

func TestDVRLegacyRecordingSeeksOverPlacedReader(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	run := func(binary string, args ...string) []byte {
		t.Helper()
		cmd := mediaproc.CommandContext(t.Context(), 30*time.Second, binary, append([]string{"-v", "error"}, args...)...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %v: %v", filepath.Base(binary), args, err)
		}
		return out
	}
	a := setupTestAppOwner(t)
	root := a.liveTVDVRSettings().Dir
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.servePlacedRecording(w, r, strings.TrimPrefix(r.URL.Path, "/"))
	}))
	defer worker.Close()
	for _, row := range []struct {
		name    string
		offsets []int
		gaps    int
	}{
		{"back", []int{100, 5}, 1},
		{"ahead", []int{5, 200}, 1},
		{"two-joins", []int{100, 5, 200}, 2},
		{"old-converted", []int{8, 0}, 1},
		{"unbroken", []int{20, 22}, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			colours := []string{"red", "green", "blue"}
			var pieces [][]byte
			for i, offset := range row.offsets {
				part := filepath.Join(t.TempDir(), "piece.ts")
				run(ffmpeg, "-f", "lavfi", "-i", "color=c="+colours[i]+":size=64x64:rate=12",
					"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "2",
					"-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-g", "12", "-bf", "2",
					"-c:a", "aac", "-muxpreload", "0", "-muxdelay", "0", "-mpegts_copyts", "1",
					"-output_ts_offset", strconv.Itoa(offset), "-f", "mpegts", part)
				piece, err := os.ReadFile(part)
				if err != nil {
					t.Fatal(err)
				}
				pieces = append(pieces, piece)
			}
			original := bytes.Join(pieces, nil)
			file := filepath.Join(root, row.name+".ts")
			if err := os.WriteFile(file, original, 0o600); err != nil {
				t.Fatal(err)
			}
			want := 2 * len(pieces)
			rec := dvr.Recording{ID: row.name, UserID: 1, JobID: row.name, Path: file, Status: dvr.JobCompleted,
				SizeBytes: int64(len(original)), DurationMS: int64(want) * 1000, Gaps: row.gaps}
			if err := a.liveDVRLibrary.store.SaveRecording(t.Context(), &rec); err != nil {
				t.Fatal(err)
			}
			address := worker.URL + "/" + row.name
			head, err := worker.Client().Head(address + "?clock=auto")
			if err != nil {
				t.Fatal(err)
			}
			head.Body.Close()
			if head.StatusCode != http.StatusOK || head.ContentLength != int64(len(original)) {
				t.Fatalf("original file length changed: %s, %d bytes", head.Status, head.ContentLength)
			}
			clock := head.Header.Get(recordingClockHeader)
			if (clock != "") != (row.gaps > 0) {
				t.Fatalf("clock version %q, expected a repair for %d gaps", clock, row.gaps)
			}
			originalAddress := address
			address += "?clock=" + url.QueryEscape(clock)
			raw := run(ffprobe, "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", address)
			if got, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64); err != nil || math.Abs(got-float64(want)) > .25 {
				t.Fatalf("worker duration %q, want %d s", raw, want)
			}
			for i := range pieces {
				frame := run(ffmpeg, "-ss", fmt.Sprintf("%.1f", float64(2*i)+.5), "-i", address, "-map", "0:v:0",
					"-frames:v", "1", "-vf", "scale=1:1", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
				if len(frame) != 3 || frame[i] < 90 || frame[i] <= frame[(i+1)%3] || frame[i] <= frame[(i+2)%3] {
					t.Errorf("seek into piece %d got RGB %v, want %s", i, frame, colours[i])
				}
			}
			join := len(pieces[0])
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", join-99, join+112))
			part, err := worker.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			covered, err := io.ReadAll(part.Body)
			part.Body.Close()
			if part.StatusCode != http.StatusPartialContent || err != nil || len(covered) != 212 {
				t.Fatalf("range across the join: status %s, %d bytes, %v", part.Status, len(covered), err)
			}
			response, err := worker.Client().Get(address)
			if err != nil {
				t.Fatal(err)
			}
			repaired, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || len(repaired) != len(original) || !bytes.Equal(repaired[join-99:join+113], covered) ||
				!bytes.Equal(repaired[:join], original[:join]) {
				t.Fatalf("inconsistent byte ranges, repaired size %d, error %v", len(repaired), err)
			}
			if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, original) {
				t.Fatalf("original changed: %v", err)
			}
			saved, err := a.liveDVRLibrary.store.Recording(t.Context(), rec.ID)
			if err != nil || (saved.ClockRepair != nil) != (row.gaps > 0) {
				t.Fatalf("repair cache for %d gaps: %+v, error %v", row.gaps, saved.ClockRepair, err)
			}
			if row.name != "back" {
				return
			}
			endpoint, err := url.Parse(originalAddress)
			if err != nil {
				t.Fatal(err)
			}
			remote, err := openPlacedRecordingBytes(t.Context(), core.PlayableSource{
				Size: rec.SizeBytes, MIME: "video/mp2t", DurationSec: float64(want),
			}, endpoint, worker.Client(), true)
			if err != nil {
				t.Fatal(err)
			}
			remoteView := make([]byte, len(covered))
			_, err = remote.ReadAt(remoteView, int64(join-99))
			remote.Close()
			if err != nil || !bytes.Equal(remoteView, covered) {
				t.Fatalf("placement client did not keep its worker's byte view: %v", err)
			}
			local, info, err := openDVRPlaybackFile(root, file)
			if err != nil {
				t.Fatal(err)
			}
			plain := &testRecordingByteSource{File: local, size: info.Size()}
			source := core.PlayableSource{URL: rec.ID + recordingClockProbe, Path: rec.Path}
			rewritten := a.liveDVRLibrary.wrapLocalRecording(t.Context(), source, plain, info)
			play := core.PlaySession{Source: wrapKindMediaSource(&frontend.KindMedia{
				ReaderAt: rewritten, Closer: rewritten, Size: info.Size(), Name: "recording.ts",
			}, "recording")}
			if play.SourceResumePosition(time.Minute) != 0 || play.SourceResumePosition(time.Second) != time.Second {
				t.Fatal("an old resume point landed outside the repaired recording")
			}
			localView, err := io.ReadAll(io.NewSectionReader(rewritten, 0, info.Size()))
			rewritten.Close()
			if err != nil || !bytes.Equal(localView, repaired) {
				t.Fatalf("local and placed nodes served different bytes: %v", err)
			}
			// Replace the file with a continuous rendition of the same size.
			replacementPath := filepath.Join(root, "replacement.ts")
			if err := os.WriteFile(replacementPath, repaired, 0o600); err != nil {
				t.Fatal(err)
			}
			replacementTime := info.ModTime().Add(2 * time.Second)
			if err := os.Chtimes(replacementPath, replacementTime, replacementTime); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacementPath, file); err != nil {
				t.Fatal(err)
			}
			response, err = worker.Client().Get(address)
			if err != nil {
				t.Fatal(err)
			}
			replacement, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || !bytes.Equal(replacement, repaired) {
				t.Fatalf("the old clock plan was applied to a replacement file: %v", err)
			}
			head, err = worker.Client().Head(originalAddress + recordingClockProbe)
			if err != nil {
				t.Fatal(err)
			}
			head.Body.Close()
			saved, err = a.liveDVRLibrary.store.Recording(t.Context(), rec.ID)
			if err != nil || saved.ClockRepair == nil || len(saved.ClockRepair.Spans) != 0 ||
				saved.ClockRepair.MTime == info.ModTime().UnixNano() || head.Header.Get(recordingClockHeader) != "" {
				t.Fatalf("even replacement clock was not checked: %+v, error %v", saved.ClockRepair, err)
			}
		})
	}
}

type testRecordingByteSource struct {
	*os.File
	size int64
}

func (f *testRecordingByteSource) Size() int64  { return f.size }
func (f *testRecordingByteSource) MIME() string { return "video/mp2t" }

func TestDVRLegacyRecordingSlowClockKeepsFirstRangesOriginal(t *testing.T) {
	a := setupTestAppOwner(t)
	root := a.liveTVDVRSettings().Dir
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("original media|"), 200)
	file := filepath.Join(root, "slow-clock.ts")
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	rec := dvr.Recording{ID: "slow-clock", UserID: 1, JobID: "slow-clock", Path: file,
		Status: dvr.JobCompleted, SizeBytes: info.Size(), DurationMS: 4000, Gaps: 1}
	library := a.liveDVRLibrary
	if err := library.store.SaveRecording(t.Context(), &rec); err != nil {
		t.Fatal(err)
	}
	clock := &dvr.RecordingClock{Size: info.Size(), MTime: info.ModTime().UnixNano(),
		ScanVersion: recordingClockScanVersion, Spans: []dvr.RecordingSpan{{Offset: 188, Delta: 90000}}}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	result := library.clocks.DoChan(rec.ID+"/"+recordingClockVersion(info), func() (any, error) {
		<-release
		return clock, library.store.SaveRecordingClock(t.Context(), rec, *clock)
	})
	head := httptest.NewRequest(http.MethodHead, "/recording/slow-clock"+recordingClockProbe, nil)
	w := httptest.NewRecorder()
	now := time.Now()
	a.servePlacedRecording(w, head, rec.ID)
	if elapsed := time.Since(now); elapsed > 1600*time.Millisecond || w.Header().Get(recordingClockHeader) != "" {
		t.Fatalf("slow first play: waited %s, clock %q", elapsed, w.Header().Get(recordingClockHeader))
	}
	unblock()
	if saved := <-result; saved.Err != nil {
		t.Fatal(saved.Err)
	}
	w = httptest.NewRecorder()
	a.servePlacedRecording(w, head, rec.ID)
	if w.Header().Get(recordingClockHeader) != recordingClockVersion(info) {
		t.Fatal("the completed scan was not available for the next play")
	}
	r := httptest.NewRequest(http.MethodGet, "/recording/slow-clock", nil)
	r.Header.Set("Range", "bytes=188-400")
	w = httptest.NewRecorder()
	a.servePlacedRecording(w, r, rec.ID)
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), body[188:401]) {
		t.Fatal("a later range from the first play no longer read original bytes")
	}
}

func TestDVRLegacyRecordingCachesUnclearClockByVersion(t *testing.T) {
	a := setupTestAppOwner(t)
	root := a.liveTVDVRSettings().Dir
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	l := a.liveDVRLibrary
	ctx := t.Context()
	save := func(id string) (dvr.Recording, os.FileInfo) {
		t.Helper()
		path := filepath.Join(root, id+".ts")
		if err := os.WriteFile(path, []byte("truncated recording"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		rec := dvr.Recording{ID: id, JobID: id, Path: path, UserID: 1, Status: dvr.JobPartial,
			Gaps: 1, SizeBytes: info.Size(), DurationMS: 4000}
		if err := l.store.SaveRecording(ctx, &rec); err != nil {
			t.Fatal(err)
		}
		return rec, info
	}
	rec, info := save("unclear")
	old := dvr.RecordingClock{Size: info.Size(), MTime: info.ModTime().UnixNano(), ScanVersion: recordingClockScanVersion - 1}
	if err := l.store.SaveRecordingClock(ctx, rec, old); err != nil {
		t.Fatal(err)
	}
	rec, err := l.store.Recording(ctx, rec.ID)
	if err != nil || knownRecordingClock(rec, info) != nil {
		t.Fatalf("old unchecked clock accepted: %+v, %v", rec.ClockRepair, err)
	}
	clock := l.playbackClock(ctx, rec, info)
	if clock == nil || !clock.Unclear || len(clock.Spans) != 0 {
		t.Fatalf("unclear clock: %+v", clock)
	}
	rec, err = l.store.Recording(ctx, rec.ID)
	if err != nil || knownRecordingClock(rec, info) == nil || !rec.ClockRepair.Unclear {
		t.Fatalf("unclear result was not stored: %+v, %v", rec.ClockRepair, err)
	}
	rec, info = save("unreadable")
	if err := os.Remove(rec.Path); err != nil {
		t.Fatal(err)
	}
	if clock := l.playbackClock(ctx, rec, info); clock != nil {
		t.Fatalf("file read failure produced a clock result: %+v", clock)
	}
	rec, err = l.store.Recording(ctx, rec.ID)
	if err != nil || rec.ClockRepair != nil {
		t.Fatalf("file read failure changed the recording's clock: %+v, %v", rec.ClockRepair, err)
	}
	rec, info = save("shutdown")
	if work := a.background.Stop(); work != nil {
		<-work
	}
	if clock := l.playbackClock(ctx, rec, info); clock != nil {
		t.Fatalf("shutdown cached a clock result: %+v", clock)
	}
	rec, err = l.store.Recording(ctx, rec.ID)
	if err != nil || rec.ClockRepair != nil {
		t.Fatalf("shutdown changed the recording's clock: %+v, %v", rec.ClockRepair, err)
	}
}

type timedDVRClockDisk time.Duration

func (d timedDVRClockDisk) ReadAt(p []byte, _ int64) (int, error) {
	time.Sleep(time.Duration(d))
	return len(p), nil
}

func TestDVRLegacyRecordingPacesOnlyWhenNobodyWaits(t *testing.T) {
	for _, row := range []struct {
		name                         string
		readTime, secondAt, scanTime time.Duration
		firstRepaired                bool
	}{
		{name: "first play gets the repair", readTime: 12 * time.Millisecond, scanTime: 300 * time.Millisecond, firstRepaired: true},
		{name: "timed out play leaves a paced scan", readTime: 60 * time.Millisecond, scanTime: 1780 * time.Millisecond},
		{name: "overlapping caller keeps priority", readTime: 60 * time.Millisecond, secondAt: 900 * time.Millisecond, scanTime: 1500 * time.Millisecond},
		{name: "later caller wakes a paced scan", readTime: 60 * time.Millisecond, secondAt: 1030 * time.Millisecond, scanTime: 1510 * time.Millisecond},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &dvrLibrary{}
				const key = "recording"
				started := time.Now()
				finished := make(chan time.Duration, 1)
				var saved atomic.Pointer[dvr.RecordingClock]
				plan := &dvr.RecordingClock{Spans: []dvr.RecordingSpan{{Offset: 188, Delta: 90000}}}
				scan := func() (any, error) {
					r := &recordingClockReader{ctx: t.Context(), file: timedDVRClockDisk(row.readTime), waits: &l.clockWaits, key: key}
					var buf [1]byte
					for range 25 {
						if _, err := r.ReadAt(buf[:], 0); err != nil {
							return nil, err
						}
					}
					saved.Store(plan)
					finished <- time.Since(started)
					return plan, nil
				}
				play := func() *dvr.RecordingClock {
					if hit := saved.Load(); hit != nil {
						return hit
					}
					wait, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					return l.awaitRecordingClock(wait, key, scan)
				}
				second := make(chan *dvr.RecordingClock, 1)
				if row.secondAt != 0 {
					go func() {
						time.Sleep(row.secondAt)
						second <- play()
					}()
				}
				first := play()
				if (first == plan) != row.firstRepaired || !row.firstRepaired && time.Since(started) != time.Second {
					t.Fatalf("first play returned %+v after %s", first, time.Since(started))
				}
				if elapsed := <-finished; elapsed != row.scanTime {
					t.Fatalf("25 reads took %s, want %s", elapsed, row.scanTime)
				}
				later := play()
				if row.secondAt != 0 {
					later = <-second
				}
				if later != plan {
					t.Fatalf("second play did not get the repair: %+v", later)
				}
			})
		})
	}
}
