package releasereports

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func newTestStore(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	return New(store.OpenTest(t), func() time.Time { return now }), &now
}

func report(user int64, release, reason string) Report {
	return Report{UserID: user, Username: "viewer", ReleaseID: release, ReleaseName: "Release." + release, Title: "The Signal", RatingKey: 603, Reason: reason}
}

func TestSubmitDedupesPerViewerAndRelease(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	if _, err := s.Submit(ctx, report(1, "a", ReasonFake)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Submit(ctx, report(1, "a", ReasonBroken)); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("second open report err = %v, want ErrDuplicate", err)
	}
	// Another viewer may report the same release.
	if _, err := s.Submit(ctx, report(2, "a", ReasonOutOfSync)); err != nil {
		t.Fatal(err)
	}
	// Once the owner dismisses it, the viewer can report it again.
	if n, err := s.Resolve(ctx, "a", StatusDismissed); err != nil || n != 2 {
		t.Fatalf("dismissed %d, %v; want 2", n, err)
	}
	if _, err := s.Submit(ctx, report(1, "a", ReasonBroken)); err != nil {
		t.Fatalf("report after dismiss: %v", err)
	}
}

func TestSubmitRejectsInvalidAndTrimsNote(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	if _, err := s.Submit(ctx, report(1, "a", "boring")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown reason err = %v", err)
	}
	if _, err := s.Submit(ctx, report(1, "", ReasonFake)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no release err = %v", err)
	}
	r := report(1, "a", ReasonOther)
	r.Note = strings.Repeat("é", MaxNote+40)
	got, err := s.Submit(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(got.Note)); n != MaxNote {
		t.Fatalf("note kept %d characters, want %d", n, MaxNote)
	}
}

func TestSubmitRateLimitsPerViewer(t *testing.T) {
	ctx := context.Background()
	s, now := newTestStore(t)
	for i := range DailyLimit {
		if _, err := s.Submit(ctx, report(1, string(rune('a'+i)), ReasonFake)); err != nil {
			t.Fatalf("report %d: %v", i, err)
		}
	}
	if _, err := s.Submit(ctx, report(1, "zz", ReasonFake)); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("report past the limit err = %v, want ErrRateLimited", err)
	}
	// The limit is per viewer.
	if _, err := s.Submit(ctx, report(2, "zz", ReasonFake)); err != nil {
		t.Fatalf("other viewer: %v", err)
	}
	// A day later the viewer can report again.
	*now = now.Add(25 * time.Hour)
	if _, err := s.Submit(ctx, report(1, "zz", ReasonFake)); err != nil {
		t.Fatalf("next day: %v", err)
	}
}

func TestOwnerListGroupsByReleaseAndViewerSeesOwn(t *testing.T) {
	ctx := context.Background()
	s, now := newTestStore(t)
	for _, r := range []Report{report(1, "a", ReasonFake), report(2, "a", ReasonWrongAudio), report(2, "b", ReasonBroken)} {
		*now = now.Add(time.Minute)
		if _, err := s.Submit(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	groups, err := s.OpenGroups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].ReleaseID != "b" || groups[1].ReleaseID != "a" || groups[1].Count != 2 || len(groups[1].Reports) != 2 {
		t.Fatalf("groups = %+v", groups)
	}
	if n, err := s.OpenCount(ctx); err != nil || n != 2 {
		t.Fatalf("open count %d, %v; want 2", n, err)
	}
	mine, err := s.OpenForViewer(ctx, 1)
	if err != nil || len(mine) != 1 || mine[0].ReleaseID != "a" || mine[0].UserID != 1 {
		t.Fatalf("viewer 1 sees %+v, %v", mine, err)
	}
	if _, err := s.Resolve(ctx, "a", StatusBlocked); err != nil {
		t.Fatal(err)
	}
	groups, _ = s.OpenGroups(ctx)
	if len(groups) != 1 || groups[0].ReleaseID != "b" {
		t.Fatalf("after block, groups = %+v", groups)
	}
	if _, err := s.Resolve(ctx, "b", "open"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("resolve to open err = %v", err)
	}
}
