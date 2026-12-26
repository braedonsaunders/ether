package livetv

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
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

// testServiceOn is another server, or the same one after a restart.
func testServiceOn(t *testing.T, s *Service, now func() time.Time) *Service {
	t.Helper()
	other, err := New(Options{DB: s.o.DB, Now: now, Logger: s.o.Logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	return other
}

// An episode's acts are learned from its airing alone: what the picture and sound show,
// and its chapters. Its next airing has them, weeks later, after a restart or on another
// server, and nothing moves in a guide that somebody can see.
func TestAnAiringTeachesTheNext(t *testing.T) {
	now := time.Date(2026, 11, 5, 18, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	s := testService(t, Options{Now: clock})
	c := testChannel()
	p, _ := EraBreakPattern("1980s")
	c.Look = &ChannelLook{BreakPattern: &p, ReelID: "ads"}
	c.Items = []Item{{Key: core.EpisodeKey(1, 1, 1), ShowKey: core.ShowKey(1), DurationMS: 1320000, Title: "Episode"}}
	if _, err := s.SaveChannel(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.sessions["viewer"] = &session{ctx: t.Context(), cancel: func() {}, info: SessionInfo{ID: "viewer", Channel: Channel{ID: c.ID}}}
	s.mu.Unlock()
	s.o.BreakPoints = &markers.BreakStore{DB: s.o.DB}
	seen := make(chan breakObservation, 1)
	airs := func(estimated bool, acts ...time.Duration) {
		t.Helper()
		info := core.MediaInfo{Duration: 22 * time.Minute, Estimated: estimated}
		for _, at := range acts {
			info.Chapters = append(info.Chapters, core.Chapter{Title: "Act 2", Start: at})
		}
		airing := &breakTapDecoder{Decoder: endedDecoder{}, tap: markers.NewBreakTap(info.Duration), output: seen,
			input: markers.BreakInput{Key: c.Items[0].Key, ReleaseKey: "release", ReleaseID: "release", Revision: "revision", Info: info}}
		if err := airing.Close(); err != nil {
			t.Fatal(err)
		}
		s.storeBreakObservation(<-seen)
	}
	read := func(s *Service) Channel {
		t.Helper()
		got, err := s.Channel(t.Context(), c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	plan := func(c Channel) string {
		var b strings.Builder
		for _, p := range Schedule(c, now, now.Add(frontend.MaxLiveGuideSpan)) {
			fmt.Fprintln(&b, p.ID, p.Start, p.End, p.Item.Key, p.Item.BreakPointsMS)
		}
		return b.String()
	}
	before := plan(read(s))
	airs(false, 7*time.Minute)
	learned := read(s)
	if points := learned.Items[0].BreakPoints; len(points) != 1 || points[0].AtMS != 420000 || points[0].Source != "chapters" {
		t.Fatalf("learned %+v", points)
	}
	if plan(learned) != before {
		t.Fatal("the guide of this week moved")
	}
	s.mu.Lock()
	watching := s.sessions["viewer"] != nil
	delete(s.sessions, "viewer")
	s.mu.Unlock()
	if !watching {
		t.Fatal("whoever watched was thrown off the channel")
	}
	airs(true, 7*time.Minute, 14*time.Minute)
	if len(read(s).Items[0].BreakPoints) != 1 {
		t.Fatal("an episode of estimated length changed what was known")
	}

	other := testServiceOn(t, s, clock)
	now = now.Add(21 * 24 * time.Hour)
	next := Schedule(read(other), now, now.Add(time.Hour))
	if len(next) == 0 || len(next[len(next)-1].Item.BreakPointsMS) != 1 {
		t.Fatalf("three weeks later: %+v", next)
	}
	// It has breaks now and airs again soon: more of them must wait.
	before = plan(read(s))
	airs(false, 14*time.Minute)
	if plan(read(s)) != before {
		t.Fatal("known breaks changed under a visible guide")
	}
	// The titles are read from the library again when a channel is saved.
	saved := read(other)
	if err := other.expand(t.Context(), &saved); err != nil || len(saved.Items[0].BreakPoints) != 1 {
		t.Fatalf("lost with a save: %+v, %v", saved.Items[0], err)
	}
}
