package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/safety"
)

// parentsFixture is a server with two Kids accounts (kidA, kidB), two
// parents (sam of kidA, lee of kidB) and a viewer who is no one's parent.
type parentsFixture struct {
	t                          *testing.T
	a                          *App
	kidA, kidB, sam, lee, nora int64
	owner                      int64
	tokens                     map[int64]string
}

const parentsPassword = "password-1234"

func newParentsFixture(t *testing.T) *parentsFixture {
	t.Helper()
	a := setupTestAppOwner(t)
	ctx := context.Background()
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	f := &parentsFixture{t: t, a: a, tokens: map[int64]string{}}
	names := map[*int64]string{&f.kidA: "kida", &f.kidB: "kidb", &f.sam: "sam", &f.lee: "lee", &f.nora: "nora"}
	for ptr, name := range names {
		id, err := local.CreateViewer(ctx, name, parentsPassword)
		if err != nil {
			t.Fatal(err)
		}
		*ptr = id
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.owner = owner.ID
	for _, kid := range []int64{f.kidA, f.kidB} {
		if _, err := a.applyKids(ctx, kid, ""); err != nil {
			t.Fatal(err)
		}
	}
	if w := f.ownerCall(http.MethodPut, "/safety/viewers/"+itoa(f.kidA)+"/parents", `{"parents":[`+itoa(f.sam)+`]}`); w.Code != http.StatusOK {
		t.Fatalf("link sam: %d %s", w.Code, w.Body)
	}
	if w := f.ownerCall(http.MethodPut, "/safety/viewers/"+itoa(f.kidB)+"/parents", `{"parents":[`+itoa(f.lee)+`]}`); w.Code != http.StatusOK {
		t.Fatalf("link lee: %d %s", w.Code, w.Body)
	}
	return f
}

func (f *parentsFixture) ownerCall(method, path, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	return doAdminAPI(f.t, f.a, method, "/api"+path, body)
}

// login signs a viewer in to /ether/me and keeps the token.
func (f *parentsFixture) login(t *testing.T, id int64) string {
	t.Helper()
	if token := f.tokens[id]; token != "" {
		return token
	}
	u, err := f.a.users.User(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://localhost/ether/api/me/login", strings.NewReader(`{"username":"`+u.Username+`","password":"`+parentsPassword+`"}`))
	r.RemoteAddr = "127.0.0.1:1000"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Ether-Request", "1")
	w := httptest.NewRecorder()
	f.a.Handler().ServeHTTP(w, r)
	var body struct {
		Token string `json:"token"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Token == "" {
		t.Fatalf("portal login %s: %d %s", u.Username, w.Code, w.Body)
	}
	f.tokens[id] = body.Token
	return body.Token
}

// portal calls /ether/api/me<path> as viewer id; 0 calls signed out.
func (f *parentsFixture) portal(t *testing.T, id int64, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "http://localhost/ether/api/me"+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1000"
	if id != 0 {
		r.Header.Set("Authorization", "Bearer "+f.login(t, id))
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("X-Ether-Request", "1")
	w := httptest.NewRecorder()
	f.a.Handler().ServeHTTP(w, r)
	return w
}

func (f *parentsFixture) kidIDs(t *testing.T, parent int64) []int64 {
	t.Helper()
	w := f.portal(t, parent, http.MethodGet, "/kids", "")
	var body struct {
		Kids []myKid `json:"kids"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Kids == nil {
		t.Fatalf("my kids: %d %s", w.Code, w.Body)
	}
	ids := []int64{}
	for _, k := range body.Kids {
		ids = append(ids, k.ID)
	}
	return ids
}

func TestParentLinkRules(t *testing.T) {
	f := newParentsFixture(t)
	ctx := context.Background()
	kidA := "/safety/viewers/" + itoa(f.kidA) + "/parents"
	for name, tc := range map[string]struct {
		path, body string
		code       int
	}{
		"own parent":            {kidA, `{"parents":[` + itoa(f.kidA) + `]}`, http.StatusBadRequest},
		"a kid as parent":       {kidA, `{"parents":[` + itoa(f.kidB) + `]}`, http.StatusBadRequest},
		"the owner as parent":   {kidA, `{"parents":[` + itoa(f.owner) + `]}`, http.StatusBadRequest},
		"a missing viewer":      {kidA, `{"parents":[987654]}`, http.StatusBadRequest},
		"not a Kids account":    {"/safety/viewers/" + itoa(f.nora) + "/parents", `{"parents":[` + itoa(f.sam) + `]}`, http.StatusBadRequest},
		"the owner has no kids": {"/safety/viewers/" + itoa(f.owner) + "/parents", `{"parents":[` + itoa(f.sam) + `]}`, http.StatusBadRequest},
		"no such kid":           {"/safety/viewers/987654/parents", `{"parents":[]}`, http.StatusNotFound},
	} {
		if w := f.ownerCall(http.MethodPut, tc.path, tc.body); w.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, tc.code)
		}
	}
	if got, _ := f.a.safety.ParentsOf(ctx, f.kidA); !slices.Equal(got, []int64{f.sam}) {
		t.Fatalf("refused links changed kidA's parents: %v", got)
	}

	// Two parents, one kid; both viewer pages show the link.
	w := f.ownerCall(http.MethodPut, kidA, `{"parents":[`+itoa(f.lee)+`,`+itoa(f.sam)+`,`+itoa(f.sam)+`]}`)
	var detail viewerSafetyDetail
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &detail) != nil || len(detail.Parents) != 2 {
		t.Fatalf("two parents: %d %s", w.Code, w.Body)
	}
	w = f.ownerCall(http.MethodGet, "/safety/viewers/"+itoa(f.lee), "")
	detail = viewerSafetyDetail{}
	if json.Unmarshal(w.Body.Bytes(), &detail) != nil || len(detail.ParentOf) != 2 || len(detail.Parents) != 0 {
		t.Fatalf("lee's page: %s", w.Body)
	}
	names := []string{detail.ParentOf[0].Name, detail.ParentOf[1].Name}
	if !slices.Contains(names, "kida") || !slices.Contains(names, "kidb") {
		t.Fatalf("lee is parent of %v", names)
	}

	// Off, the links stay but only removals work.
	if _, err := f.a.undoKids(ctx, f.kidA, false, ""); err != nil {
		t.Fatal(err)
	}
	if w := f.ownerCall(http.MethodPut, kidA, `{"parents":[`+itoa(f.lee)+`,`+itoa(f.sam)+`]}`); w.Code != http.StatusOK {
		t.Fatalf("unchanged list while off: %d %s", w.Code, w.Body)
	}
	if w := f.ownerCall(http.MethodPut, kidA, `{"parents":[`+itoa(f.lee)+`,`+itoa(f.sam)+`,`+itoa(f.nora)+`]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("adding while off: %d %s", w.Code, w.Body)
	}
	if w := f.ownerCall(http.MethodPut, kidA, `{"parents":[`+itoa(f.sam)+`]}`); w.Code != http.StatusOK {
		t.Fatalf("removing while off: %d %s", w.Code, w.Body)
	}
	if got, _ := f.a.safety.ParentsOf(ctx, f.kidA); !slices.Equal(got, []int64{f.sam}) {
		t.Fatalf("kidA's parents = %v", got)
	}

	// A merged viewer's links move to the viewer it joins.
	if err := f.a.safety.SetParents(ctx, f.kidB, []int64{f.lee, f.sam}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.a.users.MergeViewers(ctx, f.lee, f.nora); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.a.safety.ParentsOf(ctx, f.kidB); !slices.Equal(got, []int64{f.sam, f.nora}) && !slices.Equal(got, []int64{f.nora, f.sam}) {
		t.Fatalf("after merging lee into nora, kidB's parents = %v", got)
	}
	// Removing a viewer removes its links, as kid and as parent.
	if err := f.a.users.RemoveViewer(ctx, f.sam); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.a.safety.ParentsOf(ctx, f.kidB); !slices.Equal(got, []int64{f.nora}) {
		t.Fatalf("after removing sam, kidB's parents = %v", got)
	}
	if got, _ := f.a.safety.KidsOf(ctx, f.sam); len(got) != 0 {
		t.Fatalf("a removed viewer is still a parent of %v", got)
	}
}

func TestParentRoutesAccessControl(t *testing.T) {
	f := newParentsFixture(t)
	ctx := context.Background()
	kidA, kidB := itoa(f.kidA), itoa(f.kidB)

	if w := f.portal(t, 0, http.MethodGet, "/kids", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", w.Code)
	}
	if got := f.kidIDs(t, f.nora); len(got) != 0 {
		t.Fatalf("nora's kids = %v, want none", got)
	}
	if got := f.kidIDs(t, f.sam); !slices.Equal(got, []int64{f.kidA}) {
		t.Fatalf("sam's kids = %v", got)
	}
	notFound := func(who int64, label string) {
		t.Helper()
		for _, call := range []struct{ method, path, body string }{
			{http.MethodGet, "/kids/" + label + "/policy", ""},
			{http.MethodPut, "/kids/" + label + "/policy", `{"dailyMinutesSchoolDay":5}`},
			{http.MethodPost, "/kids/" + label + "/bonus", `{"minutes":15}`},
			{http.MethodPost, "/kids/" + label + "/message", `{"message":"hi","stop":true}`},
		} {
			if w := f.portal(t, who, call.method, call.path, call.body); w.Code != http.StatusNotFound {
				t.Errorf("viewer %d %s %s: %d %s, want 404", who, call.method, call.path, w.Code, w.Body)
			}
		}
	}
	// Not a parent, a parent of another kid, and kids that do not exist all
	// look the same.
	notFound(f.nora, kidA)
	notFound(f.sam, kidB)
	notFound(f.sam, "987654")
	notFound(f.sam, "not-a-number")
	notFound(f.sam, itoa(f.sam))
	if p := f.a.safety.Get(f.kidB); p.DailyMinutesSchoolDay == 5 {
		t.Fatal("a refused PUT changed kidB's policy")
	}
	if w := f.portal(t, f.sam, http.MethodGet, "/kids/"+kidA+"/policy", ""); w.Code != http.StatusOK {
		t.Fatalf("sam reads kidA: %d %s", w.Code, w.Body)
	}
	// A change needs the CSRF header.
	r := httptest.NewRequest(http.MethodPut, "http://localhost/ether/api/me/kids/"+kidA+"/policy", strings.NewReader(`{"episodesInARow":2}`))
	r.Header.Set("Authorization", "Bearer "+f.login(t, f.sam))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.a.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("PUT without CSRF: %d", w.Code)
	}
	// The owner's console session is not a portal sign-in.
	r = httptest.NewRequest(http.MethodGet, "http://localhost/ether/api/me/kids", nil)
	r.RemoteAddr = "127.0.0.1:1000"
	r.Header.Set("X-Plex-Token", "test-owner")
	w = httptest.NewRecorder()
	f.a.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("owner token on /me/kids: %d %s", w.Code, w.Body)
	}

	// Nothing works while the Kids account is off, and it works again
	// when it is back on.
	if _, err := f.a.undoKids(ctx, f.kidA, false, ""); err != nil {
		t.Fatal(err)
	}
	notFound(f.sam, kidA)
	if got := f.kidIDs(t, f.sam); len(got) != 0 {
		t.Fatalf("sam's kids while off = %v", got)
	}
	// A hand edit that ends the Kids account counts too.
	if _, err := f.a.applyKids(ctx, f.kidA, ""); err != nil {
		t.Fatal(err)
	}
	if got := f.kidIDs(t, f.sam); !slices.Equal(got, []int64{f.kidA}) {
		t.Fatalf("sam's kids back on = %v", got)
	}
	u, _ := f.a.users.User(ctx, f.kidA)
	edited := *u
	edited.MaxContentRating = "R"
	if err := f.a.users.UpdateUser(ctx, edited); err != nil {
		t.Fatal(err)
	}
	notFound(f.sam, kidA)
	if _, err := f.a.applyKids(ctx, f.kidA, ""); err != nil {
		t.Fatal(err)
	}
	// A parent who becomes a Kids account loses access.
	if _, err := f.a.applyKids(ctx, f.sam, ""); err != nil {
		t.Fatal(err)
	}
	notFound(f.sam, kidA)
}

func TestParentPolicyMergeKeepsOwnerSettings(t *testing.T) {
	f := newParentsFixture(t)
	ctx := context.Background()
	kidA := itoa(f.kidA)
	owner := f.a.safety.Get(f.kidA)
	owner.BlockedGenres = []string{"Horror"}
	owner.ExcludedTags = []string{"scary"}
	owner.MaxBitrateKbps = 4000
	owner.RemoteDisabled = true
	owner.Timezone = "Africa/Cairo"
	owner.Bedtime.Timezone = "Africa/Cairo"
	if err := f.a.safety.Put(ctx, f.kidA, owner); err != nil {
		t.Fatal(err)
	}
	userBefore, _ := f.a.users.User(ctx, f.kidA)

	put := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		return f.portal(t, f.sam, http.MethodPut, "/kids/"+kidA+"/policy", body)
	}
	w := put(`{"dailyMinutesSchoolDay":45,"bedtime":{"time":"19:45","wakeTime":"07:00","days":[1,2],"timezone":"UTC"},"stopAtBedtime":false,"limitStopMessage":"Done for today","weekend":"fri-sat"}`)
	var reply parentPolicyReply
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	p := f.a.safety.Get(f.kidA)
	if p.DailyMinutesSchoolDay != 45 || p.Bedtime == nil || p.Bedtime.Time != "19:45" || p.Bedtime.WakeTime != "07:00" || !slices.Equal(p.Bedtime.Days, []int{1, 2}) ||
		p.StopAtBedtime || p.LimitStopMessage != "Done for today" || p.Weekend != core.WeekendFriSat {
		t.Fatalf("parent fields not saved: %+v bedtime %+v", p, p.Bedtime)
	}
	// The owner's settings are untouched; the time zone stays the owner's.
	if !slices.Equal(p.BlockedGenres, []string{"Horror"}) || !slices.Equal(p.ExcludedTags, []string{"scary"}) || p.MaxBitrateKbps != 4000 || !p.RemoteDisabled ||
		!slices.Contains(p.AllowedTags, "kids") || p.Timezone != "Africa/Cairo" || p.Bedtime.Timezone != "Africa/Cairo" ||
		p.DailyMinutesWeekend != owner.DailyMinutesWeekend || p.PausedStopMinutes != owner.PausedStopMinutes || p.BedtimeStopMessage != owner.BedtimeStopMessage {
		t.Fatalf("owner settings changed: %+v", p)
	}
	if reply.Timezone != "Africa/Cairo" || reply.Policy.DailyMinutesSchoolDay != 45 {
		t.Fatalf("reply = %+v", reply)
	}
	userAfter, _ := f.a.users.User(ctx, f.kidA)
	if !slices.Equal(userAfter.AllowedLibraries, userBefore.AllowedLibraries) || userAfter.MaxContentRating != userBefore.MaxContentRating {
		t.Fatalf("user record changed: %+v", userAfter)
	}

	// Owner-only and unknown fields are refused and change nothing.
	for _, body := range []string{
		`{"allowedTags":[]}`, `{"blockedGenres":[]}`, `{"timezone":"UTC"}`, `{"allowedLibraries":[]}`,
		`{"dailyMinutesSchoolDay":30,"excludedTags":[]}`, `{"maxBitrateKbps":0}`,
		`{"maxContentRating":"R"}`, `{"maxContentRating":"NC-17"}`, `{"maxContentRating":""}`, `{"maxContentRating":"TV-MA"}`,
		`{"weekend":"sun-mon"}`, `{"kidsAge":"toddlers"}`, `{"bedtime":{"time":"25:00","wakeTime":"07:00"}}`,
		`{"dailyMinutesSchoolDay":-1}`, `{"dailyMinutesSchoolDay":"lots"}`, `{}`,
	} {
		if w := put(body); w.Code != http.StatusBadRequest {
			t.Errorf("PUT %s: %d %s, want 400", body, w.Code, w.Body)
		}
	}
	if after := f.a.safety.Get(f.kidA); after.DailyMinutesSchoolDay != 45 || !slices.Contains(after.AllowedTags, "kids") || len(after.ExcludedTags) != 1 {
		t.Fatalf("a refused PUT changed the policy: %+v", after)
	}
	if u, _ := f.a.users.User(ctx, f.kidA); u.MaxContentRating != userBefore.MaxContentRating {
		t.Fatalf("a refused rating was saved: %q", u.MaxContentRating)
	}

	// The rating moves within the kids range.
	for rating, want := range map[string]string{"TV-14": "PG-13", "G": "G", "TV-Y7": "PG"} {
		if w := put(`{"maxContentRating":"` + rating + `"}`); w.Code != http.StatusOK {
			t.Fatalf("rating %s: %d %s", rating, w.Code, w.Body)
		}
		if u, _ := f.a.users.User(ctx, f.kidA); u.MaxContentRating != want {
			t.Fatalf("rating %s stored %q, want %q", rating, u.MaxContentRating, want)
		}
	}

	// The age group goes through the switch: values still at the old
	// group's defaults move, the parent's own value stays.
	if w := put(`{"kidsAge":"teens"}`); w.Code != http.StatusOK {
		t.Fatalf("age: %d %s", w.Code, w.Body)
	}
	p = f.a.safety.Get(f.kidA)
	teens := safety.KidsDefaultsFor("teens")
	if p.KidsAge != "teens" || p.DailyMinutesSchoolDay != 45 || p.DailyMinutesWeekend != teens.WeekendMinutes || len(p.ExcludedTags) != 1 {
		t.Fatalf("teens policy = %+v", p)
	}
	if w := put(`{"bedtime":null}`); w.Code != http.StatusOK || f.a.safety.Get(f.kidA).Bedtime != nil {
		t.Fatalf("bedtime off: %d %s", w.Code, w.Body)
	}
	if st, _ := f.a.isKidsAccount(ctx, f.kidA); !st {
		t.Fatal("parent changes ended the Kids account")
	}
}

func TestParentBonusMessageAndAudit(t *testing.T) {
	f := newParentsFixture(t)
	ctx := context.Background()
	kidA := itoa(f.kidA)
	w := f.portal(t, f.sam, http.MethodPost, "/kids/"+kidA+"/bonus", `{"minutes":30}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"bonusMinutes":30`) {
		t.Fatalf("bonus: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`{"minutes":0}`, `{"minutes":-15}`, `{"minutes":721}`} {
		if w := f.portal(t, f.sam, http.MethodPost, "/kids/"+kidA+"/bonus", body); w.Code != http.StatusBadRequest {
			t.Errorf("bonus %s: %d", body, w.Code)
		}
	}
	w = f.portal(t, f.sam, http.MethodGet, "/kids", "")
	if !strings.Contains(w.Body.String(), `"bonusMinutes":30`) || !strings.Contains(w.Body.String(), `"playing":[]`) {
		t.Fatalf("my kids after bonus: %s", w.Body)
	}
	w = f.portal(t, f.sam, http.MethodPost, "/kids/"+kidA+"/message", `{"message":"Dinner is ready"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"streams":0`) {
		t.Fatalf("message: %d %s", w.Code, w.Body)
	}
	w = f.portal(t, f.sam, http.MethodPost, "/kids/"+kidA+"/message", `{"message":"Bedtime now","stop":true}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"stopped":0`) {
		t.Fatalf("stop: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`{"message":"  "}`, `{"message":"` + strings.Repeat("a", 4097) + `"}`} {
		if w := f.portal(t, f.sam, http.MethodPost, "/kids/"+kidA+"/message", body); w.Code != http.StatusBadRequest {
			t.Errorf("message %.20s: %d", body, w.Code)
		}
	}
	if w := f.portal(t, f.sam, http.MethodPut, "/kids/"+kidA+"/policy", `{"dailyMinutesSchoolDay":50,"bedtime":{"time":"19:00","wakeTime":"06:30"}}`); w.Code != http.StatusOK {
		t.Fatalf("policy: %d %s", w.Code, w.Body)
	}
	// A save that changes nothing records nothing.
	if w := f.portal(t, f.sam, http.MethodPut, "/kids/"+kidA+"/policy", `{"dailyMinutesSchoolDay":50}`); w.Code != http.StatusOK {
		t.Fatalf("same policy: %d %s", w.Code, w.Body)
	}

	sam, _ := f.a.users.User(ctx, f.sam)
	kid, _ := f.a.users.User(ctx, f.kidA)
	parent, child := viewerDisplayName(sam), viewerDisplayName(kid)
	want := map[string]string{
		"parent.bonus":   parent + " added 30 min of bonus time for " + child,
		"parent.message": parent + " sent " + child + " a message",
		"parent.stop":    parent + " stopped " + child + "'s streams with a message",
		"parent.policy":  parent + " changed " + child + "'s daily limit and bedtime",
	}
	var entries []auditlog.Entry
	deadline := time.Now().Add(10 * time.Second)
	for {
		page, err := f.a.auditLog().List(ctx, auditlog.Query{Category: "viewer", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		entries = slices.DeleteFunc(page.Entries, func(e auditlog.Entry) bool { return !strings.HasPrefix(e.Action, "parent.") })
		if len(entries) >= len(want) || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(entries) != len(want) {
		t.Fatalf("audit entries = %+v, want %d", entries, len(want))
	}
	for _, e := range entries {
		if e.Label != want[e.Action] || e.Actor != parent || e.ActorID != f.sam || e.Target != child {
			t.Errorf("entry %+v, want label %q by %s", e, want[e.Action], parent)
		}
		if strings.Contains(string(e.Details), "Dinner") || strings.Contains(string(e.Details), "Bedtime now") {
			t.Errorf("the audit log kept a message: %s", e.Details)
		}
	}
}

// A parent stops a kid's live stream with a message, and sees it playing
// first.
func TestParentStopsAKidsStream(t *testing.T) {
	f := newParentsFixture(t)
	ctx := context.Background()
	// No bedtime or limit refuses the tune whatever the time of day.
	p := f.a.safety.Get(f.kidA)
	p.Bedtime, p.StopAtBedtime, p.DailyMinutesSchoolDay, p.DailyMinutesWeekend, p.EpisodesInARow = nil, false, 0, 0, 0
	if err := f.a.safety.Put(ctx, f.kidA, p); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			io.WriteString(w, "segment")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nseg.ts\n")
	}))
	defer upstream.Close()
	channel, err := f.a.livetv.SaveChannel(ctx, livetv.Channel{ID: "kids-channel", Number: "1", Name: "Cartoons", Kind: "iptv", StreamURL: upstream.URL + "/live.m3u8", Rating: "G", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	kid, _ := f.a.users.User(ctx, f.kidA)
	info, err := f.a.livetv.Tune(ctx, kid, channel.ID, core.ClientCaps{ClientID: "kids-tv", Platform: "Fixture", Product: "Fixture TV"})
	if err != nil {
		t.Fatal(err)
	}
	seg := httptest.NewRecorder()
	f.a.livetv.ServeRelaySegment(seg, httptest.NewRequest(http.MethodGet, "/", nil), info.ID, 0, kid)
	if seg.Code != http.StatusOK {
		t.Fatalf("segment: %d %s", seg.Code, seg.Body)
	}
	w := f.portal(t, f.sam, http.MethodGet, "/kids", "")
	var list struct {
		Kids []myKid `json:"kids"`
	}
	if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Kids) != 1 || len(list.Kids[0].Playing) != 1 || list.Kids[0].Playing[0].Title == "" {
		t.Fatalf("now playing: %d %s", w.Code, w.Body)
	}
	// Another parent's kid's stream is out of reach.
	if w := f.portal(t, f.lee, http.MethodPost, "/kids/"+itoa(f.kidA)+"/message", `{"message":"Bed","stop":true}`); w.Code != http.StatusNotFound || len(f.a.livetv.ViewingSessions()) != 1 {
		t.Fatalf("lee stopping kidA: %d %s", w.Code, w.Body)
	}
	w = f.portal(t, f.sam, http.MethodPost, "/kids/"+itoa(f.kidA)+"/message", `{"message":"Bedtime","stop":true}`)
	var result streamMessageResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Streams != 1 || result.Stopped != 1 {
		t.Fatalf("stop: %d %s", w.Code, w.Body)
	}
	if n := len(f.a.livetv.ViewingSessions()); n != 0 {
		t.Fatalf("%d live sessions left after the stop", n)
	}
}
