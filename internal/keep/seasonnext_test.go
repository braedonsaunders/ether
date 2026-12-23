package keep

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// A season's facts are written short in these tests. Episodes are their keeps, 1
// and on. A list is "pack:2* web:1", best first: the release, its quality step,
// and a star for a pack, an exclamation mark for one that is on an account.
type seasonCase struct {
	facts seasonFacts
}

func (c *seasonCase) missing(from, to int, list string) *seasonCase {
	for n := from; n <= to; n++ {
		e := missingEpisode{Vacancy: Vacancy{KeepID: int64(n)}, number: n, wait: SeasonWait{Out: testEpoch.AddDate(-1, 0, 0), Kept: testEpoch.AddDate(0, 0, -30)}}
		for _, o := range strings.Fields(strings.ReplaceAll(list, "#", fmt.Sprint(n))) {
			var r seasonOffered
			name, step, _ := strings.Cut(o, ":")
			r.pack, r.onAccount = strings.Contains(step, "*"), strings.Contains(step, "!")
			fmt.Sscan(strings.Trim(step, "*!"), &r.step)
			r.pick = Pick{Content: name, Release: fmt.Sprint(name, "/", n)}
			e.offers = append(e.offers, r)
		}
		c.facts.missing = append(c.facts.missing, e)
	}
	return c
}

func (c *seasonCase) also(change func(*seasonFacts)) *seasonCase {
	change(&c.facts)
	return c
}

// each changes every missing episode.
func (c *seasonCase) each(change func(*missingEpisode)) *seasonCase {
	for i := range c.facts.missing {
		change(&c.facts.missing[i])
	}
	return c
}

func (c *seasonCase) tried(t ...seasonTried) *seasonCase {
	for _, t := range t {
		if t.At == 0 {
			t.At = ms(testEpoch)
		}
		c.facts.tried = append(c.facts.tried, t)
	}
	return c
}

func (c *seasonCase) searched(times int, ago time.Duration) *seasonCase {
	return c.each(func(e *missingEpisode) { e.wait.Searches, e.wait.Searched = times, testEpoch.Add(-ago) })
}

func newSeasonCase() *seasonCase { return &seasonCase{seasonFacts{now: testEpoch, adds: true}} }

func (m seasonMove) String() string {
	span := func(ids []int64) string {
		if len(ids) == 0 {
			return "-"
		}
		if n := len(ids); n > 1 && ids[n-1]-ids[0] == int64(n-1) {
			return fmt.Sprint(ids[0], "-", ids[n-1])
		}
		return strings.Trim(strings.ReplaceAll(fmt.Sprint(ids), " ", ","), "[]")
	}
	switch m.do {
	case stepBind:
		return fmt.Sprintf("bind %s to %s", span(m.keeps), m.content)
	case stepLead:
		if m.pick.Content != m.content || m.pick.Release != fmt.Sprint(m.content, "/", m.episode.KeepID) {
			return "a lead with another's release"
		}
		return fmt.Sprintf("get %s by %d for %s", m.content, m.episode.KeepID, span(m.keeps))
	case stepSearch:
		return "search"
	}
	if m.at.IsZero() {
		return strings.TrimSpace("rest " + m.waits)
	}
	return fmt.Sprintf("wait %s for %s", m.at.Sub(testEpoch), m.waits)
}

// What comes next for a season, by what a look found.
func TestNextStep(t *testing.T) {
	const day = 24 * time.Hour
	in := func(d time.Duration) int64 { return ms(testEpoch.Add(d)) }
	lead := func(content string, keeps ...int64) func(*seasonFacts) {
		return func(f *seasonFacts) {
			f.leads = append(f.leads, seasonLead{Job: 1, Content: content, Keeps: keeps, Made: in(-time.Hour)})
		}
	}
	holds := func(contents ...string) func(*seasonFacts) {
		return func(f *seasonFacts) { f.held = contents }
	}
	for _, tc := range []struct {
		name string
		c    *seasonCase
		want string
	}{
		{"nothing missing", newSeasonCase(), "rest"},

		// What is held.
		{"a held pack", newSeasonCase().missing(1, 24, "").also(holds("h")), "bind 1-24 to h"},
		{"a held pack before a better one", newSeasonCase().missing(1, 24, "p:9*").also(holds("h")), "bind 1-24 to h"},
		{"a held pack and no adds", newSeasonCase().missing(1, 24, "p:9*").also(holds("h")).also(func(f *seasonFacts) { f.adds = false }), "bind 1-24 to h"},
		{"a page at a time", newSeasonCase().missing(1, 100, "").also(holds("h")), "bind 1-64 to h"},
		{"the rest of them", newSeasonCase().missing(65, 100, "").also(holds("h")), "bind 65-100 to h"},
		{"not in the first", newSeasonCase().missing(1, 3, "").also(holds("h", "k")).tried(seasonTried{Content: "h", Keeps: []int64{1, 2, 3}}), "bind 1-3 to k"},
		{"not for some", newSeasonCase().missing(1, 3, "").also(holds("h")).tried(seasonTried{Content: "h", Keeps: []int64{1, 3}}), "bind 2 to h"},
		{"for nobody", newSeasonCase().missing(1, 3, "p:1*").also(holds("h")).tried(seasonTried{Content: "h", End: EndRelease}), "get p by 1 for 1-3"},
		{"asked a week ago", newSeasonCase().missing(1, 3, "").also(holds("h")).tried(seasonTried{Content: "h", Keeps: []int64{1, 2, 3}, At: in(-keepsFor)}), "bind 1-3 to h"},
		{"asked before an edit", newSeasonCase().missing(1, 3, "").also(holds("h")).tried(seasonTried{Content: "h", Keeps: []int64{1, 2, 3}, At: in(-day)}).also(func(f *seasonFacts) { f.edited = testEpoch.Add(-time.Hour) }), "bind 1-3 to h"},
		{"unreadable for now", newSeasonCase().missing(1, 3, "p:2*").also(holds("h")).tried(seasonTried{Content: "h", Unclear: 1, Again: in(10 * time.Minute)}), "wait 10m0s for held"},
		{"unreadable, and in the list", newSeasonCase().missing(1, 3, "p:2* h:1*").also(holds("h")).tried(seasonTried{Content: "h", Unclear: 1, Again: in(10 * time.Minute)}), "get h by 1 for 1-3"},
		{"to be read again", newSeasonCase().missing(1, 3, "p:2*").also(holds("h")).tried(seasonTried{Content: "h", Unclear: 1, Again: in(0)}), "bind 1-3 to h"},
		{"unreadable too often", newSeasonCase().missing(1, 3, "p:2*").also(holds("h")).tried(seasonTried{Content: "h", Unclear: 4, Again: in(keepsFor)}), "get p by 1 for 1-3"},

		// Which release.
		{"a pack for all", newSeasonCase().missing(1, 24, "p:2* e#:2"), "get p by 1 for 1-24"},
		{"a pack ranked below the singles", newSeasonCase().missing(1, 24, "e#:2 p:2*"), "get p by 1 for 1-24"},
		{"a pack of lower quality", newSeasonCase().missing(1, 24, "e#:2 p:1*"), "get e1 by 1 for 1"},
		{"one single is better than the pack", newSeasonCase().missing(1, 1, "e1:3 p:2*").missing(2, 24, "e#:2 p:2*"), "get p by 2 for 1-24"},
		{"all but one single are better", newSeasonCase().missing(1, 23, "e#:3 p:2*").missing(24, 24, "e24:2 p:2*"), "get e1 by 1 for 1"},
		{"and the first is the odd one", newSeasonCase().missing(1, 1, "p:2* e1:2").missing(2, 24, "e#:3 p:2*"), "get e1 by 1 for 1"},
		{"and it is only in the pack", newSeasonCase().missing(1, 1, "p:2*").missing(2, 24, "e#:3 p:2*"), "get e2 by 2 for 2"},
		{"or as a worse single", newSeasonCase().missing(1, 1, "p:2* e1:1").missing(2, 24, "e#:3 p:2*"), "get e2 by 2 for 2"},
		{"all but two are better", newSeasonCase().missing(1, 22, "e#:3 p:2*").missing(23, 24, "p:2*"), "get e1 by 1 for 1"},
		{"and the first are the odd ones", newSeasonCase().missing(1, 2, "p:2*").missing(3, 24, "e#:3 p:2*"), "get e3 by 3 for 3"},
		{"half are better", newSeasonCase().missing(1, 2, "e#:3 p:2*").missing(3, 4, "p:2*"), "get p by 3 for 1-4"},
		{"the odd ones are left", newSeasonCase().missing(23, 24, "p:2*"), "get p by 23 for 23-24"},
		{"the pack for more", newSeasonCase().missing(1, 6, "a:2* b:2*").missing(7, 9, "b:2*"), "get b by 1 for 1-9"},
		{"the better pack for fewer", newSeasonCase().missing(1, 6, "a:3* b:2*").missing(7, 24, "b:2*"), "get a by 1 for 1-6"},
		{"the better rank", newSeasonCase().missing(1, 9, "b:2* a:2*"), "get b by 1 for 1-9"},
		{"a pack with one that is missing", newSeasonCase().missing(5, 5, "e5:2 p:2*"), "get e5 by 5 for 5"},
		{"only a pack", newSeasonCase().missing(5, 5, "p:1*"), "get p by 5 for 5"},
		{"a pack on an account", newSeasonCase().missing(1, 9, "p:3* e#:3 there:3*!"), "get there by 1 for 1-9"},
		{"on an account, and most have better", newSeasonCase().missing(1, 2, "there:1*!").missing(3, 9, "e#:3 there:1*!"), "get e3 by 3 for 3"},
		{"on an account, and most have not", newSeasonCase().missing(1, 2, "e#:3 there:1*!").missing(3, 9, "there:1*!"), "get there by 1 for 1-9"},
		{"on an account, and nothing better listed", newSeasonCase().missing(1, 1, "there:1*!"), "get there by 1 for 1"},
		{"a single on an account", newSeasonCase().missing(1, 2, "e#:3 there#:1!"), "get e1 by 1 for 1"},
		{"none of the first has any", newSeasonCase().missing(1, 2, "").missing(3, 4, "e#:1").searched(1, time.Hour), "get e3 by 3 for 3"},

		// What was tried.
		{"the next pack", newSeasonCase().missing(1, 9, "p:3* q:3*").tried(seasonTried{Content: "p", End: EndRelease}), "get q by 1 for 1-9"},
		{"on no account for now", newSeasonCase().missing(1, 9, "p:3* q:3*").tried(seasonTried{Content: "p", End: EndAccount, Until: in(day)}), "get q by 1 for 1-9"},
		{"only that one", newSeasonCase().missing(1, 9, "p:3*").searched(1, time.Hour).tried(seasonTried{Content: "p", End: EndAccount, Until: in(day)}), "wait 24h0m0s for account"},
		{"its time is over", newSeasonCase().missing(1, 9, "p:3*").tried(seasonTried{Content: "p", End: EndAccount, Until: in(0)}), "get p by 1 for 1-9"},
		{"no account at all", newSeasonCase().missing(1, 9, "p:3* q:3*").tried(seasonTried{Content: "p", End: EndAccount, Until: in(day), Accounts: true}), "wait 24h0m0s for account"},
		{"nothing for the first", newSeasonCase().missing(1, 3, "p:3*").tried(seasonTried{Content: "p", End: EndEpisode, Ends: 1, Keeps: []int64{1}}), "get p by 2 for 2-3"},
		{"nothing for three", newSeasonCase().missing(1, 9, "p:3* q:3*").tried(seasonTried{Content: "p", End: EndEpisode, Ends: 3, Keeps: []int64{1, 2, 3}}), "get q by 1 for 1-9"},
		{"put off", newSeasonCase().missing(1, 2, "e#:1").tried(seasonTried{Off: map[int64]int64{1: in(time.Hour), 2: in(0)}}), "get e2 by 2 for 2"},
		{"both put off", newSeasonCase().missing(1, 2, "e#:1").tried(seasonTried{Off: map[int64]int64{1: in(time.Hour), 2: in(2 * time.Hour)}}), "wait 1h0m0s for due"},
		{"ten sends", newSeasonCase().missing(1, 9, "p:3*").tried(seasonTried{Content: "a", End: EndRelease, Sent: []int64{1, 2, 3, 4, 5}}, seasonTried{Content: "b", End: EndRelease, Sent: []int64{1, 2, 3, 4, 5}}), "rest sends"},
		{"ten sends before the last copy", newSeasonCase().missing(1, 9, "p:3*").tried(seasonTried{Content: "a", End: EndRelease, Sent: []int64{1, 2, 3, 4, 5}}, seasonTried{Content: "b", End: EndRelease, Sent: []int64{1, 2, 3, 4, 5}}).also(func(f *seasonFacts) { f.since = fromMS(1) }), "get p by 1 for 1-9"},

		// Leads at work.
		{"a pack on its way", newSeasonCase().missing(2, 24, "p:3* e#:3").also(lead("p", 1)), "rest add"},
		{"a single on its way", newSeasonCase().missing(2, 4, "e#:3").also(lead("e1", 1)), "get e2 by 2 for 2"},
		{"a pack for some on its way", newSeasonCase().missing(2, 6, "").missing(7, 8, "e#:1").also(lead("p", 1, 2, 3, 4, 5, 6)), "get e7 by 7 for 7"},

		// Nothing may be added, or not by the turn.
		{"adds are off", newSeasonCase().missing(1, 9, "").also(func(f *seasonFacts) { f.adds = false }), "rest adds-off"},
		{"a person searched", newSeasonCase().missing(1, 9, "p:3*").also(func(f *seasonFacts) { f.person = f.now.Add(9 * time.Minute) }), "wait 9m0s for person"},
		{"a pin", newSeasonCase().missing(1, 1, "e1:1").each(func(e *missingEpisode) { e.pinned = true }), "rest pin"},
		{"a pin on one", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.pinned = true }).missing(2, 2, "e2:1"), "get e2 by 2 for 2"},

		// Searching.
		{"never searched", newSeasonCase().missing(1, 24, ""), "search"},
		{"searched an hour ago", newSeasonCase().missing(1, 24, "").searched(1, time.Hour), "wait 71h0m0s for due"},
		{"three days ago", newSeasonCase().missing(1, 24, "").searched(1, 3*day), "search"},
		{"often enough", newSeasonCase().missing(1, 24, "").searched(3, 9*day), "rest release"},
		{"one new", newSeasonCase().missing(1, 24, "").searched(3, 9*day).missing(25, 25, ""), "search"},
		{"one of yesterday", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.wait.Out = testEpoch.Add(-time.Hour) }), "wait 23h0m0s for due"},
		{"a list first", newSeasonCase().missing(1, 1, "").missing(2, 2, "e2:1"), "get e2 by 2 for 2"},
		{"nobody to ask", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.wait.Unasked = testEpoch.Add(5 * time.Hour) }), "wait 5h0m0s for source"},
		{"all tried", newSeasonCase().missing(1, 1, "p:1*").searched(3, 9*day).tried(seasonTried{Content: "p", End: EndRelease}), "rest release"},
	} {
		if got := nextStep(tc.c.facts).String(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// What is left of a lead that is over.
func TestSettleLeads(t *testing.T) {
	made, now := ms(testEpoch), testEpoch.Add(time.Hour)
	later := now.Add(24 * time.Hour)
	ended := func(what SeasonEnd, until time.Time, adds int, last string) Job {
		p := offered
		j := Job{ID: 7, KeepID: 1, Kind: JobSeason, ResumeRelease: p.Encode(), Adds: adds}
		if last != "" {
			j.Attempts = []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: last}}
		}
		j.EndSeason(what, until)
		return j
	}
	sent := []int64{made}
	for _, tc := range []struct {
		name   string
		job    *Job
		adding bool
		stays  bool
		tried  []seasonTried // without At
	}{
		{"at work", &Job{Kind: JobSeason, Status: JobParked}, false, true, nil},
		{"over, its add is not", &Job{Kind: JobSeason, Status: JobCancelled}, true, true, nil},
		{"gone, its add is not", nil, true, true, nil},
		{"bound", &Job{Kind: JobSeason, Status: JobDone, Adds: 1}, false, false, nil},
		{"a person's", &Job{Kind: JobAdd, Status: JobParked, Adds: 1}, false, false, nil},
		{"refused", new(ended(EndRelease, time.Time{}, 1, "refused")), false, false, []seasonTried{{End: EndRelease, Sent: sent}}},
		{"stalled", new(ended(EndAccount, later, 1, attemptStalled)), false, false, []seasonTried{{End: EndAccount, Until: ms(later), Sent: sent}}},
		{"the accounts are full", new(ended(EndAccount, later, 1, "account-full")), false, false, []seasonTried{{End: EndAccount, Until: ms(later), Accounts: true, Sent: sent}}},
		{"nobody took it for a day", new(ended(EndAccount, later, 0, "")), false, false, []seasonTried{{End: EndAccount, Until: ms(later), Accounts: true}}},
		{"unfit", new(ended(EndEpisode, time.Time{}, 0, AttemptUnfit)), false, false, []seasonTried{{End: EndEpisode, Ends: 1, Keeps: []int64{1}}}},
		{"not in it", new(ended(EndEpisode, time.Time{}, 1, AttemptNoFile)), false, false, []seasonTried{{End: EndEpisode, Ends: 1, Keeps: []int64{1}, Sent: sent}}},
		{"cancelled", &Job{KeepID: 1, Kind: JobSeason, Status: JobCancelled}, false, false, []seasonTried{{Off: map[int64]int64{1: ms(now.Add(HeldFor))}}}},
		{"cancelled after it was sent", &Job{KeepID: 1, Kind: JobSeason, Status: JobCancelled, Adds: 1}, false, false, []seasonTried{{Off: map[int64]int64{1: ms(now.Add(HeldFor))}}, {End: EndAccount, Until: ms(now.Add(HeldFor)), Sent: sent}}},
		{"gone", nil, false, false, []seasonTried{{End: EndAccount, Until: ms(now.Add(HeldFor)), Sent: sent}}},
	} {
		st := seasonState{leads: []seasonLead{{Job: 7, Content: hashA, Keeps: []int64{1, 2}, Made: made}}}
		jobs := map[int64]Job{}
		if tc.job != nil {
			jobs[7] = *tc.job
		}
		st.settle(jobs, map[int64]bool{7: tc.adding}, now)
		for i := range tc.tried {
			tc.tried[i].At = ms(now)
			if tc.tried[i].End != EndNothing {
				tc.tried[i].Content = hashA
			}
		}
		if len(st.leads) == 1 != tc.stays || fmt.Sprintf("%+v", st.tried) != fmt.Sprintf("%+v", tc.tried) {
			t.Errorf("%s: %d leads, tried %+v; want %+v", tc.name, len(st.leads), st.tried, tc.tried)
		}
	}

	// Each episode is put off for its own time.
	off := seasonState{}
	for _, at := range []int{0, 5, 7} {
		off.leads = []seasonLead{{Job: 7, Content: hashA}}
		off.settle(map[int64]Job{7: {KeepID: int64(1 + at), Kind: JobSeason, Status: JobCancelled}}, nil, testEpoch.Add(time.Duration(at)*time.Hour))
	}
	if got := off.tried[0].Off; len(off.tried) != 1 || len(got) != 2 || got[6] != ms(testEpoch.Add(11*time.Hour)) || got[8] != ms(testEpoch.Add(13*time.Hour)) {
		t.Errorf("put off %+v", off.tried)
	}

	// Once an account has it, that none took it before says nothing.
	came := seasonState{leads: []seasonLead{{Job: 7, Content: hashA}}, tried: []seasonTried{{Content: hashA, End: EndAccount, Until: ms(later), Accounts: true, Sent: sent}}}
	came.settle(map[int64]Job{7: {Kind: JobSeason, Status: JobDone}}, nil, now)
	if got := came.tried[0]; got.End != EndNothing || got.Until != 0 || got.Accounts || !slices.Equal(got.Sent, sent) {
		t.Errorf("then it came: %+v", got)
	}

	// Another end of the same release adds to it.
	st := seasonState{leads: []seasonLead{{Job: 7, Content: hashA}}, tried: []seasonTried{{Content: hashA, End: EndEpisode, Ends: 2, Keeps: []int64{4, 5}, Sent: []int64{5}, At: made}}}
	st.settle(map[int64]Job{7: ended(EndEpisode, time.Time{}, 0, AttemptUnfit)}, nil, now)
	if got := st.tried[0]; len(st.tried) != 1 || got.Ends != 3 || !slices.Equal(got.Keeps, []int64{4, 5, 1}) || !slices.Equal(got.Sent, []int64{5}) {
		t.Errorf("%+v", got)
	}
}
