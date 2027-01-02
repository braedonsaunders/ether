package notify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type pushResponseTransport func(*http.Request) (*http.Response, error)

func (f pushResponseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBrowserPushHistoryReportsRejectionAndStopsExpiredDelivery(t *testing.T) {
	const contact = "https://github.com/braedonsaunders/ether/issues"
	t.Setenv(config.PublicURLEnv, "https://media.example.test")
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := newTestService(t)
			sends := 0
			var subject string
			s.opts.Client = &http.Client{Transport: pushResponseTransport(func(r *http.Request) (*http.Response, error) {
				sends++
				auth := strings.TrimPrefix(r.Header.Get("Authorization"), "vapid t=")
				parts := strings.SplitN(auth, ".", 3)
				if len(parts) == 3 {
					claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
					var jwt struct{ Sub string }
					_ = json.Unmarshal(claims, &jwt)
					subject = jwt.Sub
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"reason":"BadJwtToken","endpoint":"https://push.example.test/device-secret"}`))}, nil
			})}
			c := Channel{ID: "browser", Kind: "webpush", Enabled: true, Events: []string{"server.crash"}}
			sub := testViewerPushSubscription(t, "https://push.example.test/device-secret")
			c.SetSubscription(&sub)
			if err := s.Save(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				_, _ = s.DeliverToChannels(t.Context(), []string{c.ID}, Event{Kind: "server.crash", Title: "Test"}, DeliverOptions{})
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
			history := w.Body.String()
			if !strings.Contains(history, fmt.Sprintf("HTTP %d", status)) || !strings.Contains(history, "BadJwtToken") || strings.Contains(history, "device-secret") {
				t.Errorf("delivery history = %s", history)
			}
			if subject != contact {
				t.Errorf("VAPID subject = %q, want %q", subject, contact)
			}
			want := 2
			if status != http.StatusForbidden {
				want = 1
			}
			if sends != want {
				t.Errorf("sent %d requests, want %d", sends, want)
			}
		})
	}
}

func TestViewerPushStopsSendingToAnExpiredEndpoint(t *testing.T) {
	s := newTestService(t)
	testPushGrants(t, s.db)
	now := time.Unix(10000, 0)
	ctx := t.Context()
	sends := 0
	s.viewerPushClient = func() *http.Client {
		return &http.Client{Transport: pushResponseTransport(func(*http.Request) (*http.Response, error) {
			sends++
			return &http.Response{StatusCode: http.StatusGone, Body: http.NoBody}, nil
		})}
	}
	prefs := &ViewerAlerts{DB: s.db, Now: func() time.Time { return now }, Active: func(_ context.Context, id int64) (*core.User, error) {
		return &core.User{ID: id}, nil
	}}
	p := &ViewerPush{Notifications: s, Preferences: prefs, Now: func() time.Time { return now }}
	viewer := &core.User{ID: 1}
	if err := prefs.SetEnabled(ctx, viewer, true); err != nil {
		t.Fatal(err)
	}
	sub := testViewerPushSubscription(t, "https://push.example.test/device-secret")
	if err := p.Register(ctx, viewer, sub, testGrant(viewer.ID)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := p.Deliver(ctx, viewer.ID, id, Event{Title: id, At: now}); err != nil {
			t.Fatal(err)
		}
	}
	if sends != 1 {
		t.Fatalf("sent %d requests after endpoint expired, want 1 total", sends)
	}
}
