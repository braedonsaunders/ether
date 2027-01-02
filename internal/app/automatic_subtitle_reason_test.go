package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

func TestAutomaticSubtitleReasonNamesTheFailure(t *testing.T) {
	request := &url.Error{Op: "Get", URL: "https://api.example.test/search?api_key=hidden-key&film_name=A+Film", Err: errors.New("connection refused")}
	for _, tc := range []struct {
		name   string
		err    error
		want   string
		failed bool
	}{
		{"provider", errors.New("SubSource rejected the API key"), "SubSource rejected the API key", true},
		{"quota", fmt.Errorf("download: %w", subtitles.ErrQuota), "download: opensubtitles: download quota exhausted", true},
		{"timeout", context.DeadlineExceeded, "it took longer than 45 seconds", true},
		{"request", fmt.Errorf("search: %w", request), "api.example.test: connection refused", true},
		{"moved on", core.ErrSourceChanged, "the player changed its copy or subtitle choice", false},
		{"failure before moving on", errors.Join(errors.New("subdl search: HTTP 503"), core.ErrSourceChanged), "subdl search: HTTP 503", true},
		{"same failure twice", errors.Join(errors.New("subdl search: HTTP 503"), errors.New("subdl search: HTTP 503")), "subdl search: HTTP 503", true},
		{"lines", errors.New("first\n  second"), "first second", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, failed := automaticSubtitleReason(tc.err)
			if reason != tc.want || failed != tc.failed {
				t.Fatalf("reason = %q failed %v, want %q failed %v", reason, failed, tc.want, tc.failed)
			}
		})
	}
	if reason, _ := automaticSubtitleReason(errors.New(strings.Repeat("x", 5000))); len([]rune(reason)) != maxSubtitleReason+1 {
		t.Fatalf("a long answer kept %d characters", len([]rune(reason)))
	}
}
