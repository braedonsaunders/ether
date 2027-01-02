package vela

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// Whoever presses on has dropped the start of the channel before. It ends at once and does
// not run first. A connection that only breaks ends nothing: the same key finds its start.
func TestTheNextPressEndsTheStartBefore(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		ends                bool
	}{
		{"another channel", `"channelId":"one"`, `"channelId":"two"`, true},
		{"the same channel", `"channelId":"one"`, `"channelId":"one"`, false},
		{"the next tile", `"channelId":"one","multiview":{"tile":0}`, `"channelId":"two","multiview":{"tile":1}`, false},
		{"a preview", `"channelId":"one"`, `"channelId":"two","guidePreview":true`, false},
		{"a preview, then the channel", `"channelId":"one","guidePreview":true`, `"channelId":"two"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := &instance{ctx: t.Context(), db: store.OpenTest(t), mux: http.NewServeMux(), host: frontend.Host{Identity: identityFake{}}, replays: map[string]*replay{}}
			var err error
			if i.seal, err = encryption(make([]byte, 32)); err != nil {
				t.Fatal(err)
			}
			entered, goOn := make(chan context.Context, 2), make(chan struct{})
			i.route("POST", "/playback", func(w http.ResponseWriter, r *http.Request) {
				entered <- r.Context()
				select {
				case <-r.Context().Done():
					w.WriteHeader(http.StatusServiceUnavailable)
				case <-goOn:
					send(w, http.StatusOK, object{"sessionId": "s"})
				}
			})
			post := func(ctx context.Context, key, target string) *httptest.ResponseRecorder {
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/vela/v0/playback", strings.NewReader(`{"idempotencyKey":"`+key+`",`+target+`}`))
				r.Header.Set("Authorization", "Bearer test")
				r.Header.Set("X-Vela-Device-Id", "device")
				w := httptest.NewRecorder()
				i.serve(w, r)
				return w
			}
			dropped, drop := context.WithCancel(t.Context())
			first := make(chan struct{})
			go func() { defer close(first); post(dropped, "first", tc.first) }()
			before := <-entered
			drop()
			if before.Err() != nil {
				t.Fatal("a broken connection ended the start")
			}
			second := make(chan *httptest.ResponseRecorder, 1)
			go func() { second <- post(t.Context(), "second", tc.second) }()
			now := <-entered
			if ended := before.Err() != nil; ended != tc.ends {
				t.Errorf("ended %t, want %t", ended, tc.ends)
			}
			if now.Err() != nil {
				t.Error("the press itself was ended")
			}
			close(goOn)
			res := <-second
			<-first
			body, _ := io.ReadAll(res.Body)
			if !json.Valid(body) || res.Code != http.StatusOK {
				t.Errorf("%d %s", res.Code, body)
			}
			if len(i.livePresses) != 0 {
				t.Error("a start that is over is still noted")
			}
		})
	}
}

// An app that lost the answer to an earlier press asks for it with the same key. That is no
// new press and ends no start of another channel.
func TestAnOldAnswerEndsNoNewStart(t *testing.T) {
	i := &instance{ctx: t.Context(), db: store.OpenTest(t), mux: http.NewServeMux(), host: frontend.Host{Identity: identityFake{}}, replays: map[string]*replay{}}
	var err error
	if i.seal, err = encryption(make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	entered, goOn := make(chan context.Context, 1), make(chan struct{})
	runs := 0
	i.route("POST", "/playback", func(w http.ResponseWriter, r *http.Request) {
		if runs++; runs == 2 {
			entered <- r.Context()
			<-goOn
		}
		send(w, http.StatusOK, object{"sessionId": "s"})
	})
	post := func(key, channel string) int {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/vela/v0/playback", strings.NewReader(`{"idempotencyKey":"`+key+`","channelId":"`+channel+`"}`))
		r.Header.Set("Authorization", "Bearer test")
		r.Header.Set("X-Vela-Device-Id", "device")
		w := httptest.NewRecorder()
		i.serve(w, r)
		return w.Code
	}
	if code := post("first", "one"); code != http.StatusOK {
		t.Fatal(code)
	}
	second := make(chan int, 1)
	go func() { second <- post("second", "two") }()
	now := <-entered
	if code := post("first", "one"); code != http.StatusOK {
		t.Error("the first answer:", code)
	}
	if now.Err() != nil {
		t.Error("asking for the first answer ended the start of the second channel")
	}
	close(goOn)
	if code := <-second; code != http.StatusOK || runs != 2 {
		t.Error(code, runs)
	}
}

// The later press counts, also when the earlier one had to wait and gets its turn after it.
func TestALatePressEndsNoLaterOne(t *testing.T) {
	i, now := &instance{}, time.Now()
	later, done := i.pressLive(frontend.WithPressed(t.Context(), now.Add(-time.Second)), "device", livePressTarget{ChannelID: "two"})
	defer done()
	late, over := i.pressLive(frontend.WithPressed(t.Context(), now.Add(-time.Minute)), "device", livePressTarget{ChannelID: "one"})
	defer over()
	other, off := i.pressLive(frontend.WithPressed(t.Context(), now.Add(-time.Minute)), "another device", livePressTarget{ChannelID: "one"})
	defer off()
	if later.Err() != nil || late.Err() == nil || other.Err() != nil {
		t.Error(later.Err(), late.Err(), other.Err())
	}
}
