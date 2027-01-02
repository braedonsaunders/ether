package livetv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/store"
)

const dvrClockPieceDuration = 2 * time.Second

func TestDVRRecordingClockKeepsSeeksAcrossBreaks(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	mockDVRFreeSpace(t)
	for _, row := range []struct {
		name      string
		clocks    []float64
		breaks    []int
		restart   int
		converted bool
		audioOnly []int
		newPIDs   bool
	}{
		{name: "clock back", clocks: []float64{100, 5, 7}, breaks: []int{1}},
		{name: "clock far ahead", clocks: []float64{5, 200}, breaks: []int{1}},
		{name: "two breaks", clocks: []float64{100, 5, 200}, breaks: []int{1, 2}},
		{name: "restart after a break", clocks: []float64{100, 5, 45}, breaks: []int{1}, restart: 2},
		{name: "33-bit wrap", clocks: []float64{float64(1<<33)/90000 - 2.5, 5}, breaks: []int{1}},
		{name: "converted clock back", clocks: []float64{8, 0}, breaks: []int{1}, converted: true},
		{name: "sound before pictures after break", clocks: []float64{100, 5, 7}, breaks: []int{1}, audioOnly: []int{1}},
		{name: "sound before pictures after restart", clocks: []float64{100, 5, 7}, breaks: []int{1}, audioOnly: []int{1}, restart: 2},
		{name: "radio clock back", clocks: []float64{100, 5}, breaks: []int{1}, audioOnly: []int{0, 1}},
		{name: "backup changes PIDs", clocks: []float64{100, 5}, breaks: []int{1}, newPIDs: true},
		{name: "continuous", clocks: []float64{20, 22}},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			colors := []string{"red", "green", "blue"}
			var pieces [][]byte
			for i, offset := range row.clocks {
				path := filepath.Join(dir, fmt.Sprintf("piece-%d.ts", i))
				args := []string{"-f", "lavfi", "-i", "color=c=" + colors[i] + ":s=64x64:r=12",
					"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "2", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast",
					"-g", "12", "-bf", "2", "-c:a", "aac", "-muxpreload", "0", "-muxdelay", "0", "-mpegts_copyts", "1",
					"-output_ts_offset", strconv.FormatFloat(offset, 'f', 6, 64), "-f", "mpegts"}
				radio := len(row.audioOnly) == len(row.clocks)
				if radio {
					args = append(args, "-vn")
				}
				if row.newPIDs && i > 0 {
					args = append(args, "-mpegts_start_pid", "512", "-mpegts_pmt_start_pid", "4352")
				}
				runDVRClockTool(t, ffmpeg, append(args, path)...)
				piece, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !radio && slices.Contains(row.audioOnly, i) {
					// Leave the program map and audio packets from a video
					// stream whose first piece had no readable video PES.
					var damaged []byte
					for off := 0; off+tsPacket <= len(piece); off += tsPacket {
						p := piece[off : off+tsPacket]
						if uint16(p[1]&0x1f)<<8|uint16(p[2]) != 0x100 {
							damaged = append(damaged, p...)
						}
					}
					piece = damaged
				}
				pieces = append(pieces, piece)
			}
			rec := recordDVRClockFixture(t, dir, pieces, row.breaks, row.restart, row.converted)
			data, err := os.ReadFile(rec.Path)
			if err != nil {
				t.Fatal(err)
			}
			original := bytes.Join(pieces, nil)
			if len(data) != len(original) || rec.SizeBytes != int64(len(data)) {
				t.Fatalf("recorded %d bytes (checkpoint %d), want %d", len(data), rec.SizeBytes, len(original))
			}
			if rec.MediaPrefix == nil || rec.MediaPrefix.Size > len(data) {
				t.Fatalf("invalid prefix: %+v", rec.MediaPrefix)
			}
			prefix := sha256.Sum256(data[:rec.MediaPrefix.Size])
			if got := hex.EncodeToString(prefix[:]); got != rec.MediaPrefix.Hash {
				t.Fatalf("prefix digest %q, want %q", got, rec.MediaPrefix.Hash)
			}
			if len(row.breaks) == 0 && !bytes.Equal(data, original) {
				t.Fatal("an unbroken recording changed")
			}
			wanted := float64(len(pieces)) * dvrClockPieceDuration.Seconds()
			duration := strings.TrimSpace(string(runDVRClockTool(t, ffprobe, "-show_entries", "format=duration",
				"-of", "default=noprint_wrappers=1:nokey=1", rec.Path)))
			if got, err := strconv.ParseFloat(duration, 64); err != nil || math.Abs(got-wanted) > .2 {
				t.Errorf("ffprobe duration %q, want %.1f s of pictures", duration, wanted)
			}
			for i := range pieces {
				at := strconv.FormatFloat(float64(i)*2+.5, 'f', 1, 64)
				if row.newPIDs || len(row.audioOnly) > 0 {
					sound := runDVRClockTool(t, ffmpeg, "-ss", at, "-i", rec.Path, "-map", "0:a:0", "-t", "0.05", "-f", "s16le", "pipe:1")
					if len(bytes.Trim(sound, "\x00")) == 0 {
						t.Errorf("seek to %s s got no sound", at)
					}
				}
				if slices.Contains(row.audioOnly, i) {
					continue
				}
				frame := runDVRClockTool(t, ffmpeg, "-ss", at, "-i", rec.Path, "-map", "0:v:0", "-frames:v", "1",
					"-vf", "scale=1:1", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
				if len(frame) != 3 || frame[i] < 90 || frame[i] <= frame[(i+1)%3] || frame[i] <= frame[(i+2)%3] {
					t.Errorf("seek to %s s got RGB %v, want %s picture", at, frame, colors[i])
				}
			}
			if row.newPIDs {
				out := runDVRClockTool(t, ffprobe, "-show_entries", "stream=codec_type", "-of", "json", rec.Path)
				var info struct {
					Streams []struct {
						Kind string `json:"codec_type"`
					}
				}
				if err := json.Unmarshal(out, &info); err != nil {
					t.Fatal(err)
				}
				counts := map[string]int{}
				for _, stream := range info.Streams {
					counts[stream.Kind]++
				}
				if counts["video"] != 1 || counts["audio"] != 1 {
					t.Errorf("streams after changing source PIDs: %v, want one picture and one sound stream", counts)
				}
			}
			if row.name == "clock back" {
				after := filepath.Join(dir, "after-join.ts")
				if err := os.WriteFile(after, data[len(pieces[0]):len(pieces[0])+len(pieces[1])], 0o600); err != nil {
					t.Fatal(err)
				}
				want := dvrClockAudioLead(t, ffprobe, filepath.Join(dir, "piece-1.ts"))
				if got := dvrClockAudioLead(t, ffprobe, after); math.Abs(got-want) > 1.0/90000 {
					t.Errorf("audio lead after the join is %.6f s, source lead is %.6f s", got, want)
				}
			}
		})
	}
}

func dvrClockAudioLead(t *testing.T, ffprobe, path string) float64 {
	t.Helper()
	out := runDVRClockTool(t, ffprobe, "-show_entries", "stream=codec_type,start_time", "-of", "json", path)
	var info struct {
		Streams []struct {
			Kind  string `json:"codec_type"`
			Start string `json:"start_time"`
		}
	}
	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatal(err)
	}
	starts := map[string]float64{}
	for _, stream := range info.Streams {
		at, err := strconv.ParseFloat(stream.Start, 64)
		if err != nil {
			t.Fatalf("missing %s clock: %v", stream.Kind, err)
		}
		starts[stream.Kind] = at
	}
	if len(starts) != 2 {
		t.Fatalf("expected picture and sound clocks, got %v", starts)
	}
	return starts["audio"] - starts["video"]
}

func runDVRClockTool(t *testing.T, binary string, args ...string) []byte {
	t.Helper()
	cmd := mediaproc.CommandContext(t.Context(), time.Minute, binary, append([]string{"-v", "error"}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %v: %v", filepath.Base(binary), args, err)
	}
	return out
}

func recordDVRClockFixture(t *testing.T, dir string, pieces [][]byte, breaks []int, restart int, converted bool) dvr.Recording {
	t.Helper()
	return recordDVRClockWithDB(t, store.OpenTest(t), dir, pieces, breaks, restart, converted)
}

func recordDVRClockWithDB(t *testing.T, db *sql.DB, dir string, pieces [][]byte, breaks []int, restart int, converted bool) dvr.Recording {
	t.Helper()
	ctx := t.Context()
	now, advance := dvrTestClock()
	start := now()
	owner := &core.User{ID: 1, IsOwner: true}
	// The fixture starts each recorder itself, including after restarting
	// the service. Keep the background planner from claiming the same job.
	options := Options{DB: db, Now: now, WorkAllowed: func() bool { return false },
		DVR:       func() DVRSettings { return DVRSettings{Dir: dir} },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil }}
	s := testService(t, options)
	channel := Channel{ID: "clock", Name: "Clock", Number: "1", Kind: "iptv", Enabled: true, Transcode: converted, StreamURL: "http://example.invalid/clock"}
	channel, err := s.SaveChannel(ctx, channel)
	if err != nil {
		t.Fatal(err)
	}
	job := dvr.Job{ID: "dvr-clock", UserID: owner.ID, Programme: dvr.Programme{ID: "clock", ChannelID: channel.ID,
		Start: start, End: start.Add(time.Duration(len(pieces)) * dvrClockPieceDuration), Title: "Clock"}}
	s.recorder.mu.Lock()
	s.recorder.active[job.ID] = &dvrRecorder{}
	s.recorder.mu.Unlock()
	if err := s.recorder.store.InsertJob(ctx, &job); err != nil {
		t.Fatal(err)
	}
	attempt := func(s *Service, from, to int, stopping bool) {
		t.Helper()
		s.recorder.tune = func(ctx context.Context, u *core.User, _ string, caps core.ClientCaps, _ string) (SessionInfo, error) {
			id := fmt.Sprintf("recording-%d", from)
			ss := &session{info: SessionInfo{ID: id, UserID: owner.ID, Channel: channel, StartedAt: now()}, user: *u,
				caps: caps, ready: true, ctx: ctx, last: now()}
			if converted {
				ss.broadcast = dvrClockConvertedOutput(s, ctx, channel, start, pieces, breaks)
			} else {
				tl := newOwnedTimeline("dvr clock test", s.logger(), now, 0, nil)
				tl.target = dvrClockPieceDuration
				tl.lastPDT = start.Add(time.Duration(from) * dvrClockPieceDuration)
				for i := from; i < to; i++ {
					tl.publishLocked(&ownedSegment{data: pieces[i], dur: dvrClockPieceDuration, ext: "ts", disc: slices.Contains(breaks, i)},
						start.Add(time.Duration(i+1)*dvrClockPieceDuration))
				}
				ss.owned = &ownedLease{tl: tl, release: func() {}}
			}
			s.mu.Lock()
			s.sessions[id] = ss
			s.mu.Unlock()
			return ss.info, nil
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		r := &dvrRecorder{d: s.recorder, job: job, waitFor: func(ctx context.Context, delay time.Duration) {
			if stopping {
				advance(ctx, time.Duration(to-from)*dvrClockPieceDuration)
				cancel()
				return
			}
			advance(ctx, delay)
		}}
		defer claimDVRFixture(t, r)()
		r.run(runCtx)
	}
	if restart > 0 {
		attempt(s, 0, restart, true)
		before, err := s.recorder.store.RecordingForJob(ctx, job.ID)
		if err != nil || before.Status != dvr.JobRecording || before.DurationMS != (time.Duration(restart)*dvrClockPieceDuration).Milliseconds() {
			t.Fatalf("before restart: %+v, %v", before, err)
		}
		s.Close()
		s = testService(t, options)
	}
	attempt(s, restart, len(pieces), false)
	rec, err := s.recorder.store.RecordingForJob(ctx, job.ID)
	if err != nil || (rec.Status != dvr.JobCompleted && rec.Status != dvr.JobPartial) {
		got, _ := s.recorder.store.Job(ctx, job.ID)
		t.Fatalf("recording: status %s, bytes %d, err %v (job %s: %s)", rec.Status, rec.SizeBytes, err, got.Status, got.Reason)
	}
	return rec
}

type dvrClockConvertedIndex struct {
	stagedIndex
	pieces [][]byte
}

func (i *dvrClockConvertedIndex) ServeTS(w http.ResponseWriter, _ *http.Request, seq int64) {
	_, _ = w.Write(i.pieces[seq])
}

// Feed the converted broadcast route through two encoder generations. The
// generation boundary reaches the recorder as EXT-X-DISCONTINUITY.
func dvrClockConvertedOutput(s *Service, ctx context.Context, channel Channel, start time.Time, pieces [][]byte, breaks []int) *broadcastLease {
	index := &dvrClockConvertedIndex{pieces: pieces}
	tag := s.programmePolicy(ctx, Programme{ChannelID: channel.ID, Item: Item{Title: "Clock"}})
	var generation uint64
	for n := range pieces {
		at := start.Add(time.Duration(n) * dvrClockPieceDuration)
		if n == 0 || slices.Contains(breaks, n) {
			generation = index.run(tag, int64(n), at, 1, 720)
		} else {
			index.publish(tag, generation, int64(n), at, 1)
		}
	}
	r := &broadcastRendition{id: "main", height: 720, viewers: 1, encoder: &costEncoder{index: index}}
	b := &broadcast{segment: dvrClockPieceDuration, viewers: 1, renditions: map[string]*broadcastRendition{r.id: r}}
	return &broadcastLease{broadcast: b, attached: r, rendition: r.id, height: r.height}
}
