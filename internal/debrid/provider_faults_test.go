package debrid

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func scriptedOptions(t *testing.T, replies ...string) ProviderOptions {
	t.Helper()
	opts := fastOpts("https://api.example")
	opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if len(replies) == 0 {
			t.Fatalf("unexpected %s", r.URL.Path)
		}
		path, body, _ := strings.Cut(replies[0], " ")
		replies = replies[1:]
		if path != r.URL.Path {
			t.Fatalf("got %s, want %s", r.URL.Path, path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	t.Cleanup(func() {
		if len(replies) != 0 {
			t.Errorf("%d missing requests", len(replies))
		}
	})
	return opts
}

func tbReply(path, data string) string {
	return "/torrents/" + path + " " + `{"success":true,"error":null,"detail":"ok","data":` + data + "}"
}

const readyTBRow = `{"id":77,"download_present":true,"files":[{"id":0,"name":"Movie.mkv","size":1500000000}]}`

func TestTorBoxPlayAnswers(t *testing.T) {
	const receipt = `{"torrent_id":77}`
	for _, tc := range []struct {
		name, create, detail string
		bad                  bool
	}{
		{"objects", receipt, readyTBRow, false},
		{"create list", "[" + receipt + "]", readyTBRow, false},
		{"detail list", receipt, "[" + readyTBRow + "]", false},

		{"wrong id", receipt, strings.Replace(readyTBRow, "77", "78", 1), false},
		{"wrong hash", receipt, strings.Replace(readyTBRow, `"id"`, `"hash":"other","id"`, 1), false},
		{"wrong receipt", `{"torrent_id":77,"hash":"other"}`, readyTBRow, false},
		{"ambiguous receipt", `[{"torrent_id":77,"queued_id":2}]`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				replies := []string{tbReply("createtorrent", tc.create)}
				if tc.detail != "" {
					replies = append(replies, tbReply("mylist", tc.detail))
				}
				p := newTorBox(testKey, scriptedOptions(t, replies...))
				start := time.Now()
				acq, err := p.Acquire(t.Context(), acquireReq(true))
				if tc.bad {
					if !errors.Is(err, ErrTransport) || errors.Is(err, ErrGone) {
						t.Fatalf("want inconclusive, got %v", err)
					}
				} else if err != nil || acq.TorrentID != "77" || time.Since(start) != 0 {
					t.Fatalf("acquired %v, %v after %v", acq, err, time.Since(start))
				}
			})
		})
	}
}

func TestTorBoxDelayedListing(t *testing.T) {
	for _, empty := range []string{"null", "{}", "[]", "[" + readyTBRow + "," + readyTBRow + "]"} {
		t.Run(empty, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newTorBox(testKey, scriptedOptions(t, tbReply("mylist", empty), tbReply("createtorrent", `{"torrent_id":77}`), tbReply("mylist", empty), tbReply("mylist", readyTBRow)))
				req := acquireReq(true)
				req.TorrentID = "77"
				if _, err := p.Acquire(t.Context(), req); !errors.Is(err, ErrGone) {
					t.Errorf("remembered: %v", err)
				}
				start := time.Now()
				got, err := p.Acquire(t.Context(), acquireReq(true))
				if err != nil || got.TorrentID != "77" || time.Since(start) != time.Millisecond {
					t.Fatalf("after add: %v, %v after %v", got, err, time.Since(start))
				}
			})
		})
	}
}

func scriptedService(kind string, p Provider) *Service {
	cfg := config.Debrid{CachedOnly: true, RemoveUncached: true, Providers: []config.DebridProvider{{ID: "account", Kind: kind, APIKey: testKey, Enabled: true}}}
	return NewService(cfg, Options{NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil }})
}

func TestTorBoxPlayState(t *testing.T) {
	for _, tc := range []struct {
		name, state               string
		failed, present, finished bool
	}{
		{"expired", "expired", true, false, true},
		{"expired present", "expired", true, true, true},
		{"error", "error", false, true, true},
		{"error before finish", "error", false, true, false},
		{"missing", "missingFiles", false, true, true},
		{"reported", "reported missing", false, true, true},
		{"failed", "failed (downloading)", true, false, true},
		{"finishing", "completed", false, false, true},
		{"ready", "cached", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := fmt.Sprintf(`{"id":76,"hash":"%s","download_present":%t,"download_finished":%t,"download_state":%q,"files":[]}`, testHash, tc.present, tc.finished, tc.state)
			if tc.present && !tc.failed {
				row = strings.Replace(row, "[]", `[{"id":0,"name":"Movie.mkv","size":1500000000}]`, 1)
			}
			replies := []string{tbReply("mylist", "["+row+"]"), tbReply("mylist", row)}
			want := "76"
			if tc.failed {
				replies = append(replies, tbReply("createtorrent", `{"torrent_id":77}`))
				want = "77"
			}
			if tc.failed || !tc.present {
				replies = append(replies, tbReply("mylist", strings.Replace(readyTBRow, "77", want, 1)))
			}
			replies = append(replies, tbReply("requestdl", `"https://cdn.example/video"`))
			p := newTorBox(testKey, scriptedOptions(t, replies...))
			if id, err := p.Find(t.Context(), testHash); err != nil || (id != "") != (tc.present && !tc.failed) {
				t.Errorf("listed %q, %v", id, err)
			}
			s := scriptedService(config.DebridTorBox, p)
			e := s.entryByID("account")
			req := acquireReq(true)
			got, err := s.acquireOn(t.Context(), e, Payload{InfoHash: testHash, Magnet: req.Magnet, TorrentID: "76"}, req.Choose, false, false)
			if err != nil || got.TorrentID != want || p.findKnown(testHash) != want {
				t.Fatalf("got %q, %v, want %s", got.TorrentID, err, want)
			}
		})
	}
}

// Adding an expired torrent can answer with its old item, which takes a
// moment to change. Play waits for it like for any other new item.
func TestTorBoxExpiredAfterAdd(t *testing.T) {
	expired := tbReply("mylist", `{"id":77,"download_state":"expired","download_finished":true,"files":[]}`)
	create := tbReply("createtorrent", `{"torrent_id":77}`)
	t.Run("returns", func(t *testing.T) {
		p := newTorBox(testKey, scriptedOptions(t, create, expired, expired, tbReply("mylist", readyTBRow)))
		if got, err := p.Acquire(t.Context(), acquireReq(true)); err != nil || got.TorrentID != "77" {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	t.Run("stays", func(t *testing.T) {
		p := newTorBox(testKey, scriptedOptions(t, create, expired, expired, expired))
		if _, err := p.Acquire(t.Context(), acquireReq(true)); pendingTorrent(err) != "77" {
			t.Fatalf("expired item: %v", err)
		}
	})
}

func TestTorBoxFailedBeforeFinish(t *testing.T) {
	row := tbReply("mylist", `{"id":77,"download_state":"failed","download_present":false,"files":[{"id":1,"name":"Film.mkv","size":2000000000}]}`)
	p := newTorBox(testKey, scriptedOptions(t, tbReply("createtorrent", `{"torrent_id":77}`), row, row, row))
	if _, err := p.Acquire(t.Context(), acquireReq(true)); pendingTorrent(err) != "77" {
		t.Fatalf("terminal item: %v", err)
	}
}

func TestAllDebridPlayLinks(t *testing.T) {
	const status = `/v4.1/magnet/status {"status":"success","data":{"magnets":{"id":7,"statusCode":4}}}`
	const full = `[{"n":"Film.mkv","s":1500000000,"l":"https://ad.example/1"}]`
	const sidecar = `[{"n":"Film.mkv","s":1500000000,"l":"https://ad.example/1"},{"n":"info.nfo","s":13},{"n":"folder","e":null},{"n":"empty.mkv","s":0}]`
	const partial = `[{"n":"Pack","e":[{"n":"Film.mkv","s":1500000000,"l":"https://ad.example/1"},{"n":"Other.mkv","s":1600000000}]}]`
	for _, tc := range []struct {
		name, first, last, want string
		polls                   int
		added                   bool
	}{
		{"sidecar", sidecar, sidecar, "Film.mkv", 1, false},
		{"ready", full, full, "Film.mkv", 1, false},
		{"empty then ready", "[]", full, "Film.mkv", 2, false},
		{"missing then ready", partial, full, "Film.mkv", 2, true},
		{"empty", "[]", "[]", "", 3, false},
		{"still changing", "[]", partial, "Pack/Film.mkv", 3, true},
		{"no link", `[{"n":"Film.mkv","s":12000}]`, `[{"n":"Film.mkv","s":12000}]`, "", 3, false},
		{"linked choice", partial, partial, "Pack/Film.mkv", 1, false},
		{"largest unlinked", partial, partial, "Pack/Film.mkv", 1, false},
		{"new stable pack", partial, partial, "Pack/Film.mkv", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				replies := []string{status}
				if tc.added {
					replies = []string{
						`/v4.1/magnet/status {"status":"success","data":{"magnets":[]}}`,
						`/v4/magnet/upload {"status":"success","data":{"magnets":[{"id":7,"ready":true}]}}`,
					}
				}
				for i := range tc.polls {
					files := tc.last
					if i == 0 {
						files = tc.first
					}
					replies = append(replies, `/v4/magnet/files {"status":"success","data":{"magnets":[{"id":7,"files":`+files+`}]}}`)
				}
				p := newAllDebrid(testKey, scriptedOptions(t, replies...))
				req := acquireReq(true)
				if !tc.added {
					req.TorrentID = "7"
				}
				if tc.name == "linked choice" {
					req.Choose = sameFile(Payload{Path: tc.want, Size: 1500000000})
				}
				start := time.Now()
				got, err := p.Acquire(t.Context(), req)
				if tc.want == "" {
					if pendingTorrent(err) != "7" {
						t.Fatalf("want pending, got %v, %v", got, err)
					}
				} else if err != nil || got.File.Path != tc.want || got.File.Link == "" {
					t.Fatalf("got %v, %v", got, err)
				}
				a := p.pace.answer(t.Context(), answerKey{hash: testHash}, time.Now())
				if (a.verdict == answerCached) != (tc.last == full || tc.last == sidecar) || len(a.files) > 1 || tc.last == partial && len(a.files) != 0 {
					t.Fatalf("remembered %+v", a)
				}
				if elapsed := time.Since(start); elapsed != time.Duration(tc.polls-1)*time.Millisecond {
					t.Fatalf("waited %v", elapsed)
				}
			})
		})
	}
}

func TestAllDebridPartialVault(t *testing.T) {
	const files = `/v4/magnet/files {"status":"success","data":{"magnets":[{"id":7,"files":[{"n":"Film.mkv","s":1500000000,"l":"https://ad.example/1"},{"n":"Other.mkv","s":1400000000}]}]}}`
	opts := scriptedOptions(t, `/v4.1/magnet/status {"status":"success","data":{"magnets":{"id":7,"statusCode":4}}}`, files, `/v4/link/unlock {"status":"success","data":{"link":"https://cdn.example/movie","filesize":1500000000}}`)
	opts.ReadyPolls = 2
	p := newAllDebrid(testKey, opts)
	svc := scriptedService(p.Kind(), p)
	svc.SetVault(&slowVault{})
	trials := NewPlaybackTrials(nil)
	ctx := trials.Context(t.Context())
	p.pace.writeAnswer(ctx, answerKey{hash: testHash}, learnedAnswer{verdict: answerPending, torrentID: "7"}, time.Now())
	if _, err := svc.Acquire(ctx, torrentRelease("partial")); err != nil {
		t.Fatal(err)
	}
	if trials.writes[testHash]["files"] != nil {
		t.Fatal("partial inventory staged for vault")
	}
}
