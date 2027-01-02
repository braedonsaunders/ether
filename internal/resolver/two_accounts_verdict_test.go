package resolver

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/vault"
)

type postedIndexer struct {
	*fakeIndexer
	nzb []byte
}

func (f postedIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) { return f.nzb, nil }

type nothingCached struct{}

func (nothingCached) Get(string, int) ([]byte, bool) { return nil, false }
func (nothingCached) Put(string, int, []byte) error  { return nil }
func (nothingCached) Pin(string, string) error       { return nil }
func (nothingCached) Unpin(string, string) error     { return nil }
func (nothingCached) Usage() (int64, int64)          { return 0, 0 }

// The first account lacks articles of a kept copy. Only when the second says the same
// may the record be marked dead: that mark holds until the accounts change.
func TestOnlyEveryAccountTogetherCanMarkAKeptCopyDead(t *testing.T) {
	drop := func(string, string) nntptest.Fault { return nntptest.Fault{Drop: true} }
	refuse := func(cmd, _ string) nntptest.Fault {
		if cmd == "STAT" || cmd == "BODY" {
			return nntptest.Fault{Code: 400, Text: "too many connections"}
		}
		return nntptest.Fault{}
	}
	for _, second := range []struct {
		name   string
		fault  nntptest.FaultFunc
		pause  bool
		denies bool
		hangs  bool
	}{
		{name: "denies them too", denies: true},
		{name: "is down", fault: drop},
		{name: "refuses", fault: refuse},
		{name: "is in its pause", fault: drop, pause: true},
		{name: "hangs past the check", hangs: true},
	} {
		for _, missing := range []string{"every third", "all"} {
			for _, way := range []string{"picked", "opened"} {
				t.Run(strings.Join([]string{second.name, missing, way}, "/"), func(t *testing.T) {
					run := newScopeRun(t, "sqlite")
					ctx := t.Context()
					payload := make([]byte, 96<<10)
					r := rand.NewChaCha8([32]byte{1})
					_, _ = r.Read(payload)
					files := map[string][]byte{"Movie.2020.1080p.WEB-DL.x264-GRP.mkv": payload}
					servers := []*nntptest.Server{nntptest.Start(t, nntptest.Options{}), nntptest.Start(t, nntptest.Options{})}
					post, err := servers[0].Post(files, 2<<10, nntptest.PostOptions{})
					if err != nil {
						t.Fatal(err)
					}
					if _, err := servers[1].Post(files, 2<<10, nntptest.PostOptions{}); err != nil {
						t.Fatal(err)
					}
					var gone []string
					for i, seg := range post.Files[0].Segments {
						if missing == "all" || i%3 == 0 {
							gone = append(gone, seg.MessageID)
						}
					}
					answer := make(chan struct{})
					t.Cleanup(func() { close(answer) }) // before the servers close
					if second.hangs {
						second.fault = func(cmd, _ string) nntptest.Fault {
							if cmd == "STAT" || cmd == "BODY" {
								<-answer
							}
							return nntptest.Fault{}
						}
					}
					servers[0].SetMissing(true, gone...)
					servers[1].SetMissing(second.denies, gone...)
					servers[1].SetFault(second.fault)

					accounts := []config.UsenetProvider{servers[0].Provider("first", 4), servers[1].Provider("second", 4)}
					fetcher := usenet.New(accounts, usenet.Options{MinIdle: -1, Retries: -1, FailThreshold: 1, BackoffMin: time.Hour, BackoffMax: time.Hour})
					t.Cleanup(func() { _ = fetcher.Close() })
					if second.pause {
						_, _ = fetcher.Stat(ctx, gone[0])
					}
					engine := stream.New(fetcher, nothingCached{}, stream.Options{}, nil)
					t.Cleanup(func() { _ = engine.Close() })

					copied := rel("idx1-kept", "Movie.2020.1080p.WEB-DL.x264-GRP", int64(len(payload)))
					copied.IndexerID, copied.Protocol = "idx1", core.ProtocolUsenet
					key, err := run.lib.Put(ctx, vault.PutRequest{NZB: post.NZB, Release: copied})
					if err != nil {
						t.Fatal(err)
					}
					service := func(f *usenet.Fetcher, e *stream.Engine) *Service {
						s := New(postedIndexer{&fakeIndexer{releases: []core.Release{copied}}, post.NZB}, e, run.db, testCfg(),
							Options{Vault: run.lib, Verifier: f, ProviderScope: func() (string, bool) { return "S1", false }})
						t.Cleanup(func() { _ = s.Close() })
						return s
					}
					title := &core.Title{Key: core.MovieKey(9020), Type: core.TypeMovie, Title: "Movie", Year: 2020, Runtime: 2 * time.Hour}
					check := func(s *Service, limit time.Duration) error {
						ctx := core.WithExplicitPlay(ctx)
						if limit > 0 {
							var cancel context.CancelFunc
							ctx, cancel = context.WithTimeout(ctx, limit)
							defer cancel()
						}
						if way == "opened" {
							return s.VerifyPlaybackResolution(ctx, &core.Resolution{Title: title.Key, Release: copied, NZB: post.NZB})
						}
						v := s.validateOne(ctx, copied)
						if !v.healthy {
							s.recordFailedValidation(ctx, copied, v)
						}
						return v.err
					}
					limit := time.Duration(0)
					if second.hangs {
						limit = 300 * time.Millisecond
					}
					checked := service(fetcher, engine)
					err = check(checked, limit)
					if err == nil {
						t.Fatal("the check passed")
					}
					// A check made while a title opens writes its verdict down behind it.
					_ = checked.Close()
					if got := run.state(key); (got == "2/S1") != second.denies || strings.HasPrefix(got, "2/") != second.denies {
						t.Fatalf("the kept record says %s after: %v", got, err)
					}
					if second.denies {
						return
					}
					servers[1].SetFault(nil)
					servers[1].SetMissing(false, gone...)
					back := usenet.New(accounts, usenet.Options{MinIdle: -1})
					t.Cleanup(func() { _ = back.Close() })
					engine = stream.New(back, nothingCached{}, stream.Options{}, nil)
					t.Cleanup(func() { _ = engine.Close() })
					if err := check(service(back, engine), 0); err != nil {
						t.Fatalf("the second account answers and the copy still fails: %v", err)
					}
				})
			}
		}
	}
}
