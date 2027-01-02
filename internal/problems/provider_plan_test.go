package problems

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/events"
)

func TestProviderPlanAdviceAndSettings(t *testing.T) {
	s, c := newTestService(t, Options{})
	ctx := t.Context()
	report := func(reason string) *Problem {
		t.Helper()
		s.HandleEvent(ctx, envelope(t, events.EventProviderAuthRejected, c.t, map[string]string{
			"providerId": "account+a", "providerName": "Cloud", "kind": config.DebridPremiumize, "reason": reason,
		}))
		page, err := s.List(ctx, Query{})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("list: %+v %v", page, err)
		}
		p, err := s.Get(ctx, page.Items[0].ID)
		if err != nil || len(p.Fixes) == 0 {
			t.Fatalf("problem: %+v %v", p, err)
		}
		if got := p.Fixes[0].Href; got != "/sources/debrid?providerId=account%2Ba" {
			t.Errorf("settings link: %s", got)
		}
		return p
	}
	p := report("plan")
	if !strings.Contains(p.Headline, "plan") || !strings.Contains(p.SummaryText, "Renew") || strings.Contains(p.SummaryText, "key") {
		t.Errorf("plan: %s / %s", p.Headline, p.SummaryText)
	}
	// A playback failure filed under the same account has its own reason.
	play := failed("tv", "Example", "1")
	play.ReasonCode, play.Reason = "provider_sign_in_failed", "Cloud refused the request"
	s.HandleEvent(ctx, envelope(t, events.EventPlaybackSessionFailed, c.t.Add(time.Minute), play))
	if got, err := s.Get(ctx, p.ID); err != nil || got.Affected.Plays == 0 || got.Headline != p.Headline {
		t.Errorf("lost plan advice after playback: %+v %v", got, err)
	}
	c.t = c.t.Add(48 * time.Hour)
	s.resolveQuiet(ctx)
	if s.Summary(ctx).Open == 0 {
		t.Error("silence resolved a plan refusal")
	}
	p = report("")
	if !strings.Contains(p.Headline, "sign-in") || !strings.Contains(p.SummaryText, "key") {
		t.Errorf("key: %s / %s", p.Headline, p.SummaryText)
	}
}

func TestPlanRenewalAfterRestart(t *testing.T) {
	ctx := t.Context()
	s, c := newTestService(t, Options{})
	cfg := config.DebridProvider{ID: "cloud", Name: "Cloud", Kind: config.DebridPremiumize, Enabled: true, APIKey: "example"}
	s.HandleEvent(ctx, envelope(t, events.EventProviderAuthRejected, c.t, events.ProviderAuthRejectedPayload{
		ProviderID: cfg.ID, ProviderName: cfg.Name, Kind: cfg.Kind, Reason: events.ProviderAuthPlan,
	}))
	c.t = c.t.Add(time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cache/check":
			fmt.Fprint(w, `{"status":"success","response":[true]}`)
		case "/account/info":
			fmt.Fprintf(w, `{"status":"success","premium_until":%d}`, c.t.Add(30*24*time.Hour).Unix())
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	bus := events.NewBus(events.BusOptions{})
	defer bus.Close()
	sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventProviderAuthRejected, events.EventProviderServiceRecovered}})
	accounts := debrid.NewService(config.Debrid{Providers: []config.DebridProvider{cfg}}, debrid.Options{
		Now: c.now, Events: bus, ProviderOptions: debrid.ProviderOptions{BaseURL: server.URL, HTTPClient: server.Client()},
	})
	defer accounts.Close()
	if err := s.RestorePlanRefusals(ctx, accounts); err != nil {
		t.Fatal(err)
	}
	if cached, _ := accounts.VerifyCached(ctx, strings.Repeat("a", 40)); !cached {
		t.Fatal("restart paused requests")
	}
	if st := accounts.Stats()[0]; st.AuthReason != events.ProviderAuthPlan || st.BackoffUntil != nil {
		t.Fatalf("restart or cache check lost the open refusal: %s", st.State)
	}
	if err := accounts.Test(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	sub.Unsubscribe()
	for ev := range sub.C() {
		if ev.Type != events.EventProviderServiceRecovered {
			t.Errorf("repeated refusal after restart: %s", ev.Type)
		}
		s.HandleEvent(ctx, ev)
	}
	if s.Summary(ctx).Open != 0 {
		t.Fatal("paid Test left the original problem open")
	}
}
