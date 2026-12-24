package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// failingAccount is one provider's listing with one item in each state it
// can report.
type failingAccount struct {
	kind, user, path string // user: the account lookup's path
	list, row        string // row takes the id, the hash and the state
	states           map[string]string
	noFailure        bool // the provider's rows never say failed
}

const observedHash = "0123456789012345678901234567890123456789"

var failingAccounts = []failingAccount{
	{kind: config.DebridRealDebrid, user: "/user", path: "/torrents", list: `[%s]`, row: `{"id":"%s","hash":"%s","status":"%s"}`,
		states: map[string]string{"good": "downloaded", "failed": "dead", "transfer": "downloading", "unknown": "new state"}},
	{kind: config.DebridAllDebrid, user: "/v4/user", path: "/v4.1/magnet/status", list: `{"status":"success","data":{"magnets":[%s]}}`, row: `{"id":%s,"hash":"%s","statusCode":%s}`,
		states: map[string]string{"good": "4", "failed": "11", "transfer": "1", "unknown": "99"}},
	{kind: config.DebridTorBox, user: "/user/me", path: "/torrents/mylist", list: `{"success":true,"data":[%s]}`, row: `{"id":%s,"hash":"%s",%s}`,
		states: map[string]string{"good": `"download_state":"cached","download_present":true,"download_finished":true`,
			"failed":   `"download_state":"expired","download_present":false,"download_finished":true`,
			"transfer": `"download_state":"downloading"`, "unknown": `"download_state":"new state"`}},
	{kind: config.DebridOffcloud, user: "/account/info", path: "/cloud/history", list: `[%s]`, row: `{"requestId":"%s","originalLink":"magnet:?xt=urn:btih:%s","status":"%s"}`,
		states: map[string]string{"good": "downloaded", "failed": "error", "transfer": "downloading", "unknown": "new state"}},
	{kind: config.DebridTorrin, user: "/api/me", path: "/api/jobs", list: `[%s]`, row: `{"id":"%s","info_hash":"%s","status":"%s","created_at":"2026-01-02T03:04:05Z"}`,
		states: map[string]string{"good": "complete", "failed": "evicted", "transfer": "downloading", "unknown": "new state"}},
	{kind: config.DebridDebridLink, user: "/account/infos", path: "/seedbox/list", list: `{"success":true,"value":[%s]}`, row: `{"id":"%s","hashString":"%s",%s}`, noFailure: true,
		states: map[string]string{"good": `"status":100`, "failed": `"status":-1`, "transfer": `"status":4,"downloadPercent":50`, "unknown": `"srvMaint":true,"status":100`}},
}

// serve answers a reading in one state. A "partial" listing also has a row
// that cannot be identified, a "cut" one says that it is a part, and
// "no-queue" comes with a TorBox queue that cannot be read. A TorBox "omitted" item is only in the answer to a lookup by its id.
func (p failingAccount) serve(r *http.Request, state string) (int, string) {
	switch r.URL.Path {
	case p.user:
		return 200, map[string]string{
			"/user":          `{"username":"owner","type":"premium"}`,
			"/v4/user":       `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`,
			"/user/me":       `{"success":true,"data":{"email":"owner","plan":1}}`,
			"/account/infos": `{"success":true,"value":{"username":"owner","accountType":1}}`,
			"/account/info":  `{"user_id":"owner","is_premium":true}`,
			"/api/me":        `{"email":"owner"}`,
		}[p.user]
	case "/queued/getqueued":
		if slices.Contains(strings.Fields(state), "no-queue") {
			return 200, `{"success":true,"data":null}`
		}
		return 200, `{"success":true,"data":[]}`
	case p.path:
		words := strings.Fields(state)
		has := func(word string) bool { return slices.Contains(words, word) }
		status := http.StatusOK
		if has("cut") {
			status = http.StatusPartialContent
		}
		state = words[len(words)-1]
		item := fmt.Sprintf(p.row, "1", observedHash, p.states[state])
		if r.URL.Query().Get("id") != "" {
			return 200, `{"success":true,"data":` + item + `}`
		}
		var rows []string
		if !has("omitted") {
			rows = append(rows, item)
		}
		if has("partial") {
			rows = append(rows, fmt.Sprintf(p.row, "2", "", p.states["good"]))
		}
		return status, fmt.Sprintf(p.list, strings.Join(rows, ","))
	}
	return 0, ""
}

// The rule for a kept copy its provider marks failed, over every listing
// provider: two scheduled readings that say so end its Ready, one that shows
// it finished restores it, and no other answer counts for or against it. Each
// needs whole answers in their proper form; one with a row it cannot read
// decides only once it was left open for a day.
func TestObserveFailedCopy(t *testing.T) {
	runs := storeRuns{}
	for _, tc := range []struct {
		readings string
		failed   bool
	}{
		{"good,good", false},
		{"failed", false},
		{"failed,failed", true},
		{"failed,failed,failed", true},
		{"failed,good,failed", false},
		{"failed,good,failed,failed", true},
		{"failed,failed,good", false},
		{"failed,failed,partial good", false},
		// What is left open may be another item of the torrent: that waits,
		// for a day after the first reading that left it open at most.
		{"failed,partial failed", false},
		{"failed,partial failed,failed", true},
		{"failed,partial failed,partial failed,partial failed,partial failed", false},
		{"failed,partial failed,partial failed,partial failed,partial failed,partial failed", true},
		{"partial failed,failed", true},
		{"partial failed,partial failed,partial failed,partial failed", false},
		{"partial failed,partial failed,partial failed,partial failed,partial failed", true},
		{"failed,cut failed", false},
		{"cut failed,failed", false},
		{"cut failed,cut failed,cut failed", false},
		{"failed,cut failed,failed", true},
		{"no-queue failed,no-queue failed,no-queue failed,no-queue failed,no-queue failed", false}, // null is no answer
		{"no-queue partial failed,no-queue partial failed,no-queue partial failed,no-queue partial failed,no-queue partial failed,no-queue partial failed", false},
		{"failed,unknown,failed", true},
		{"failed,transfer,failed", true},
		{"failed,partial unknown,failed", true},
		{"unknown,unknown,unknown", false},
		{"transfer,transfer,transfer", false},
		{"failed,failed,unknown", true},
		{"failed,failed,transfer", true},
		{"failed,failed,partial failed", true},
		{"omitted failed,omitted failed", true},
		{"failed,omitted failed", true},
		{"omitted failed,omitted good,omitted failed", false},
		{"omitted failed,omitted failed,omitted good", false},
	} {
		for _, p := range failingAccounts {
			if (strings.Contains(tc.readings, "omitted") || strings.Contains(tc.readings, "no-queue")) && p.kind != config.DebridTorBox {
				continue // only TorBox has a queue and is asked for an item its list omits
			}
			t.Run(p.kind+"/"+tc.readings, func(t *testing.T) {
				rounds := strings.Split(tc.readings, ",")
				r := runs.observe(t, p, len(rounds), func(r *http.Request, round int) (int, string) { return p.serve(r, rounds[round]) })
				state := keep.StateOf(keep.Input{Bound: true, Payload: true, Routes: []keep.FileRoute{{Status: r.Status, Covers: r.covered}}})
				failed := tc.failed && !p.noFailure
				if (state.Kind != keep.Ready) != failed || failed && r.Status != keep.RouteFailed || !failed && r.Status != keep.RoutePresent {
					t.Errorf("route %s shows %s, want failed=%v", r.Status, state, failed)
				}
				if good := strings.Contains(tc.readings, "good"); r.seen() != good {
					t.Errorf("last seen %v, bound %v", r.SeenAt, r.bound)
				}
			})
		}
	}
	t.Logf("%d runs through the store", len(runs))
}

// observed is what the store has of the recorded copy after some readings: the
// copy, whether it has the title's file, and when it was bound. said is what each
// reading told the store (says).
type observed struct {
	keep.Route
	covered bool
	bound   time.Time
	said    []string
}

func (o observed) seen() bool { return o.SeenAt.After(o.bound) }

// storeRuns are the runs through the store so far, by what their readings said.
// What an answer of a provider says is for the reader to tell and needs no store:
// every case reads its own answers. What follows is for the store to tell and
// depends on nothing else, so cases whose readings say the same share one run.
type storeRuns map[string]observed

func (runs storeRuns) observe(t *testing.T, p failingAccount, rounds int, serve func(*http.Request, int) (int, string)) observed {
	t.Helper()
	clock := &fakeClock{at: time.Date(2030, 3, 17, 12, 0, 0, 0, time.UTC)}
	svc, fp, round := p.service(t, clock, rounds, serve)
	var said, key []string
	for range rounds {
		at := clock.now()
		o := svc.ObserveKeepAccount(t.Context(), "p", clock.database)
		said = append(said, says(o, fp, at))
		key = append(key, said[len(said)-1])
		if lookup := o.MissingLookup(); lookup != nil && listing(o).Items["1"].Hash == "" {
			answer := lookup(t.Context(), "1")
			key = append(key, fmt.Sprintf("by its id %q, retry in %s, answered %t, over %t", exactStatus(answer, observedHash), wait(at, answer.Err), o.Answered(), o.Over()))
		}
		clock.add(6 * time.Hour)
	}
	if *round != rounds-1 {
		t.Fatalf("%d readings", *round+1)
	}
	all := strings.Join(key, "; ")
	out, ok := runs[all]
	if !ok {
		if out = p.observe(t, rounds, serve); !slices.Equal(out.said, said) {
			t.Fatalf("the scheduled readings said %q, these %q", out.said, said)
		}
		runs[all] = out
	}
	return out
}

func wait(at time.Time, err error) time.Duration {
	if retry := observationRetry(at, err); !retry.IsZero() {
		return retry.Sub(at)
	}
	return 0
}

// says is all that a reading of the account fp at a time tells the store
// (worker.observe), with the hashes as the recorded copy's own or another.
func says(o debrid.Observation, fp string, at time.Time) string {
	name := func(hash string) string {
		if hash == observedHash {
			return "own"
		}
		return "other"
	}
	l := listing(o)
	var items, uncertain []string
	for id, item := range l.Items {
		items = append(items, fmt.Sprintf("%s %s %q at %d", id, name(item.Hash), item.Status, l.Place[id]))
	}
	for hash := range l.Uncertain {
		uncertain = append(uncertain, name(hash))
	}
	slices.Sort(items)
	slices.Sort(uncertain)
	return fmt.Sprintf("%q, uncertain %q; provider %s, identified %t, same account %t, presence %t, absence %t, by id %t, answered %t, whole %t, current %t, over %t, retry in %s",
		items, uncertain, o.ProviderID, o.Identified(), o.AccountFP == fp, o.CanShowPresence(), o.CanProveAbsence(), o.MissingLookup() != nil, o.Answered(), o.Whole(), o.Current(), o.Over(), wait(at, o.Err))
}

// service is the reader of a new account, which answers rounds readings. round is
// the one it is at.
func (p failingAccount) service(t *testing.T, clock *fakeClock, rounds int, serve func(r *http.Request, round int) (int, string)) (svc *debrid.Service, fp string, round *int) {
	t.Helper()
	cfg := config.DebridProvider{ID: "p", Kind: p.kind, Enabled: true, APIKey: "test-key-123"}
	fp = (debrid.Account{User: "owner"}).KeepFingerprint(cfg, nil)
	n := -1
	round = &n
	tr := observationTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == p.user {
			n++
		}
		if r.Method != http.MethodGet || n < 0 || n >= rounds {
			return nil, fmt.Errorf("unexpected %s %s in reading %d", r.Method, r.URL.Path, n)
		}
		status, body := serve(r, n)
		if status == 0 {
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
		header := http.Header{}
		if r.URL.Path == "/torrents" {
			header.Set("X-Total-Count", fmt.Sprint(strings.Count(body, `"id"`)))
		}
		return &http.Response{Request: r, StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	opts := debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: tr}}
	svc = debrid.NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, debrid.Options{Now: clock.now, ProviderOptions: opts})
	t.Cleanup(func() { svc.Close() })
	return svc, fp, round
}

// observe binds item 1 of a new account and has the scheduled reader read
// that account rounds times.
func (p failingAccount) observe(t *testing.T, rounds int, serve func(r *http.Request, round int) (int, string)) (out observed) {
	t.Helper()
	h := newHarness(t)
	ctx := t.Context()
	svc, fp, round := p.service(t, h.clock, rounds, serve)
	h.rec = &Reconcile{Observe: func(ctx context.Context, id string, now func(context.Context) (time.Time, error)) debrid.Observation {
		at := h.now()
		o := svc.ObserveKeepAccount(ctx, id, now)
		out.said = append(out.said, says(o, fp, at))
		return o
	}}
	h.step = func(context.Context, keep.Job) Result {
		return Result{Verdict: Matched, Publish: func(ctx context.Context, s *keep.Store, j keep.Job) error {
			route := keep.Route{ProviderID: "p", AccountFP: fp, ItemID: "1", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}, SeenAt: h.now()}
			return s.Publish(ctx, j, keep.Hold{Protocol: "torrent", ContentKey: observedHash}, route, keep.Binding{BoundBy: keep.BoundByMatch, FilePath: "movie", FileSize: 1024})
		}}
	}
	j := h.job(1, keep.Job{})
	h.start()
	sleep := h.settle()
	out.bound = h.now()
	for range rounds {
		h.elapse(sleep)
		sleep = h.settle()
	}
	h.quiet(sleep)
	if *round != rounds-1 || sleep.wait < 6*time.Hour {
		t.Fatalf("%d readings, next in %v", *round+1, sleep.wait)
	}
	b := must(h.view.Bindings(ctx, j.KeepID))[0]
	out.Route = must(h.view.AllRoutes(ctx, b.HoldID))[0]
	out.covered = out.Selection.Covers(b.FilePath)
	if h.visited(j.ID) != 1 {
		t.Error("a reading ran the title's job")
	}
	return out
}

// TestObserveOverlap: an item in the rows that two pages both show says
// nothing in a reading where they differ, and counts when they agree.
func TestObserveOverlap(t *testing.T) {
	i := slices.IndexFunc(failingAccounts, func(p failingAccount) bool { return p.kind == config.DebridTorBox })
	p := failingAccounts[i]
	for _, tc := range []struct {
		first, second string
		want          keep.RouteStatus
		seen          bool
	}{
		{"failed", "failed", keep.RouteFailed, false},
		{"transfer", "failed", keep.RoutePresent, false},
		{"good", "failed", keep.RoutePresent, false},
		{"failed", "good", keep.RoutePresent, false},
		{"unknown", "failed", keep.RoutePresent, false},
		{"good", "good", keep.RoutePresent, true},
	} {
		t.Run(tc.first+", then "+tc.second, func(t *testing.T) {
			r := p.observe(t, 5, func(r *http.Request, _ int) (int, string) {
				if r.URL.Path != p.path || r.URL.Query().Get("id") != "" {
					return p.serve(r, "good")
				}
				from, to, state := 2, 1001, tc.first
				if r.URL.Query().Get("offset") == "950" {
					from, to, state = 952, 1011, tc.second
				}
				var rows []string
				for i := from; i <= to; i++ {
					id, hash, state := fmt.Sprint(i), fmt.Sprintf("%040x", i), state
					if i == 960 {
						id, hash = "1", observedHash
					} else {
						state = "good"
					}
					rows = append(rows, fmt.Sprintf(p.row, id, hash, p.states[state]))
				}
				return 200, fmt.Sprintf(p.list, strings.Join(rows, ","))
			})
			if seen := r.seen(); r.Status != tc.want || seen != tc.seen {
				t.Errorf("%s, seen again %v; want %s, %v", r.Status, seen, tc.want, tc.seen)
			}
		})
	}
}

// TestObserveIDTwice: pages can move while they are read, so a row may come
// twice: the same id, hash and state are one row, which counts, also when one
// carries a time that cannot be read. Two rows of
// one id that differ, or of which one cannot be read, say nothing about the
// item but that it is there: it does not fail, not even for the first time,
// and is not seen finished.
func TestObserveIDTwice(t *testing.T) {
	runs := storeRuns{}
	field := regexp.MustCompile(`"([a-zA-Z_]+)":"([^"]*)HASH",`)
	for _, p := range failingAccounts {
		for _, hash := range []struct{ name, text, raw string }{
			{"the same hash", observedHash, ""},
			{"another hash", strings.Repeat("12", 20), ""},
			{"a v2 hash", strings.Repeat("ab", 32), ""},
			{"an empty hash", "", `""`},
			{"null", "", `null`},
			{"a number", "", `7`},
			{"an object", "", `{}`},
			{"no hash", "", ""},
			{"an odd time", observedHash, ""},
		} {
			if hash.name == "an odd time" && p.kind != config.DebridTorrin {
				continue // only its rows carry one that is read
			}
			other := func(state string) string {
				row := fmt.Sprintf(p.row, "1", "HASH", p.states[state])
				if hash.name == "an odd time" {
					row = strings.Replace(row, "2026-01-02T03:04:05Z", "yesterday", 1)
				}
				return field.ReplaceAllStringFunc(row, func(f string) string {
					m := field.FindStringSubmatch(f)
					switch {
					case len(hash.text) == 64 && m[2] != "":
						return `"` + m[1] + `":"magnet:?xt=urn:btmh:1220` + hash.text + `",`
					case hash.text != "":
						return `"` + m[1] + `":"` + m[2] + hash.text + `",`
					case hash.raw != "":
						return `"` + m[1] + `":` + hash.raw + `,`
					}
					return ""
				})
			}
			for _, states := range [][2]string{{"failed", "failed"}, {"failed", "good"}, {"failed", "transfer"}, {"good", "good"}, {"good", "failed"}} {
				for _, order := range []string{"after", "before"} {
					t.Run(strings.Join([]string{p.kind, states[0], hash.name, states[1], order}, "/"), func(t *testing.T) {
						rows := []string{fmt.Sprintf(p.row, "1", observedHash, p.states[states[0]]), other(states[1])}
						if order == "before" {
							slices.Reverse(rows)
						}
						r := runs.observe(t, p, 6, func(r *http.Request, _ int) (int, string) {
							if r.URL.Path == p.path && r.URL.Query().Get("id") == "" {
								return 200, fmt.Sprintf(p.list, strings.Join(rows, ","))
							}
							return p.serve(r, "good")
						})
						one := hash.text == observedHash && states[0] == states[1]
						want := keep.RoutePresent
						if one && states[0] == "failed" && !p.noFailure {
							want = keep.RouteFailed
						}
						if seen := r.seen(); r.Status != want || seen != (one && states[0] == "good") {
							t.Errorf("%s, seen again %v; want %s; rows %s", r.Status, seen, want, strings.Join(rows, ","))
						}
					})
				}
			}
		}
	}
	t.Logf("%d runs through the store", len(runs))
}
