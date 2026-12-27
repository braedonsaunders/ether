package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// With no previous claim, an upload made its item when no row of the list has
// its id. A list of more than adListAlone rows may leave one out, so there the
// id has to be above every id in it as well, by number. The rest is not known
// to be the add's own, and nothing removes it. A Play's add over such a list
// proves nothing, as before.
func TestAllDebridUploadMadeItem(t *testing.T) {
	const n = adListAlone
	for _, tc := range []struct {
		rows  int // with the ids 900000, 900001 and so on
		id    string
		made  bool
		delay time.Duration // of the list's answer
	}{
		{n, "77", true, 0},
		{n + 1, "77", false, 0}, // it was there, and the list left it out
		{n, "900000", false, 0},
		{n + 1, "900000", false, 0},
		{n + 1, "901000", false, 0}, // the last row's
		{n + 1, "901001", true, 0},
		{n + 300, "901299", false, 0},
		{n + 300, "901300", true, 0},
		{n + 300, "1000000", true, 0},                 // above by number, not by its text
		{n + 300, "901300", true, adListTakes},        // a list that takes a while
		{n + 300, "99999999999999999999999", true, 0}, // beyond 64 bits
	} {
		for _, downloads := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d rows, %s, downloads %t, after %v", tc.rows, tc.id, downloads, tc.delay), func(t *testing.T) {
				keepWaitForClaims(t)
				f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
				rows := make([]string, tc.rows)
				for i := range rows {
					rows[len(rows)-1-i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, 900000+i, i+1)
				}
				list := `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`
				lists := 0
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.URL.Path == "/v4/magnet/upload":
						f.adds.Add(1)
						fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":%s,"hash":%q,"ready":false}]}}`, tc.id, testHash)
					case r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == tc.id:
						fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":%s,"hash":%q,"statusCode":1,"uploadDate":1700000000}]}}`, tc.id, testHash)
					case r.URL.Path == "/v4.1/magnet/status":
						lists++
						f.clock.add(tc.delay)
						fmt.Fprint(w, list)
					default:
						return false
					}
					return true
				})
				s := keepAll(f.service(store.OpenTest(t), nil))
				r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: downloads}))
				flushClaims(t, s.claims)
				s.cleanups.Wait()
				s.Close()
				if !r.Sent || r.ItemID != tc.id || !errors.Is(err, core.ErrNotCached) || lists != 1 {
					t.Fatalf("%+v, %d lists: %v", r, lists, err)
				}
				origin := originCreated
				if !tc.made {
					origin = originUnknown
				}
				if r.Origin != origin || !downloads && (r.Proof == proofADFresh) != tc.made {
					t.Errorf("origin %s, proof %s; want %s, made %t", r.Origin, r.Proof, origin, tc.made)
				}
				if removed := f.removes.Load() == 1; removed != (tc.made && !downloads) {
					t.Errorf("%d removed", f.removes.Load())
				}
			})
		}
	}
	t.Run("a Play's add", func(t *testing.T) {
		rows := make([]string, n+1)
		for i := range rows {
			rows[i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, 900000+i, i+1)
		}
		f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
		f.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`})
		p := newAllDebrid(testKey, fastOpts(f.url))
		held, err := p.readHeld(core.WithExplicitPlay(t.Context()), testHash, p.do)
		if err != nil || len(held.ids) != n+1 || held.tells() || held.made("901001") {
			t.Errorf("%d ids, tells %t, made %t: %v", len(held.ids), held.tells(), held.made("901001"), err)
		}
	})
}

// A list that takes longer than that is older than its end: others had the time
// to add beside it. A trial does not leave on it.
func TestAllDebridSlowListProvesNothing(t *testing.T) {
	for _, tc := range []struct {
		first, second time.Duration
		sent          bool
	}{{adListTakes, 0, true}, {adListTakes + time.Second, 0, true}, {adListTakes + time.Second, adListTakes + time.Second, false}} {
		t.Run(fmt.Sprint(tc.first, tc.second), func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
			takes := []time.Duration{tc.first, tc.second}
			intercept(t, f, func(_ http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == "" && len(takes) > 0 {
					f.clock.add(takes[0])
					takes = takes[1:]
				}
				return false
			})
			s := keepAll(f.service(store.OpenTest(t), nil))
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
			if r.Sent != tc.sent || !tc.sent && KeepPreSendOf(err) != KeepPreSendUnread {
				t.Errorf("sent %t: %v", r.Sent, err)
			}
		})
	}
}

// The same account can return an old id for a torrent added again and
// the next higher id for a new torrent. Only the second trial is ours.
func TestAllDebridReaddThenNew(t *testing.T) {
	keepWaitForClaims(t)
	rows := make([]string, adListAlone+1)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, 900000+i, i+1)
	}
	f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
	f.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`})
	next := strings.Repeat("d", 40)
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/v4/magnet/upload" && f.cur() == next:
			fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":901001,"hash":%q,"ready":false}]}}`, next)
		case r.URL.Path == "/v4.1/magnet/status" && r.URL.Query().Get("id") == "901001":
			fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":901001,"hash":%q,"statusCode":1,"uploadDate":1700000000}]}}`, next)
		default:
			return false
		}
		return true
	})
	s := keepAll(f.service(store.OpenTest(t), nil))
	for _, tc := range []struct {
		hash, id, origin, proof string
		removed                 int32
	}{
		{testHash, "77", originUnknown, proofNone, 0},
		{next, "901001", originCreated, proofADFresh, 1},
	} {
		f.hash.Store(tc.hash)
		film := keepFilm()
		film.InfoHash = tc.hash
		r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film}))
		flushClaims(t, s.claims)
		s.cleanups.Wait()
		if !r.Sent || r.ItemID != tc.id || r.Origin != tc.origin || r.Proof != tc.proof || !errors.Is(err, core.ErrNotCached) || f.removes.Load() != tc.removed {
			t.Errorf("item %s: %+v, %v, %d deletes", tc.id, r, err, f.removes.Load())
		}
		f.clock.add(2 * time.Minute)
	}

	// A failed item already in the list is still a reuse.
	listed := newLifecycle(t, config.DebridAllDebrid, "cleanup")
	listed.magnets.Store("list", lookupAnswer{200, `{"status":"success","data":{"magnets":[{"id":77,"hash":"` + testHash + `","statusCode":7},` + strings.Join(rows, ",") + `]}}`})
	s = keepAll(listed.service(store.OpenTest(t), nil))
	r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if !r.Sent || r.ItemID != "77" || r.Origin != originReused {
		t.Errorf("a listed item: %+v, %v", r, err)
	}
}

// Ids are compared as the numbers they are.
func TestADIDAbove(t *testing.T) {
	for _, row := range [][2]string{{"10", "9"}, {"100", "99"}, {"12", "11"}, {"99999999999999999999999", "18446744073709551615"}} {
		if !adIDAbove(row[0], row[1]) || adIDAbove(row[1], row[0]) || adIDAbove(row[0], row[0]) {
			t.Errorf("%v", row)
		}
	}
}

// A list that Keep cannot read in full proves nothing, and that is about the account:
// it cannot be read now, and another one has its turn.
func TestAllDebridOddListIsUnread(t *testing.T) {
	for name, magnets := range map[string]string{
		"a row without a hash":          `[{"id":900000,"statusCode":4}]`,
		"the hash without a status":     fmt.Sprintf(`[{"id":900000,"hash":%q}]`, testHash),
		"no list":                       `"none"`,
		"an object in the list's place": `{"id":900000,"hash":"` + strings.Repeat("a", 40) + `","statusCode":4}`,
	} {
		t.Run(name, func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/v4.1/magnet/status" {
					return false
				}
				fmt.Fprint(w, `{"status":"success","data":{"magnets":`+magnets+`}}`)
				return true
			})
			s := keepAll(f.service(store.OpenTest(t), nil))
			r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			flushClaims(t, s.claims)
			s.Close()
			if r.Sent || f.adds.Load() != 0 || KeepPreSendOf(err) != KeepPreSendUnread {
				t.Errorf("%+v, class %d: %v", r, KeepPreSendOf(err), err)
			}
		})
	}
}

// An account that Ether leaves alone after failures in a row says until when.
func TestKeepAddOnAPausedAccount(t *testing.T) {
	f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
	s := keepAll(f.service(store.OpenTest(t), nil))
	defer s.Close()
	e := s.entryByID("account")
	until := s.now().Add(2 * time.Minute)
	e.mu.Lock()
	e.state, e.until, e.lastError = "backoff", until, "no answer"
	e.mu.Unlock()
	r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
	if r.Sent || KeepPreSendOf(err) != KeepPreSendLater || !core.SourceRetryAt(err).Equal(until) {
		t.Errorf("%+v, class %d, until %s: %v", r, KeepPreSendOf(err), core.SourceRetryAt(err), err)
	}
}

// AllDebrid can give a later trial the id of a trial Ether removed.
// Only a confirmed delete can explain that id on a long list.
func TestAllDebridRepeatedTrial(t *testing.T) {
	rows := make([]string, adListAlone+1)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, 900000+i, i+1)
	}
	long := lookupAnswer{200, `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`}
	for _, tc := range []struct {
		name                   string
		long, restart, removed bool
	}{
		{"short", false, false, true},
		{"restart", false, true, true},
		{"long", true, false, true},
		{"long restart", true, true, true},
		{"confirmed cleanup", true, false, true},
		{"other account", true, false, false},
		{"person", true, false, false},
		{"unsettled", true, true, false},
		{"recent", true, false, false},
		{"other torrent", true, false, false},
		{"other claim", true, true, false},
		{"recovered", true, false, false},
		{"unconfirmed", true, false, false},
		{"other installation", true, true, false},
		{"claim during upload", true, false, false},
		{"sent", true, false, false},
		{"unclear", false, true, false},
		{"refused", true, false, false},
		{"definite no", true, false, true},
		{"before removal", true, false, true},
		{"sent during upload", true, false, false},
		{"listed hash", false, false, false},
		{"listed id", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepWaitForClaims(t)
			ctx := t.Context()
			db := store.OpenTest(t)
			f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
			intercept(t, f, func(_ http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v4/magnet/upload" {
					if f.adds.Load() == 1 {
						f.magnets.Store("item", lookupAnswer{200, fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":77,"hash":%q,"statusCode":1,"uploadDate":1700172800}]}}`, testHash)})
					}
					if tc.name == "claim during upload" && f.adds.Load() == 1 {
						if _, err := db.ExecContext(ctx, `UPDATE debrid_claims SET remove_confirmed=0 WHERE item_id='77'`); err != nil {
							t.Error(err)
						}
					}
					if tc.name == "sent during upload" && f.adds.Load() == 1 {
						if _, err := db.ExecContext(ctx, `INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,purpose,state,sent_at)
SELECT 'other',provider_id,provider_kind,account_fp,info_hash,purpose,'sent',? FROM debrid_claims WHERE item_id='77'`, f.clock.now().UnixMilli()); err != nil {
							t.Error(err)
						}
						f.clock.add(32 * time.Second) // the answer outlasts the recent-hash check
					}
					f.state.Store("cleanup")
				}
				return false
			})
			start := func() *Service {
				s := keepAll(f.service(db, nil))
				s.SetKeepProtected(unprotected)
				return s
			}
			s := start()
			trial := func() KeepReceipt {
				t.Helper()
				r, err := s.AcquireForKeep(ctx, "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
				s.cleanups.Wait()
				flushClaims(t, s.claims)
				if tc.name != "listed hash" && (!r.Sent || r.ItemID != "77" || !errors.Is(err, core.ErrNotCached)) {
					t.Fatalf("trial: %+v, %v", r, err)
				}
				return r
			}
			if tc.name == "person" {
				s.SetKeepProtected(func(context.Context, KeepRemoval) (bool, error) { return true, nil })
			}
			first := trial()
			state, _, _ := claimRemoveState(t, db, first.ClaimID)
			if tc.name == "person" {
				if f.removes.Load() != 0 {
					t.Fatal("first trial removed")
				}
				f.state.Store("invisible") // the person deletes it before the next upload
				s.SetKeepProtected(unprotected)
			} else if state != "removed" || f.removes.Load() != 1 {
				t.Fatalf("first trial: %s, %d deletes", state, f.removes.Load())
			}
			f.clock.add(48 * time.Hour)
			if tc.long {
				f.magnets.Store("list", long)
				f.magnets.Store("item", noSuchItem[f.kind])
			}
			change := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "sent", "unclear", "refused", "definite no", "before removal":
				state, evidence := tc.name, ""
				at := f.clock.now().Add(-time.Hour)
				switch tc.name {
				case "refused":
					evidence = claimHeld
				case "definite no":
					state, evidence = claimRefused, claimNoAdd
				case "before removal":
					state, at = claimUnclear, at.Add(-48*time.Hour)
				}
				change(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,purpose,state,evidence,sent_at)
VALUES ('other','account','alldebrid',?,?,'trial',?,?,?)`, first.CredentialFP, testHash, state, evidence, at.UnixMilli())
			case "confirmed cleanup":
				change(`UPDATE debrid_claims SET state='not-added',purpose='owner-confirmed',removed_by='owner-confirmed'`)
			case "other account":
				change(`UPDATE debrid_claims SET account_fp='elsewhere'`)
			case "unsettled":
				change(`UPDATE debrid_claims SET remove_state='removing',removed_at=0,remove_confirmed=0`)
			case "recent":
				change(`UPDATE debrid_claims SET removed_at=?`, f.clock.now().Add(-20*time.Minute).UnixMilli())
			case "other torrent":
				change(`UPDATE debrid_claims SET info_hash=?`, strings.Repeat("b", 40))
			case "other claim":
				insertClaim(t, db, removingClaim{id: "second", provider: "account", kind: f.kind, account: first.CredentialFP, hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "77", state: removeKept})
			case "recovered":
				change(`UPDATE debrid_claims SET removed_by='recovered'`)
			case "unconfirmed":
				change(`UPDATE debrid_claims SET remove_confirmed=0`)
			case "other installation":
				change(`UPDATE debrid_claims SET install_id='elsewhere'`)
			case "listed hash":
				f.magnets.Store("list", lookupAnswer{200, fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":88,"hash":%q,"statusCode":1}]}}`, testHash)})
			case "listed id":
				f.magnets.Store("list", lookupAnswer{200, strings.Replace(long.body, `"id":900000`, `"id":77`, 1)})
			}
			if tc.restart {
				s.Close()
				s = start()
			}
			deletes := f.removes.Load()
			second := trial()
			if tc.name == "listed hash" && (second.Sent || f.adds.Load() != 1) {
				t.Fatal("uploaded a listed torrent")
			}
			if tc.removed {
				deletes++
			}
			if f.removes.Load() != deletes || (second.Proof == proofADFresh) != (tc.removed || tc.name == "claim during upload" || tc.name == "sent during upload") {
				t.Errorf("second trial: %s/%s, %d deletes", second.Origin, second.Proof, f.removes.Load())
			}
		})
	}
}

// A long list may leave out an item someone put back. Only the provider's
// exact gone answer for that id lets the trial use the earlier removal.
func TestAllDebridTrialLooksForOldID(t *testing.T) {
	rows := make([]string, adListAlone+1)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":%d,"hash":"%040x","statusCode":4}`, 900000+i, i+1)
	}
	long := lookupAnswer{200, `{"status":"success","data":{"magnets":[` + strings.Join(rows, ",") + `]}}`}
	there := lookupAnswer{200, `{"status":"success","data":{"magnets":[{"id":77,"hash":"` + testHash + `","statusCode":1}]}}`}
	gone := noSuchItem[config.DebridAllDebrid]
	for _, tc := range []struct {
		name    string
		answers []lookupAnswer
		send    bool
	}{
		{"complete", nil, true},
		{"gone", []lookupAnswer{gone}, true},
		// A live match is polled once like an item found in the list.
		{"downloading", []lookupAnswer{there, there}, false},
		{"listed under another hash", []lookupAnswer{there, there}, false},
		{"ready", []lookupAnswer{{200, strings.Replace(there.body, `"statusCode":1`, `"statusCode":4`, 1)}}, false},
		{"wrong hash", []lookupAnswer{{200, strings.Replace(there.body, testHash, strings.Repeat("c", 40), 1)}}, false},
		{"wrong id", []lookupAnswer{{200, strings.Replace(there.body, "77", "88", 1)}}, false},
		{"failed", []lookupAnswer{{200, strings.Replace(there.body, `"statusCode":1`, `"statusCode":7`, 1)}}, false},
		{"unreadable", []lookupAnswer{{200, "{"}}, false},
		{"other error", []lookupAnswer{{200, `{"status":"error","error":{"code":"MAGNET_NOT_FOUND"}}`}}, false},
		{"refreshed", []lookupAnswer{gone, gone}, true},
		{"back before refresh", []lookupAnswer{gone, there, there}, false},
		{"claims unreadable", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepWaitForClaims(t)
			ctx := t.Context()
			db := store.OpenTest(t)
			f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
			if tc.name == "listed under another hash" {
				f.magnets.Store("list", lookupAnswer{200, strings.Replace(long.body, `"id":900000`, `"id":77`, 1)})
			} else if len(tc.answers) > 0 {
				f.magnets.Store("list", long)
			}
			var looks atomic.Int32
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				if f.adds.Load() != 0 || r.URL.Path != "/v4.1/magnet/status" || r.URL.Query().Get("id") != "77" {
					return false
				}
				i := int(looks.Add(1)) - 1
				if i >= len(tc.answers) {
					t.Error("unexpected id lookup")
					w.WriteHeader(500)
					return true
				}
				if i == 0 && len(tc.answers) > 1 && tc.answers[0] == gone {
					f.clock.add(adRemovalBaselineAge + time.Second)
				}
				w.WriteHeader(tc.answers[i].status)
				fmt.Fprint(w, tc.answers[i].body)
				return true
			})
			s := keepAll(f.service(db, nil))
			s.SetKeepProtected(unprotected)
			s.cleanups.Wait()
			fp := s.KeepCredentials()["account"]
			if _, err := db.ExecContext(ctx, `INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at,item_kind,item_id,remove_state,removed_at,removed_by,remove_confirmed)
VALUES ('old','account','alldebrid',?,?,?,'trial','acked',1,'torrent','77','removed',?,'uncached-trial',1)`, fp, testHash, claimTestInstall, f.clock.now().Add(-48*time.Hour).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if tc.name == "claims unreadable" {
				if _, err := db.ExecContext(ctx, `ALTER TABLE debrid_claims RENAME COLUMN remove_confirmed TO unavailable`); err != nil {
					t.Fatal(err)
				}
			}
			q := keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()})
			if tc.name == "failed" {
				q.AllowDownload = func() bool { return true } // permission changed since the trial began
			}
			r, err := s.AcquireForKeep(ctx, "account", q)
			s.cleanups.Wait()
			flushClaims(t, s.claims)
			if int(looks.Load()) != len(tc.answers) || r.Sent != tc.send || f.adds.Load() != int32(boolInt(tc.send)) || f.removes.Load() != int32(boolInt(tc.send)) {
				t.Errorf("%d looks, sent %t, %d uploads, %d deletes: %v", looks.Load(), r.Sent, f.adds.Load(), f.removes.Load(), err)
			}
			if len(tc.answers) > 0 && tc.answers[len(tc.answers)-1] == there && (r.ItemID != "77" || r.Outcome != KeepPending) {
				t.Errorf("existing download: %+v, %v", r, err)
			}
			if tc.name == "claims unreadable" {
				if KeepPreSendOf(err) != KeepPreSendAbort || !errors.Is(err, ErrKeepRecord) || !strings.Contains(err.Error(), "remove_confirmed") {
					t.Errorf("claims: %v", err)
				}
				if d := s.KeepAddIn(ctx, "account", KeepNeed{}); d != 0 {
					t.Errorf("local failure paused the account for %v", d)
				}
			}
		})
	}
}

// Hold the only connection so the trial cannot read the previous claim.
// A Play on the same hash takes over even before the read's own deadline.
func TestAllDebridTrialClaimWait(t *testing.T) {
	for _, play := range []bool{false, true} {
		t.Run(fmt.Sprintf("play %t", play), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db, err := sql.Open("sqlite", ":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				req := acquireReq(true)
				req.claims = claimTestScope(db, config.DebridAllDebrid, true)
				defer req.claims.w.close(t.Context())
				db.SetMaxOpenConns(1)
				conn, err := db.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				p := newAllDebrid("test", ProviderOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					t.Errorf("unexpected request to %s", r.URL.Path)
					return nil, ErrTransport
				})}})
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				start := time.Now()
				done := make(chan error, 1)
				go func() {
					_, err := p.Acquire(keepAdmittedOn(ctx, p.pace, "account", testHash), req)
					done <- err
				}()
				synctest.Wait()
				if db.Stats().WaitCount == 0 {
					t.Fatal("trial did not wait for the database")
				}
				if play {
					_, err = p.pace.acquireUnderHash(core.WithExplicitPlay(ctx), req, func(context.Context, AcquireRequest) (*Acquired, error) {
						return &Acquired{TorrentID: "play"}, nil
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				err = <-done
				if play {
					if time.Since(start) != 0 || !errors.Is(err, core.ErrBudgetExhausted) {
						t.Errorf("takeover after %v: %v", time.Since(start), err)
					}
				} else if time.Since(start) != time.Second || KeepPreSendOf(err) != KeepPreSendAbort || !errors.Is(err, ErrKeepRecord) || !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("trial after %v: %v", time.Since(start), err)
				}
			})
		})
	}
}
