package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// slowModel answers with one similar title after a while.
func slowModel(takes time.Duration) *http.Client {
	return &http.Client{Timeout: 2 * time.Minute, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-time.After(takes):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"choices":[{"finish_reason":"stop","message":{"content":"{\"titles\":[{\"title\":\"Arrival\"}]}"}}]}`))}, nil
	})}
}

func TestOwnerTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seconds int
		takes   time.Duration
		ends    time.Duration
		answers bool
	}{
		{"default ends a slow answer", 0, 5 * time.Minute, 2 * time.Minute, false},
		{"longer than the HTTP timeout and a background call", 600, 9 * time.Minute, 9 * time.Minute, true},
		{"longer still ends", 600, 11 * time.Minute, 10 * time.Minute, false},
		{"shorter", 30, time.Minute, 30 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := NewClient(ClientOptions{HTTPClient: slowModel(tc.takes),
					Config: config.LLM{Enabled: true, BaseURL: "http://model.invalid/v1", Model: "m", TimeoutSeconds: tc.seconds}})
				began := time.Now()
				_, err := client.Chat(t.Context(), []Message{{Role: "user", Content: "hi"}}, false)
				if took := time.Since(began); took != tc.ends || (err == nil) != tc.answers || (!tc.answers && !errors.Is(err, context.DeadlineExceeded)) {
					t.Errorf("chat: %v after %v", err, took)
				}

				svc := New(ServiceOptions{Client: client, Catalog: fakeCatalog{byTitle: map[string][]core.Title{
					"arrival": {{Key: core.MovieKey(9), Type: core.TypeMovie, Title: "Arrival"}},
				}}})
				began = time.Now()
				titles, err := svc.MoreLikeThis(t.Context(), &core.Title{Key: core.MovieKey(1), Title: "Starlight"}, 5)
				if took := time.Since(began); took != tc.ends || (len(titles) == 1) != tc.answers {
					t.Errorf("more like this: %v, %v after %v", titles, err, took)
				}
			})
		})
	}
}

func TestOwnerTimeoutChangesWhileRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.LLM{Enabled: true, BaseURL: "http://model.invalid/v1", Model: "m"}
		svc := New(ServiceOptions{Client: NewClient(ClientOptions{Config: cfg, HTTPClient: slowModel(4 * time.Minute)}), Catalog: fakeCatalog{}})
		if _, err := svc.Chat(t.Context(), "", "hi"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("before: %v", err)
		}
		cfg.TimeoutSeconds = 300
		svc.UpdateConfig(cfg)
		if _, err := svc.Chat(t.Context(), "", "hi"); err != nil {
			t.Fatalf("after: %v", err)
		}
	})
}
