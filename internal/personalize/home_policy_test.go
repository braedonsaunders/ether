package personalize

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPolicyHomeCandidatesFilterBeforeLimitsAndIsolateCache(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	viewer := &core.User{ID: 1}
	sciFiFan(h, 1)
	h.rebuild(*viewer)
	hc := hubContext(testNow, core.DeviceTV)
	original, err := h.e.HomeCandidatesFor(ctx, viewer, hc, 2)
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := h.e.HomeCandidatesWithPolicy(ctx, viewer, hc, 2, func(context.Context, *core.User, *core.Title) bool { return true })
	if err != nil || !reflect.DeepEqual(original, allowed) {
		t.Fatalf("allow-all differs: %v", err)
	}
	var blocked core.RatingKey
	for _, row := range original {
		if len(row.Items) > 0 {
			blocked = row.Items[0].Key
			break
		}
	}
	if blocked == 0 {
		t.Fatal("fixture has no candidate")
	}
	filtered, err := h.e.HomeCandidatesWithPolicy(ctx, viewer, hc, 2, func(_ context.Context, _ *core.User, title *core.Title) bool { return title.Key != blocked })
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range filtered {
		for _, title := range row.Items {
			if title.Key == blocked {
				t.Fatal("restricted item leaked")
			}
		}
	}
	restored, err := h.e.HomeCandidatesWithPolicy(ctx, viewer, hc, 2, func(context.Context, *core.User, *core.Title) bool { return true })
	if err != nil || !reflect.DeepEqual(original, restored) {
		t.Fatal("restricted policy polluted allow-all cache")
	}
	if _, err := h.e.HomeCandidatesWithPolicy(ctx, viewer, hc, 2, nil); err == nil {
		t.Fatal("nil policy accepted")
	}
}

func TestPolicyHiddenCandidatesBackfillBeforeRowCap(t *testing.T) {
	cat := newFakeCatalog(testNow)
	keys := []core.RatingKey{movieKey(0, 1), movieKey(0, 2), movieKey(0, 3), movieKey(0, 4), movieKey(0, 5)}
	row := testRow(KindTop10, "top", items(cat, keys...))
	row.keepOrder = true
	a := &assembly{model: emptyModel(row), user: core.User{ID: 1}, hc: hubContext(testNow, core.DeviceTV), limit: 3, hidden: map[core.RatingKey]bool{keys[0]: true}}
	got := a.contextItems(row)
	if len(got) != 4 || got[0].t.Key != keys[1] || got[1].t.Key != keys[2] || got[2].t.Key != keys[3] {
		t.Fatalf("filtered ranking: %+v", got)
	}
	a.section = core.TypeMovie
	got = a.contextItems(row)
	if len(got) != 4 || got[0].t.Key != keys[1] || got[2].t.Key != keys[3] {
		t.Fatalf("section backfill: %+v", got)
	}
	for _, key := range keys {
		a.hidden[key] = true
	}
	if got := a.contextItems(row); len(got) != 0 {
		t.Fatalf("exhausted pool returned candidates: %+v", got)
	}
}

func TestSectionCandidatesPolicyMatchesAndIsolatesViewer(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	viewer := &core.User{ID: 1}
	sciFiFan(h, 1)
	h.rebuild(*viewer)
	hc := hubContext(testNow, core.DeviceTV)
	original, err := h.e.SectionCandidatesFor(ctx, viewer, core.TypeMovie, hc, 12)
	if err != nil {
		t.Fatal(err)
	}
	allow := func(context.Context, *core.User, *core.Title) bool { return true }
	same, err := h.e.SectionCandidatesWithPolicy(ctx, viewer, core.TypeMovie, hc, 12, allow)
	if err != nil || !reflect.DeepEqual(original, same) {
		t.Fatalf("section allow-all differs: %v", err)
	}
	var denied core.RatingKey
	for _, row := range original {
		if len(row.Items) > 0 {
			denied = row.Items[0].Key
			break
		}
	}
	if denied == 0 {
		t.Fatal("section has no candidates")
	}
	restricted, err := h.e.SectionCandidatesWithPolicy(ctx, viewer, core.TypeMovie, hc, 12, func(_ context.Context, _ *core.User, t *core.Title) bool { return t.Key != denied })
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range restricted {
		for _, title := range row.Items {
			if title.Key == denied {
				t.Fatal("section policy leaked")
			}
		}
	}
	restored, err := h.e.SectionCandidatesFor(ctx, viewer, core.TypeMovie, hc, 12)
	if err != nil || !reflect.DeepEqual(original, restored) {
		t.Fatal("section policy changed unrestricted results")
	}
}

func TestPolicyHomeChecksLiveContinue(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	viewer := &core.User{ID: 1}
	sciFiFan(h, 1)
	h.start(1, movieKey(0, 10), 0.5, testNow)
	h.rebuild(*viewer)
	target := movieKey(0, 10)
	called := false
	_, err := h.e.HomeCandidatesWithPolicy(ctx, viewer, hubContext(testNow, core.DeviceTV), 6, func(_ context.Context, _ *core.User, title *core.Title) bool {
		if title.Key == target {
			called = true
			return false
		}
		return true
	})
	if err != nil || !called {
		t.Fatalf("live continue candidate not checked: %v", err)
	}
	h.e.presentationMu.Lock()
	defer h.e.presentationMu.Unlock()
	for _, p := range h.e.presentations {
		for _, row := range p.rows {
			for _, key := range row.keys {
				if key == target {
					t.Fatal("denied continue candidate entered presentation")
				}
			}
		}
	}
}

func TestRestrictedSectionHomeLeadUsesVisibleHome(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	viewer := &core.User{ID: 1}
	sciFiFan(h, 1)
	h.rebuild(*viewer)
	hc := hubContext(testNow, core.DeviceTV)
	if _, err := h.e.HomeCandidatesFor(ctx, viewer, hc, 12); err != nil {
		t.Fatal(err)
	}
	legacy := h.e.homeLeadFor(ctx, viewer, hc, 12, false, nil)
	var blocked core.RatingKey
	for key := range legacy.keys {
		blocked = key
		break
	}
	if blocked == 0 {
		t.Fatal("fixture has no Home lead")
	}
	allow := func(_ context.Context, _ *core.User, title *core.Title) bool { return tasteKey(title.Key) != blocked }
	if _, err := h.e.HomeCandidatesWithPolicy(ctx, viewer, hc, 12, allow); err != nil {
		t.Fatal(err)
	}
	filtered := h.e.homeLeadFor(ctx, viewer, hc, 12, false, allow)
	if filtered.sig == 0 || len(filtered.keys) == 0 {
		t.Fatal("restricted Home recorded no lead")
	}
	if filtered.keys[blocked] {
		t.Fatal("restricted Home lead retained a denied title")
	}
	again := h.e.homeLeadFor(ctx, viewer, hc, 12, false, nil)
	if !reflect.DeepEqual(legacy, again) {
		t.Fatal("restricted lead changed unrestricted Home")
	}
}

func TestSectionHomeLeadMissBuildsHomeInBackground(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	viewer := &core.User{ID: 1}
	sciFiFan(h, 1)
	h.rebuild(*viewer)
	hc := hubContext(testNow, core.DeviceTV)
	drain := func() {
		t.Helper()
		if idle := h.e.BackgroundIdle(); idle != nil {
			<-idle
		}
	}
	// No Home was served: the page dedupes nothing and does not wait.
	cold := h.e.homeLeadFor(ctx, viewer, hc, 12, false, nil)
	if cold == nil || cold.sig != 0 || len(cold.keys) != 0 || cold.holds("home.anything", movieKey(0, 1)) {
		t.Fatalf("missing Home lead = %+v, want an empty lead", cold)
	}
	drain()
	warm := h.e.homeLeadFor(ctx, viewer, hc, 12, false, nil)
	if warm.sig == 0 || len(warm.keys) == 0 {
		t.Fatal("background Home build recorded no lead")
	}
	var blocked core.RatingKey
	for key := range warm.keys {
		blocked = key
		break
	}
	// Another device and day part of the same viewer reuses the latest lead.
	elsewhere := hubContext(testNow.Add(9*time.Hour), core.DeviceMobile)
	if other := h.e.homeLeadFor(ctx, viewer, elsewhere, 12, false, nil); !reflect.DeepEqual(other, warm) {
		t.Fatal("another context of the same viewer lost the Home lead")
	}
	// The policy pass is part of the key: a restricted page never reads the
	// unrestricted lead, and its own background Home omits denied titles.
	allow := func(_ context.Context, _ *core.User, title *core.Title) bool { return tasteKey(title.Key) != blocked }
	if restricted := h.e.homeLeadFor(ctx, viewer, hc, 12, false, allow); restricted.sig != 0 || len(restricted.keys) != 0 {
		t.Fatal("restricted page read the unrestricted Home lead")
	}
	drain()
	restricted := h.e.homeLeadFor(ctx, viewer, hc, 12, false, allow)
	if restricted.sig == 0 || restricted.keys[blocked] {
		t.Fatalf("restricted background Home lead = %+v", restricted)
	}
}

func TestHomeLeadStoreEvictsOldest(t *testing.T) {
	var s leadStore
	at := testNow
	key := func(user int64) leadKey { return leadKey{leadGroup: leadGroup{user: user}, device: core.DeviceTV} }
	for user := int64(1); user <= leadMaxEntries+1; user++ {
		s.put(key(user), &homeLead{sig: uint64(user)}, at)
	}
	if s.order.Len() != leadMaxEntries {
		t.Fatalf("stored %d leads, want %d", s.order.Len(), leadMaxEntries)
	}
	if lead, refresh := s.get(key(1), at); lead != nil || !refresh {
		t.Fatal("the oldest lead was kept instead of the newest")
	}
	if lead, refresh := s.get(key(leadMaxEntries+1), at); lead == nil || refresh {
		t.Fatal("a full store refused the newest lead")
	}
	stale := at.Add(leadTTL)
	if lead, refresh := s.get(leadKey{leadGroup: leadGroup{user: 2}, device: core.DeviceMobile}, stale); lead == nil || lead.sig != 2 || !refresh {
		t.Fatal("an old lead of the same viewer must still dedupe and rebuild")
	}
}
