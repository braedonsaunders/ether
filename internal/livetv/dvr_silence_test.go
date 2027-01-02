package livetv

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

// A provider's silence of 7 s leaves no hole in a recording: the file plays through and is as
// long as the recorder says.
func TestARecordingPlaysThroughASilence(t *testing.T) {
	mockDVRFreeSpace(t)
	up := silentProvider(t, func(second int) bool { return second >= 18 && second < 25 }, "-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-b:v", "800k")
	owner := &core.User{ID: 1, IsOwner: true}
	s := testDVRViewerService(t, Options{HTTPClient: up.Client(), Transcoder: oneEncoder(t), InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
	c, err := s.SaveChannel(t.Context(), Channel{Name: "One", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/one.ts"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rec := &dvrRecorder{d: s.recorder, job: dvr.Job{ID: "job-under-test", UserID: owner.ID, Programme: dvr.Programme{ID: "c-1", ChannelID: c.ID, Start: now, End: now.Add(38 * time.Second), Title: "News"}}}
	s.recorder.mu.Lock()
	s.recorder.active[rec.job.ID] = rec
	s.recorder.mu.Unlock()
	if err := s.recorder.store.InsertJob(t.Context(), &rec.job); err != nil {
		t.Fatal(err)
	}
	defer claimDVRFixture(t, rec)()
	rec.run(t.Context())
	recs, err := s.recorder.store.Recordings(t.Context(), owner.ID)
	if err != nil || len(recs) != 1 {
		t.Fatalf("recordings = %+v, %v", recs, err)
	}
	said := time.Duration(recs[0].DurationMS) * time.Millisecond
	// As a player reads it: where a new producer of ours began its clock anew, that goes on.
	out, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-i", recs[0].Path, "-map", "0:v:0", "-map", "0:a:0", "-c", "copy", "-f", "framecrc", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	for i, stream := range []string{"picture", "sound"} {
		var num, den float64
		var times []float64
		for _, line := range strings.Split(string(out), "\n") {
			if _, err := fmt.Sscanf(line, "#tb "+strconv.Itoa(i)+": %f/%f", &num, &den); err == nil {
				continue
			}
			if fields := strings.Split(line, ","); len(fields) > 4 && strings.TrimSpace(fields[0]) == strconv.Itoa(i) {
				at, err := strconv.ParseFloat(strings.TrimSpace(fields[1]), 64)
				if err != nil {
					t.Fatal(err)
				}
				times = append(times, at*num/den)
			}
		}
		longest := 0.0
		for n := 1; n < len(times); n++ {
			longest = max(longest, times[n]-times[n-1])
			if times[n] < times[n-1] {
				t.Errorf("%s goes back from %.2f to %.2f", stream, times[n-1], times[n])
			}
		}
		if len(times) == 0 {
			t.Fatalf("no %s", stream)
		}
		plays := time.Duration((times[len(times)-1] - times[0]) * float64(time.Second))
		t.Logf("%s: %d packets, %.1f s, the longest step %.2f s, the recorder says %.1f s, %d gaps, %s", stream, len(times), plays.Seconds(), longest, said.Seconds(), recs[0].Gaps, recs[0].Status)
		if longest > 1 || plays < 20*time.Second || (plays-said).Abs() > time.Second {
			t.Errorf("%s: %.1f s with a step of %.2f s, the recorder says %.1f s", stream, plays.Seconds(), longest, said.Seconds())
		}
	}
}
