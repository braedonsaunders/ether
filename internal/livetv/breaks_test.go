package livetv

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/markers"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestObservedBreaksReachTheChannel(t *testing.T) {
	s := testService(t, Options{Now: func() time.Time { return time.Unix(0, 0) }})
	c := testChannel()
	p, _ := EraBreakPattern("1980s")
	c.Look = &ChannelLook{BreakPattern: &p, ReelID: "ads"}
	c.Items = []Item{{Key: core.EpisodeKey(1, 1, 1), ShowKey: core.ShowKey(1), DurationMS: 1320000, Title: "Episode"}}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Channel(t.Context(), c.ID); err != nil {
		t.Fatal(err)
	}
	// W22 publishes guide snapshots in the background; warm that snapshot
	// before asserting what the request reads.
	if err := s.refreshVirtualGuide(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Guide(t.Context(), nil, time.Unix(0, 0), time.Unix(1800, 0)); err != nil {
		t.Fatal(err)
	}
	// Publishing occurs only from the background planner; request reads contain
	// the points without any callback, probe or detector work.
	s.publishBreaks(c.Items[0].Key, []markers.BreakPoint{{AtMS: 420000, Source: "detected", Confidence: .96}, {AtMS: 900000, Source: "chapters", Confidence: .99}}, 1320000, "release", "revision")
	if err := s.refreshVirtualGuide(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := s.Channel(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Items[0].BreakPoints) != 2 || got.Items[0].BreakReleaseID != "release" {
		t.Fatalf("missing saved planning snapshot: %+v", got.Items[0])
	}
}

func TestBreakPublishNestedSources(t *testing.T) {
	s := testService(t, Options{})
	raw := `{"id":"nested","kind":"virtual","look":{"breakPattern":{"inside":true,"podsPerHalfHour":2}},"blocks":[{"sources":[{"items":[{"key":123,"durationMs":1320000}]}]}],"futureField":"preserve"}`
	if _, err := s.o.DB.Exec(`INSERT INTO livetv_channels VALUES(?,?)`, "nested", raw); err != nil {
		t.Fatal(err)
	}
	s.publishBreaks(123, []markers.BreakPoint{{AtMS: 420000, Source: "detected", Confidence: .96}}, 1320000, "release", "revision")
	var saved string
	if err := s.o.DB.QueryRow(`SELECT data FROM livetv_channels WHERE id=?`, "nested").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(saved), &doc); err != nil {
		t.Fatal(err)
	}
	item := doc["blocks"].([]any)[0].(map[string]any)["sources"].([]any)[0].(map[string]any)["items"].([]any)[0].(map[string]any)
	if len(item["breakPoints"].([]any)) != 1 || doc["futureField"] != "preserve" {
		t.Fatal(saved)
	}
}

func TestNaturalBreakOverrideInheritance(t *testing.T) {
	var document any
	raw := `{"blocks":[{"breaks":{"breakPattern":{"inside":true,"podsPerHalfHour":2}},"sources":[{"items":[{"key":1,"durationMs":1320000}]}]},{"breaks":{},"items":[{"key":2,"durationMs":1320000}]},{"breaks":{"breakPlacement":"even","breakPattern":{"inside":true,"podsPerHalfHour":2}},"items":[{"key":3,"durationMs":1320000}]}]}`
	if err := json.Unmarshal([]byte(raw), &document); err != nil {
		t.Fatal(err)
	}
	var ids []float64
	walkNaturalBreakItems(document, nil, func(item map[string]any, _ *ChannelLook) { ids = append(ids, item["key"].(float64)) })
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatal(ids)
	}
}

func TestBreakSnapshotsApplyOnlyToLaterAirings(t *testing.T) {
	start := time.Date(2026, 11, 5, 18, 0, 0, 0, time.UTC)
	item := Item{Key: core.EpisodeKey(1, 1, 1), DurationMS: 1320000, BreakPointsMS: []int64{420000}, BreakPoints: []BreakPoint{{AtMS: 420000, Source: "detected", Confidence: .91}}, BreakReleaseID: "release", BreakRevision: "revision", BreakAvailableAfterMS: start.Add(10 * time.Minute).UnixMilli()}
	current := availableBreakItem(item, start)
	if len(current.BreakPointsMS) != 0 || current.BreakReleaseID != "" {
		t.Fatal("new evidence changed current airing", current)
	}
	later := availableBreakItem(item, start.Add(30*time.Minute))
	if len(later.BreakPointsMS) != 1 || later.BreakRevision != "revision" {
		t.Fatal("later airing lost cached evidence", later)
	}
	if len(item.BreakPointsMS) != 1 {
		t.Fatal("schedule mutated stored item")
	}
}

type endedDecoder struct{ transcode.Decoder }

func (endedDecoder) Close() error { return nil }

// An episode's acts are learned from its airing alone: what the picture and sound show,
// and its chapters. The next airing has them.
func TestAnAiringTeachesTheNext(t *testing.T) {
	now := time.Date(2026, 11, 5, 18, 0, 0, 0, time.UTC)
	s := testService(t, Options{Now: func() time.Time { return now }})
	c := testChannel()
	p, _ := EraBreakPattern("1980s")
	c.Look = &ChannelLook{BreakPattern: &p, ReelID: "ads"}
	c.Items = []Item{{Key: core.EpisodeKey(1, 1, 1), ShowKey: core.ShowKey(1), DurationMS: 1320000, Title: "Episode"}}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	// Set after the start, so that the loop doesn't take the observation first.
	s.o.BreakPoints = &markers.BreakStore{DB: s.o.DB}
	info := core.MediaInfo{Duration: 22 * time.Minute, Chapters: []core.Chapter{{Title: "Act 1"}, {Title: "Act 2", Start: 7 * time.Minute}}}
	airing := &breakTapDecoder{Decoder: endedDecoder{}, tap: markers.NewBreakTap(info.Duration), output: s.breakObserved,
		input: markers.BreakInput{Key: c.Items[0].Key, ReleaseKey: "release", ReleaseID: "release", Revision: "revision", Info: info}}
	if err := airing.Close(); err != nil {
		t.Fatal(err)
	}
	s.storeBreakObservation(<-s.breakObserved)
	s.publishObservedBreaks()
	got, err := s.Channel(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if points := got.Items[0].BreakPoints; len(points) != 1 || points[0].AtMS != 420000 || points[0].Source != "chapters" {
		t.Fatalf("learned %+v", points)
	}
}
