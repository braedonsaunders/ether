package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

func TestPlanAndKeyRefusals(t *testing.T) {
	for _, err := range []error{
		(&realDebrid{}).classify(403, rdError{ErrorCode: 20}),
		adError(403, "MAGNET_MUST_BE_PREMIUM", ""),
		adError(403, "FREE_TRIAL_LIMIT_REACHED", ""),
		dlClassify(403, dlEnvelope{Error: "notFreeHost"}),
		ocClassify(200, ocError{NotAvailable: "cloud"}),
		(&torBox{}).classify(403, tbEnvelope{Detail: "Not available on your plan"}),
	} {
		if !errors.Is(err, errPlan) || !errors.Is(err, ErrAuth) || strings.Contains(err.Error(), ErrAuth.Error()) {
			t.Errorf("expected a plan refusal: %v", err)
		}
	}
	for _, err := range []error{
		(&realDebrid{}).classify(403, rdError{ErrorCode: 8}),
		adError(403, "AUTH_BAD_APIKEY", ""),
		dlClassify(403, dlEnvelope{Error: "expired_token"}),
		ocClassify(200, ocError{Error: "NOAUTH"}),
		(&torBox{}).classify(403, tbEnvelope{Error: "NO_AUTH"}),
	} {
		if errors.Is(err, errPlan) || !errors.Is(err, ErrAuth) {
			t.Errorf("expected a credential refusal: %v", err)
		}
	}
}

func TestHeldItemDoesNotProvePlanAccess(t *testing.T) {
	p := adServer(t, &fakeAD{held: []fakeADMagnet{{777, 4}}})
	// The upload checks the list first and can finish without sending an add.
	acq, err := p.Acquire(t.Context(), acquireReq(true))
	if err != nil || acq.Added || acq.TorrentID != "777" {
		t.Fatalf("held item: %+v %v", acq, err)
	}
	if p.pace.planAccess.Load() != 0 {
		t.Fatal("reading the list was counted as a paid request")
	}
}

func TestPlanRefusalNeedsPaidRequestToRecover(t *testing.T) {
	var renewed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents/checkcached":
			fmt.Fprint(w, `{"success":true,"data":{}}`)
		case "/torrents/requestdl":
			if renewed.Load() {
				fmt.Fprint(w, `{"success":true,"data":"https://media.example/file"}`)
				return
			}
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"success":false,"error":"PLAN_REQUIRED","detail":"Upgrade needed"}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	bus := events.NewBus(events.BusOptions{})
	defer bus.Close()
	sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventProviderAuthRejected, events.EventProviderServiceRecovered}})
	now := time.Unix(1700000000, 0)
	opts := fastOpts(server.URL)
	opts.Now = func() time.Time { return now }
	p := newTorBox(testKey, opts)
	cfg := config.DebridProvider{ID: "cloud", Kind: p.Kind(), Enabled: true, APIKey: testKey}
	s := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{
		Events: bus, Now: opts.Now,
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil },
	})
	e := s.active()[0]
	link := func() error {
		_, err := p.Link(t.Context(), Handle{TorrentID: "2", FileID: "1"})
		s.observe(e, err)
		return err
	}
	for range 3 {
		if err := link(); !errors.Is(err, ErrAuth) {
			t.Fatal(err)
		}
		now = now.Add(authBackoff + time.Second)
		if err := e.blocked(now); err != nil {
			t.Fatalf("cannot retry: %v", err)
		}
		s.CheckCached(t.Context(), []string{testHash})
		s.observe(e, core.ErrNotCached)
		s.observe(e, nil) // an item found locally
		if st := s.Stats()[0]; st.State != "auth_failed" || st.AuthReason != events.ProviderAuthPlan || st.BackoffUntil != nil {
			t.Errorf("a cache answer cleared a refused plan")
		}
	}
	renewed.Store(true)
	if err := link(); err != nil || e.state != "" {
		t.Fatalf("link after renewal: state=%q err=%v", e.state, err)
	}
	sub.Unsubscribe()
	var changes []string
	for ev := range sub.C() {
		if ev.Type == events.EventProviderAuthRejected {
			p, err := events.DecodePayload[events.ProviderAuthRejectedPayload](ev)
			if err != nil || p.Reason != events.ProviderAuthPlan {
				t.Fatalf("missing plan reason: %+v, %v", p, err)
			}
		}
		changes = append(changes, ev.Type)
	}
	if len(changes) != 2 || changes[0] != events.EventProviderAuthRejected || changes[1] != events.EventProviderServiceRecovered {
		t.Fatalf("want one outage followed by one recovery, got %v", changes)
	}
}

// The saved account can prove renewal while playback is still paused. A
// successful account lookup on a free plan or an unsaved key cannot.
func TestPaidAccountTestEndsPlanPause(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cfg := config.DebridProvider{ID: "account", Kind: config.DebridPremiumize, APIKey: testKey, Enabled: true}
	account := &quotaFakeProvider{}
	s := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{
		Now:         func() time.Time { return now },
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return account, nil },
	})
	e := s.active()[0]
	s.observe(e, errPlan)
	if err := s.Test(t.Context(), cfg); err == nil || !errors.Is(e.blocked(now), errPlan) {
		t.Fatalf("free account: %v, state %q", err, e.state)
	}
	account.acc.Premium = true
	draft := cfg
	draft.APIKey = "draft"
	if err := s.Test(t.Context(), draft); err != nil || !errors.Is(e.blocked(now), errPlan) {
		t.Fatalf("another key: %v, state %q", err, e.state)
	}
	if err := s.Test(t.Context(), cfg); err != nil || e.blocked(now) != nil || s.Stats()[0].State != "ok" {
		t.Fatalf("renewed account still paused: %v, state %q", err, e.state)
	}
}

func TestPlanRefusalReplacedByKeyRefusal(t *testing.T) {
	bus := events.NewBus(events.BusOptions{})
	defer bus.Close()
	sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventProviderAuthRejected, events.EventProviderServiceRecovered}})
	cfg := config.DebridProvider{ID: "account", Kind: config.DebridPremiumize, Enabled: true, APIKey: testKey}
	account := &quotaFakeProvider{callErr: ErrAuth}
	s := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{
		Events:      bus,
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return account, nil },
	})
	defer s.Close()
	s.observe(s.active()[0], errPlan)
	if err := s.Test(t.Context(), cfg); err == nil || s.Stats()[0].AuthReason != "" {
		t.Errorf("bad key did not replace plan advice: %v", err)
	}
	sub.Unsubscribe()
	var reasons []string
	for ev := range sub.C() {
		p, err := events.DecodePayload[events.ProviderAuthRejectedPayload](ev)
		if err != nil || ev.Type != events.EventProviderAuthRejected {
			t.Fatalf("unexpected event %s: %v", ev.Type, err)
		}
		reasons = append(reasons, p.Reason)
	}
	if len(reasons) != 2 || reasons[0] != events.ProviderAuthPlan || reasons[1] != "" {
		t.Fatalf("expected plan then key refusal, got %q", reasons)
	}
}

func TestPlanRefusalSurvivesAccountChange(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := config.DebridProvider{ID: "account", Kind: config.DebridPremiumize, Enabled: enabled, APIKey: testKey}
		account := &quotaFakeProvider{acc: Account{Premium: true}}
		s := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{
			NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return account, nil },
		})
		defer s.Close()
		s.RestorePlanRefusal(cfg.ID, cfg.Kind, s.now())
		if enabled {
			cfg.APIKey = "replacement"
		}
		cfg.Enabled = true
		s.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{cfg}})
		if st := s.Stats()[0]; st.AuthReason != events.ProviderAuthPlan || st.BackoffUntil != nil {
			t.Errorf("lost problem on account change (was enabled %v): %s", enabled, st.State)
		}
		if err := s.Test(t.Context(), cfg); err != nil || s.Stats()[0].State != "ok" {
			t.Errorf("paid Test did not clear restored plan: %v", err)
		}
	}
}

func TestPlanProofNeedsFreshDownloadURL(t *testing.T) {
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"success":true,"data":""}`)
	}))
	defer empty.Close()
	list := httptest.NewServer((&fakeDL{cached: true, torrents: map[string]bool{"T9": true}}).handler(t))
	defer list.Close()
	files := httptest.NewServer((&fakeOC{cached: true}).handler(t))
	defer files.Close()
	rd := newRealDebrid(testKey, fastOpts(empty.URL))
	tb := newTorBox(testKey, fastOpts(empty.URL))
	dl := newDebridLink(testKey, fastOpts(list.URL))
	oc := newOffcloud(testKey, fastOpts(files.URL))
	for _, tc := range []struct {
		p      Provider
		pace   *accountPacer
		handle Handle
		ok     bool
	}{
		{rd, rd.pace, Handle{Link: "https://example.org/file"}, false},
		{tb, tb.api, Handle{TorrentID: "2", FileID: "1"}, false},
		{dl, dl.pace, Handle{TorrentID: "T9", FileID: "T9-2"}, true},
		{oc, oc.api, Handle{TorrentID: "R1", FileID: "f2"}, true},
	} {
		link, err := tc.p.Link(t.Context(), tc.handle)
		if (err == nil && link.URL != "") != tc.ok || (tc.pace.planAccess.Load() != 0) != tc.ok {
			t.Errorf("%s: valid link %t, access=%d err=%v", tc.p.Kind(), link.URL != "", tc.pace.planAccess.Load(), err)
		}
	}
}

func TestPaidTestOnDisabledAccount(t *testing.T) {
	cfg := config.DebridProvider{ID: "account", Kind: config.DebridPremiumize, APIKey: testKey}
	s := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) {
			return &quotaFakeProvider{acc: Account{Premium: true}}, nil
		},
	})
	defer s.Close()
	s.RestorePlanRefusal(cfg.ID, cfg.Kind, s.now())
	if err := s.Test(t.Context(), cfg); err != nil || s.Enabled() {
		t.Fatalf("disabled Test: %v, enabled=%v", err, s.Enabled())
	}
	cfg.Enabled = true
	s.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{cfg}})
	if st := s.Stats()[0]; st.State != "ok" {
		t.Fatalf("paid Test left disabled account in %s", st.State)
	}
}

type planTestProvider struct {
	Provider
	beforeReply func()
}

func (p *planTestProvider) Account(context.Context) (Account, error) {
	p.beforeReply()
	return Account{Premium: true}, nil
}

func TestPaidTestCannotClearReplacementKey(t *testing.T) {
	bus := events.NewBus(events.BusOptions{})
	defer bus.Close()
	sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventProviderServiceRecovered}})
	cfg := config.DebridProvider{ID: "account", Kind: config.DebridPremiumize, Enabled: true, APIKey: testKey}
	p := &planTestProvider{}
	s := NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, Options{
		Events:      bus,
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil },
	})
	defer s.Close()
	s.RestorePlanRefusal(cfg.ID, cfg.Kind, s.now())
	p.beforeReply = func() {
		cfg.APIKey = "replacement"
		s.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{cfg}})
	}
	if err := s.Test(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	sub.Unsubscribe()
	for range sub.C() {
		t.Error("the old key announced recovery for the replacement")
	}
	if st := s.Stats()[0]; st.AuthReason != events.ProviderAuthPlan {
		t.Errorf("the old key cleared the open problem")
	}
}

func TestBareRefusalsReplacePlanAdvice(t *testing.T) {
	now := time.Unix(1700000000, 0)
	e := newEntry(config.DebridProvider{ID: "account"}, 1)
	e.observe(now, errPlan)
	now = now.Add(authBackoff)
	for range bareForbiddenLimit - 1 {
		if e.observe(now, errBareForbidden) != nil || e.authReason != events.ProviderAuthPlan {
			t.Fatal("a single file refusal changed the advice")
		}
	}
	ev, prev, _ := e.observeTransition(now, errBareForbidden, false)
	if ev == nil || ev.State != "auth_failed" || ev.Reason != "" || prev == ev.State || e.authReason != "" {
		t.Fatalf("no key refusal after repeated 403 answers: %+v, previous %q", ev, prev)
	}
}
