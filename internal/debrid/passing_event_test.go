package debrid

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPassingOffcloudIPBlockDoesNotCondemnPack(t *testing.T) {
	ctx := context.Background()
	p := &accountPacer{}
	at := time.Unix(1000, 0)
	now := func() time.Time { return at }
	req := AcquireRequest{InfoHash: "0123456789012345678901234567890123456789", CachedOnly: true}
	_, err := p.acquireLocked(ctx, req, now, func(context.Context, AcquireRequest) (*Acquired, error) {
		return nil, ocClassify(403, ocError{Error: "Your IP address is temporarily blocked"})
	})
	if err == nil {
		t.Fatal("expected the first request to fail")
	}
	at = at.Add(6 * 24 * time.Hour)
	asked := false
	_, err = p.acquireLocked(ctx, req, now, func(context.Context, AcquireRequest) (*Acquired, error) {
		asked = true
		return nil, context.Canceled
	})
	if !asked {
		t.Fatalf("six days later provider not asked: %v", err)
	}
}

// A blocked verdict an older release stored for Offcloud carries no
// evidence (a generic "blocked" could have been an IP block): it is let
// go and the provider is asked again, instead of refusing the hash for
// the rest of its seven days.
func TestPassingStoredOffcloudBlockedAnswerIsLetGo(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Unix(1_700_000_000, 0)
	hash := "0123456789012345678901234567890123456789"
	if _, err := db.ExecContext(ctx, `INSERT INTO debrid_answers (account, info_hash, file_key, verdict, torrent_id, files, expires_at, retry_after) VALUES (?, ?, '', ?, '', 'null', ?, 0)`,
		"acct", hash, answerBlockedHash, now.Add(6*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	p := &accountPacer{identity: "acct", kind: config.DebridOffcloud, now: func() time.Time { return now }, answers: &answerStore{db: db}}
	asked := false
	_, _ = p.acquireLocked(ctx, AcquireRequest{InfoHash: hash, CachedOnly: true}, func() time.Time { return now },
		func(context.Context, AcquireRequest) (*Acquired, error) {
			asked = true
			return nil, context.Canceled
		})
	if !asked {
		t.Fatal("stored blocked verdict answered without asking the provider")
	}
	// Fresh explicit evidence is remembered in memory, not written back
	// as a new unattributed stored row for the next reader to inherit.
	other := "1123456789012345678901234567890123456789"
	p.writeAnswer(ctx, answerKey{hash: other}, learnedAnswer{verdict: answerBlockedHash}, now)
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM debrid_answers WHERE info_hash=?`, other).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("offcloud blocked answers stored again: %d rows, %v", rows, err)
	}
	if got := p.answer(ctx, answerKey{hash: other}, now); got.verdict != answerBlockedHash {
		t.Fatalf("fresh explicit block not remembered in memory: %q", got.verdict)
	}
}

// Real-Debrid traffic exhaustion and IP refusal are not a rejected key:
// neither may read "key was rejected", nor pause the account as an auth
// failure.
func TestPassingRealDebridTrafficAndIPAreNotAuthFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"IP address not allowed", 22},
		{"traffic exhausted", 23},
		{"fair-usage limit", 36},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (&realDebrid{}).classify(403, rdError{Error: tc.name, ErrorCode: tc.code})
			if errors.Is(err, ErrAuth) {
				t.Fatalf("%s classified as auth failure: %v", tc.name, err)
			}
			e := &entry{}
			e.cfg.Store(&config.DebridProvider{ID: "realdebrid"})
			now := time.Unix(1000, 0)
			e.observe(now, err)
			if got := e.blocked(now.Add(14 * time.Minute)); got != nil {
				t.Fatalf("%s still pausing the account at 14m: %v", tc.name, got)
			}
		})
	}
	// Code 20 (premium account only) stays with the account: a free
	// account can play nothing there, so the pause is right, and the
	// provider's own words are the ones shown.
	err := (&realDebrid{}).classify(403, rdError{Error: "not available on this account", ErrorCode: 20})
	if !errors.Is(err, ErrAuth) || !strings.Contains(err.Error(), "not available on this account") {
		t.Fatalf("code 20 = %v, want an account pause in the provider's words", err)
	}
}

// A provider that answers a wrong key with a bare 403 on everything is
// still recognised: after a few unexplained 403s with no good answer the
// account pauses as refused, so an hour of asking stays a handful of
// requests. One refused file followed by a good answer pauses nothing.
func TestPassingBareForbiddenStreakPausesOnlyWithoutAGoodAnswer(t *testing.T) {
	bare := statusError("provider", http.StatusForbidden, "Forbidden")
	if !errors.Is(bare, errBareForbidden) || errors.Is(bare, ErrAuth) {
		t.Fatalf("bare 403 classified as %v, want a non-auth non-answer", bare)
	}
	// Generic authorization wording proves no more about the key: it
	// counts as a bare 403, so once is no pause.
	notAuthorizedFile := statusError("provider", http.StatusForbidden, "not authorized to download this file")
	if !errors.Is(notAuthorizedFile, errBareForbidden) || errors.Is(notAuthorizedFile, ErrAuth) {
		t.Fatalf("not-authorized file 403 classified as %v, want bare", notAuthorizedFile)
	}
	newEntry := func() *entry {
		e := &entry{}
		e.cfg.Store(&config.DebridProvider{ID: "bare403"})
		return e
	}
	now := time.Unix(1000, 0)

	one := newEntry()
	one.observe(now, notAuthorizedFile)
	if got := one.blocked(now); got != nil {
		t.Fatalf("one not-authorized file refusal paused the account: %v", got)
	}
	one.observe(now, nil) // the next file is fine
	one.observe(now, bare)
	one.observe(now, bare)
	if got := one.blocked(now.Add(14 * time.Minute)); got != nil {
		t.Fatalf("one refused file then a good answer still pausing: %v", got)
	}

	all := newEntry()
	asks := 0
	for minute := 0; minute <= 60; minute++ {
		at := now.Add(time.Duration(minute) * time.Minute)
		if all.blocked(at) != nil {
			continue // paused: nothing is asked
		}
		asks++
		all.observe(at, bare)
	}
	if asks > 16 {
		t.Fatalf("wrong key asked %d times in an hour, want a handful", asks)
	}
	if got := all.blocked(now.Add(60 * time.Minute)); !errors.Is(got, ErrAuth) {
		t.Fatalf("wrong key not shown as refused after bare 403s: %v", got)
	}
	if all.state != "auth_failed" {
		t.Fatalf("owner does not see the account as refused: state %q", all.state)
	}
}

// Where the account itself is asked, a bare 403 already means the key.
func TestPassingBareForbiddenOnAccountTestMeansTheKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	pc := config.DebridProvider{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}
	svc := NewService(config.Debrid{Providers: []config.DebridProvider{pc}}, Options{ProviderOptions: fastOpts(srv.URL)})
	defer svc.Close()
	err := svc.Test(context.Background(), pc)
	if err == nil || !strings.Contains(err.Error(), "rejected the API key") {
		t.Fatalf("account test with bare 403 = %v, want the key to be named", err)
	}
}

func TestPassingFileRefusalDoesNotDisableDebridAccount(t *testing.T) {
	const msg = "Access to this file is forbidden"
	for name, err := range map[string]error{
		"RealDebrid": (&realDebrid{}).classify(403, rdError{Error: msg}),
		"AllDebrid":  adError(403, "", msg),
		"DebridLink": dlClassify(403, dlEnvelope{Desc: msg}),
		"Offcloud":   ocClassify(403, ocError{Error: msg}),
		"TorBox":     (&torBox{}).classify(403, tbEnvelope{Detail: msg}),
		"Torrin":     torrinStatusError(403, msg),
	} {
		t.Run(name, func(t *testing.T) {
			e := &entry{}
			e.cfg.Store(&config.DebridProvider{ID: name})
			now := time.Unix(1000, 0)
			// Even repeated, an explicitly file-worded refusal must
			// never count toward a bare-403 streak.
			for range 3 {
				e.observe(now, err)
			}
			if got := e.blocked(now.Add(14 * time.Minute)); got != nil {
				t.Fatalf("unrelated request still blocked: %v", got)
			}
		})
	}
}

// byte_cap_per_month null means no limit, so it withdraws a remembered
// quota refusal just as an under-cap allowance does.
func TestPassingDebridgeNullByteCapWithdrawsQuota(t *testing.T) {
	now := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	streams := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := 200, `{"byte_cap_per_month":null,"limit_used":1,"byo_upstreams":[{"enabled":true}]}`
		if r.URL.Path == "/v1/streams" {
			streams++
			if streams == 1 {
				status, body = 403, `{"error":"quota_exceeded"}`
			} else {
				body = "{}"
			}
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	p := newDebridge(testKey, ProviderOptions{BaseURL: "https://provider.invalid", Now: func() time.Time { return now }, HTTPClient: client, paces: &accountPaces{}})
	ctx := context.Background()
	play := func() error { return p.do(ctx, client, http.MethodPost, "/v1/streams", nil, &struct{}{}) }
	if err := play(); !errors.Is(err, errDebridgeQuota) {
		t.Fatalf("expected quota, got %v", err)
	}
	if a, err := p.Account(ctx); err != nil || !a.Premium {
		t.Fatalf("unlimited account did not recover: %+v %v", a, err)
	}
	if err := play(); err != nil {
		t.Fatalf("null byte cap ignored, stream requests %d: %v", streams, err)
	}
}

func TestPassingDebridgeQuotaWithdrawnByAccount(t *testing.T) {
	now := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	streams := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := 200, `{"byte_cap_per_month":1000,"limit_used":0.2,"byo_upstreams":[{"enabled":true}]}`
		if r.URL.Path == "/v1/streams" {
			streams++
			if streams == 1 {
				status, body = 403, `{"error":"quota_exceeded"}`
			} else {
				body = "{}"
			}
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	p := newDebridge(testKey, ProviderOptions{BaseURL: "https://provider.invalid", Now: func() time.Time { return now }, HTTPClient: client, paces: &accountPaces{}})
	ctx := context.Background()
	play := func() error { return p.do(ctx, client, http.MethodPost, "/v1/streams", nil, &struct{}{}) }
	if err := play(); !errors.Is(err, errDebridgeQuota) {
		t.Fatalf("expected quota, got %v", err)
	}
	now = now.Add(20 * 24 * time.Hour)
	if a, err := p.Account(ctx); err != nil || !a.Premium {
		t.Fatalf("account did not recover: %+v %v", a, err)
	}
	if err := play(); err != nil {
		t.Fatalf("renewed quota ignored after 20 days, stream requests %d: %v", streams, err)
	}
}

func TestPassingOffcloudAuthorizationScope(t *testing.T) {
	const refusal = "not authorized to download this file"
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name    string
		status  int
		message string
		pause   bool
	}{
		{"file403", http.StatusForbidden, refusal, false},
		{"file200", http.StatusOK, refusal, false},
		{"unauthorized403", http.StatusForbidden, "Unauthorized", false},
		{"unauthorized200", http.StatusOK, "Unauthorized", false},
		{"noauth", http.StatusOK, "NOAUTH", true},
		{"401", http.StatusUnauthorized, refusal, true},
		{"key", http.StatusForbidden, "Invalid API key", true},
		{"login", http.StatusOK, "Please log in", true},
		{"premium", http.StatusOK, "Premium required", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &entry{}
			e.cfg.Store(&config.DebridProvider{ID: "offcloud"})
			err := ocClassify(tc.status, ocError{Error: tc.message})
			want := errBareForbidden
			if tc.pause {
				want = ErrAuth
			}
			if !errors.Is(err, want) {
				t.Errorf("classified %q as %v, want %v", tc.message, err, want)
			}
			e.observe(now, err)
			if got := e.blocked(now); (got != nil) != tc.pause {
				t.Errorf("after one reply blocked = %v, want pause = %t", got, tc.pause)
			}
		})
	}
}
