package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// countedAccount is an account that already holds other items and takes adds:
// every added torrent is finished at once. It counts the requests of each kind
// and the rows its listings answered with.
type countedAccount struct {
	kind string
	mu   sync.Mutex
	rows []string // hashes, oldest first; the id is the place + 1000
	seen map[string]int
	at   time.Time
}

func (a *countedAccount) now() time.Time { a.mu.Lock(); defer a.mu.Unlock(); return a.at }

func (a *countedAccount) advance(d time.Duration) { a.mu.Lock(); a.at = a.at.Add(d); a.mu.Unlock() }

func (a *countedAccount) add(hash string) int {
	a.rows = append(a.rows, hash)
	return 999 + len(a.rows)
}

func (a *countedAccount) row(id int) string {
	hash := a.rows[id-1000]
	switch a.kind {
	case config.DebridRealDebrid:
		return fmt.Sprintf(`{"id":"%d","hash":%q,"status":"downloaded","filename":"x","bytes":2000000000,"files":[{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":1}],"links":["https://rd.example/%d"]}`, id, hash, id)
	case config.DebridAllDebrid:
		return fmt.Sprintf(`{"id":%d,"hash":%q,"statusCode":4}`, id, hash)
	case config.DebridOffcloud:
		return fmt.Sprintf(`{"requestId":"%d","originalLink":"magnet:?xt=urn:btih:%s","status":"downloaded"}`, id, hash)
	}
	return fmt.Sprintf(`{"id":%d,"hash":%q,"download_state":"cached","download_present":true,"download_finished":true,"files":[{"id":1,"name":"Film.mkv","size":2000000000}]}`, id, hash)
}

// page is part of the list, newest first.
func (a *countedAccount) page(offset, limit int) string {
	var out []string
	for i := len(a.rows) - 1 - offset; i >= 0 && len(out) < limit; i-- {
		out = append(out, a.row(1000+i))
	}
	a.seen["rows"] += len(out)
	return "[" + strings.Join(out, ",") + "]"
}

func (a *countedAccount) RoundTrip(r *http.Request) (*http.Response, error) {
	sent := ""
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		sent = string(b)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.at = a.at.Add(200 * time.Millisecond)
	q, path, h := r.URL.Query(), r.URL.Path, http.Header{}
	h.Set("Date", a.at.UTC().Format(http.TimeFormat))
	number := func(key string, or int) int {
		if n, err := strconv.Atoi(q.Get(key)); err == nil {
			return n
		}
		return or
	}
	hash := ""
	if i := strings.Index(strings.ToLower(sent), "btih"); i >= 0 {
		if hash = strings.TrimPrefix(strings.TrimPrefix(sent[i+4:], ":"), "%3A"); len(hash) > 40 {
			hash = strings.ToLower(hash[:40])
		}
	}
	code, class, body := 200, "other", ""
	account := map[string]string{
		"/user":         `{"username":"owner","type":"premium"}`,
		"/v4/user":      `{"status":"success","data":{"user":{"username":"owner","isPremium":true}}}`,
		"/user/me":      `{"success":true,"data":{"email":"owner","plan":1}}`,
		"/account/info": `{"user_id":"owner","is_premium":true}`,
	}
	switch {
	case account[path] != "":
		class, body = "account", account[path]
	case path == "/torrents/addMagnet":
		code, class, body = 201, "add", fmt.Sprintf(`{"id":"%d"}`, a.add(hash))
	case path == "/v4/magnet/upload":
		class, body = "add", fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":%d,"hash":%q,"ready":true}]}}`, a.add(hash), hash)
	case path == "/torrents/createtorrent":
		class, body = "add", fmt.Sprintf(`{"success":true,"data":{"torrent_id":%d}}`, a.add(hash))
	case path == "/cloud":
		class, body = "add", fmt.Sprintf(`{"requestId":"%d"}`, a.add(hash))
	case path == "/torrents":
		h.Set("X-Total-Count", strconv.Itoa(len(a.rows)))
		class, body = "list", a.page(number("offset", 0), number("limit", 100))
	case path == "/cloud/history":
		class, body = "list", a.page(0, len(a.rows))
	case path == "/v4.1/magnet/status" && q.Get("id") == "":
		class, body = "list", `{"status":"success","data":{"magnets":`+a.page(0, len(a.rows))+`}}`
	case path == "/torrents/mylist" && q.Get("id") == "":
		class, body = "list", `{"success":true,"data":`+a.page(number("offset", 0), number("limit", 1000))+`}`
	case path == "/queued/getqueued":
		class, body = "list", `{"success":true,"data":[]}`
	case strings.HasPrefix(path, "/torrents/info/"):
		id, _ := strconv.Atoi(strings.TrimPrefix(path, "/torrents/info/"))
		class, body = "item", a.row(id)
	case path == "/v4.1/magnet/status":
		class, body = "item", `{"status":"success","data":{"magnets":[`+a.row(number("id", 0))+`]}}`
	case path == "/torrents/mylist":
		class, body = "item", `{"success":true,"data":`+a.row(number("id", 0))+`}`
	case path == "/v4/magnet/files":
		class, body = "item", fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":"%s","files":[{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film"}]}]}}`, sent[strings.LastIndex(sent, "=")+1:])
	case path == "/cloud/status":
		class, body = "item", `{"status":"downloaded"}`
	case strings.HasPrefix(path, "/cloud/explore/"):
		class, body = "item", `[{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"}]`
	case path == "/unrestrict/link":
		class, body = "link", `{"download":"https://cdn.example/film","filesize":2000000000}`
	case path == "/v4/link/unlock":
		class, body = "link", `{"status":"success","data":{"link":"https://cdn.example/film","filesize":2000000000}}`
	case path == "/torrents/requestdl":
		class, body = "link", `{"success":true,"data":"https://cdn.example/film"}`
	case path == "/cache/info":
		class, body = "cache", `[{"cached":true}]`
	case path == "/torrents/checkcached":
		class, body = "cache", fmt.Sprintf(`{"success":true,"data":{"%s":{"name":"Film","size":2000000000,"hash":"%s"}}}`, q.Get("hash"), q.Get("hash"))
	}
	if body == "" {
		code, body = 404, "{}"
	}
	a.seen[class]++
	a.seen["requests"]++
	return &http.Response{Request: r, StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// One hundred and twenty titles are kept at once on an account that holds
// 1,241 other torrents. The account is read once, and once more after a
// restart in the middle, not for each add; only AllDebrid's upload reads it
// every time, and the reconciler does for an add that was cut short after it
// was sent. Two titles in one torrent make one add.
func TestRequestsForManyAdds(t *testing.T) {
	const held, titles = 1241, 120
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud} {
		for _, tc := range []struct {
			restart bool
			share   int // titles in one torrent
		}{{false, 1}, {true, 1}, {false, 2}} {
			t.Run(fmt.Sprintf("%s/restart %t, %d in a torrent", kind, tc.restart, tc.share), func(t *testing.T) {
				restart, adds := tc.restart, titles/tc.share
				ctx := t.Context()
				a := &countedAccount{kind: kind, seen: map[string]int{}, at: time.UnixMilli(1_900_000_000_000)}
				for i := range held {
					a.add(fmt.Sprintf("%040x", 1<<30+i))
				}
				db := store.OpenTest(t)
				if store.DialectOf(db) != store.SQLite {
					t.Skip("the counts do not depend on the database")
				}
				st := keep.NewStore(db, a.now)
				st.SetDatabaseClock(func(context.Context) (time.Time, error) { return a.now(), nil })
				v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
				check(t, err)
				for i := range titles {
					k, err := st.Add(ctx, keep.Keep{TitleKey: core.MovieKey(int64(i + 1)), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"})
					check(t, err)
					_, err = st.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})
					check(t, err)
				}
				const install = "0123456789abcdef0123456789abcdef"
				start := func() runner.Runner {
					svc := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "one", Kind: kind, Enabled: true, APIKey: "test-key-123"}}},
						debrid.Options{DB: db, InstallID: install, Now: a.now, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
							ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: a}, ReadyPolls: 1, PollInterval: time.Millisecond}})
					t.Cleanup(svc.Close)
					check(t, svc.SetKeepAdds(true, kind))
					download := func() bool { return kind != config.DebridTorBox }
					return runner.Runner{Store: st, Enabled: func() bool { return true },
						NewPass: match.Sources{Store: st, Vault: v, InstallID: install, Download: download,
							Title: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
								return &core.Title{Key: key, Type: core.TypeMovie, Title: "Film", Year: 1999}, nil
							},
							Search: func(_ context.Context, title *core.Title, _ string) ([]core.Release, error) {
								i := 0
								for title.Key != core.MovieKey(int64(i+1)) {
									i++
								}
								return []core.Release{{ID: fmt.Sprintf("r%d", i), IndexerID: "idx", Name: "Film.1999.1080p", Size: 2_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: fmt.Sprintf("%040x", i/tc.share+1)}}, nil
							},
							Inventories: svc.KeepInventories, Add: svc.AcquireForKeep, ResumeSelection: svc.ResumeKeepSelection,
							Claim: svc.ReadKeepClaim, RemovalStarted: svc.KeepAdoptionRemovalStarted,
						}.LeaderPass,
						Reconcile: &runner.Reconcile{Credentials: svc.KeepCredentials, Observe: svc.ObserveKeepAccount, RemovalStarted: svc.KeepAdoptionRemovalStarted,
							Evidence: match.ReconcileSources{Configured: svc.KeepAccountConfigured, Observe: svc.ObserveKeepAccount, Lookup: svc.LookupKeepItem, Claim: svc.ReadKeepClaim, Clock: st.DatabaseTime, Download: download, Content: match.Content(v, nil)}.Pass}}
				}
				r, began, turns, open := start(), a.now(), 0, titles
				for ; open > 0 && turns < 2000; turns++ {
					check(t, runner.TurnOnce(ctx, r, "node"))
					var due int64
					check(t, db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(due_at),0) FROM keep_jobs WHERE status<>'done'`).Scan(&open, &due))
					if restart && open <= titles/2 {
						r, restart = start(), false
					}
					if at := time.UnixMilli(due); at.After(a.now()) {
						a.advance(at.Sub(a.now()))
					}
				}
				a.mu.Lock()
				defer a.mu.Unlock()
				b, _ := json.Marshal(a.seen)
				t.Logf("%d of %d titles in %d turns, %s: %s", titles-open, titles, turns, a.at.Sub(began).Round(time.Second), b)
				if open != 0 || a.seen["add"] != adds {
					var out string
					_ = db.QueryRowContext(ctx, `SELECT status||' '||outcome||' '||reason FROM keep_jobs WHERE status<>'done' LIMIT 1`).Scan(&out)
					t.Errorf("%d titles are open (%s), %d adds, want %d", open, out, a.seen["add"], adds)
				}
				most := 7 // whole readings, by their rows
				if kind == config.DebridAllDebrid {
					most += adds
				}
				if a.seen["rows"] > most*(held+titles) || a.seen["requests"] > 7*titles {
					t.Errorf("%d requests, %d rows", a.seen["requests"], a.seen["rows"])
				}
			})
		}
	}
}
