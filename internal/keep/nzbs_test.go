package keep

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func nzbRow(i int, name string) core.Release {
	r := torrentRow(i, name)
	r.Protocol, r.InfoHash, r.Private = core.ProtocolUsenet, "", true
	return r
}

// What became of an NZB spends that release and no other, and the job counts
// it. One that cannot be proven, or has to wait, stays in play.
func TestNZBAttempts(t *testing.T) {
	for _, tc := range []struct {
		outcome         string
		spent, unproven bool
	}{
		{NZBRefused, true, false}, {NZBIncomplete, true, false}, {NZBWrongFile, true, false}, {NZBNotMedia, true, false}, {NZBUnclear, true, false},
		{NZBUnproven, false, true}, {attemptHeld, false, false}, {"matched", false, false},
	} {
		note := Attempt{ReleaseID: "a", Outcome: tc.outcome, Final: tc.outcome == NZBRefused}
		j := NoteAttempts(Job{}, []Attempt{note, note}, testEpoch)
		tried := 0
		if tc.spent {
			tried = 1
		}
		if len(j.Attempts) != 1 || Spent(j.Attempts, "a", "") != tc.spent || Spent(j.Attempts, "b", hash(1)) || Unproven(j.Attempts, "a") != tc.unproven || NZBsTried(j.Attempts) != tried {
			t.Errorf("%s: %+v", tc.outcome, j.Attempts)
		}
	}
	// 0.4.3-beta.1 crossed off after one answer, whatever it said.
	if old := []Attempt{{ReleaseID: "a", Outcome: NZBRefused}}; Spent(old, "a", "") || NZBsTried(old) != 0 {
		t.Error("an answer of 0.4.3-beta.1 spends the release")
	}
	// Of a torrent, whose attempt has its content, the same word is only what a
	// search saw: it spends nothing and counts for no NZB.
	marked := NoteAttempts(Job{}, []Attempt{{ReleaseID: "a", Outcome: WrongFile, Content: hash(1)}}, testEpoch).Attempts
	if len(marked) != 1 || Spent(marked, "a", hash(1)) || NZBsTried(marked) != 0 || !marked[0].seen() {
		t.Errorf("of a torrent: %+v", marked)
	}
	// The history bounds them as it does refusals.
	var j Job
	for i := range attemptNotes + 5 {
		j = NoteAttempts(j, []Attempt{{ReleaseID: fmt.Sprint(i), Outcome: NZBIncomplete}}, testEpoch)
	}
	if len(j.Attempts) != attemptNotes {
		t.Error(len(j.Attempts))
	}
}

// The picker lists NZBs with the torrents. A token names the NZB by its source
// and release ID, as it has no content hash, and never a torrent of that ID.
func TestPickAnNZB(t *testing.T) {
	manager := actor(2, "sources.manage")
	f, ctx := &pickFixture{reviewFixture: newReviewFixture(t), manager: manager}, t.Context()
	saved, other, torrent := nzbRow(1, "Film.2029.1080p.WEB.H264-A"), nzbRow(2, "Film.2029.1080p.WEB.H264-B"), torrentRow(3, "Film.2029.1080p.WEB.H264-C")
	f.review = func(context.Context) (core.KeepReview, error) {
		return core.KeepReview{Eligible: []core.Release{saved, torrent, other}}, nil
	}
	press := func() []Candidate {
		t.Helper()
		return must(f.svc.SearchCandidates(ctx, manager, f.film.TitleKey)).Eligible
	}
	want := func(when string, held ...string) {
		t.Helper()
		for i, c := range press() {
			protocol := UsenetProtocol
			if i == 1 {
				protocol = ""
			}
			if c.Held != held[i] || c.Protocol != protocol || c.Token == "" || c.Current {
				t.Errorf("%s, row %d: %+v", when, i, c)
			}
		}
	}
	want("nothing known of the vault", HeldUnknown, HeldNone, HeldUnknown)
	f.svc.SavedNZBs = func(_ context.Context, rows []core.Release) ([]bool, error) {
		out := make([]bool, len(rows))
		for i, r := range rows {
			if r.Protocol != core.ProtocolUsenet {
				t.Errorf("asked for %s", r.ID)
			}
			out[i] = r.ID == saved.ID
		}
		return out, nil
	}
	want("one stored", HeldYes, HeldNone, HeldNone)

	f.setJob(t, JobParked, JobNoRelease)
	must(f.svc.Pick(ctx, manager, f.film.TitleKey, press()[2].Token))
	pick, ok := ParsePick(f.job(t).ResumeRelease)
	if !ok || pick.Protocol != UsenetProtocol || pick.Content != "" || pick.Release != other.ID || pick.Source != other.IndexerID {
		t.Fatalf("%+v", pick)
	}
	twin := pick
	twin.Protocol, twin.Content = "", hash(2)
	if !pick.Same(pick) || pick.Same(twin) || !twin.usable() {
		t.Error("told apart wrongly")
	}
	for _, bad := range []Pick{{Protocol: UsenetProtocol, Content: hash(1)}, {Protocol: "other"}, {}} {
		bad.Version, bad.Source, bad.Release = 1, "idx", "rel"
		if bad.usable() {
			t.Errorf("%+v", bad)
		}
	}

	// The bound NZB is the current row, though neither has a content hash.
	key := "nzb:" + strings.Repeat("a", 64)
	h := must(f.s.PutHold(ctx, Hold{ReleaseID: saved.ID, ContentKey: key, VaultKey: key}))
	b := must(f.s.Bindings(ctx, f.film.ID))[0]
	b.HoldID, b.ReleaseID, b.BoundBy, b.FilePath = h.ID, saved.ID, BoundByMatch, "f.mkv"
	check(t, f.s.Bind(ctx, b))
	for i, c := range press() {
		if c.Current != (i == 0) {
			t.Errorf("row %d: current %v", i, c.Current)
		}
	}
}
