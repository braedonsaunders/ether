package markers

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestBreakSignalsAndChapters(t *testing.T) {
	s := breakSignals{black: []breakRun{{70, 71}, {130, 131}, {150, 155}}, silent: []breakRun{{69.9, 71.1}, {149, 156}}}
	got := combineBreakSignals(s, 5*time.Minute)
	if len(got) != 1 || got[0].AtMS != 70500 || got[0].Confidence != .91 {
		t.Fatalf("black+silence vs dialogue/long dark trap: %+v", got)
	}
	info := core.MediaInfo{Duration: 5 * time.Minute, Chapters: []core.Chapter{{Title: "Act 1", Start: 0}, {Title: "Act 2", Start: 70 * time.Second}, {Title: "Chapter 3", Start: 170 * time.Second}, {Title: "Credits", Start: 200 * time.Second}}}
	if got = ChapterBreaks(info); len(got) != 1 || got[0].AtMS != 70000 || got[0].Source != "chapters" {
		t.Fatal(got)
	}
}

func TestKBestBreakSpacing(t *testing.T) {
	points := []BreakPoint{{420000, "detected", .91}, {430000, "detected", .96}, {900000, "chapters", .99}, {20000, "detected", 1}, {1100000, "detected", .89}}
	got := SelectBreaks(points, 1320000, 2, 180000)
	if len(got) != 2 || got[0].AtMS != 430000 || got[1].AtMS != 900000 {
		t.Fatal(got)
	}
	if len(SelectBreaks(points, 1320000, 2, 1000000)) != 1 {
		t.Fatal("minimum spacing ignored")
	}
}

func TestBreakTapPartialReuseAndSeekSafety(t *testing.T) {
	tap := NewBreakTap(3 * time.Minute)
	light, dark := make([]byte, 64), make([]byte, 64)
	for i := range light {
		light[i] = 200
		dark[i] = 16
	}
	// Only a partial viewing is available. The second black scene has audio.
	for tick := 600; tick < 1400; tick++ {
		y := light
		pcm := []byte{0xe8, 3}
		if tick >= 700 && tick < 710 {
			y = dark
			pcm = []byte{0, 0}
		}
		if tick >= 1300 && tick < 1310 {
			y = dark
		}
		tap.Frame(time.Duration(tick)*100*time.Millisecond, 100*time.Millisecond, y, pcm, 8, 8)
	}
	points := tap.Points()
	if len(points) != 1 || points[0].AtMS != 70500 {
		t.Fatal(points)
	}
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := BreakStore{DB: db}
	in := BreakInput{ReleaseKey: "aired", Revision: "revision", Info: core.MediaInfo{Duration: 3 * time.Minute}}
	if err := a.ObservePoints(t.Context(), in, points); err != nil {
		t.Fatal(err)
	}
	if got, err := a.CachedBreakPoints(t.Context(), in); err != nil || len(got) != 1 {
		t.Fatal("partial verified facts not reused", got, err)
	}
	if _, err := db.Exec(`INSERT INTO markers_breaks_cache VALUES(?,?,?,?,?)`, in.ReleaseKey, breakVersion, 180000, "[]", 0); err != nil {
		t.Fatal(err)
	}
	if got, err := a.CachedBreakPoints(t.Context(), in); err != nil || len(got) != 1 {
		t.Fatal("full/partial fact merge lost verified act", got, err)
	}
	seek := NewBreakTap(3 * time.Minute)
	for _, at := range []time.Duration{70 * time.Second, 70100 * time.Millisecond, 75 * time.Second, 75100 * time.Millisecond} {
		seek.Frame(at, 100*time.Millisecond, dark, []byte{0, 0}, 8, 8)
	}
	if got := seek.Points(); len(got) != 0 {
		t.Fatal("seek or unfinished black run invented act", got)
	}
}

func BenchmarkBreakTap(b *testing.B) {
	tap := NewBreakTap(24 * time.Hour)
	y := make([]byte, 1280*720)
	for n := range y {
		y[n] = 120
	}
	pcm := make([]byte, 1600*2*2)
	for n := 0; n < len(pcm); n += 2 {
		pcm[n] = 0xe8
		pcm[n+1] = 3
	}
	span := time.Second / 30
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		tap.Frame(time.Duration(n)*span, span, y, pcm, 1280, 720)
	}
}
