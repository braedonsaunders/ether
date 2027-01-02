package plex

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The line says which stream an app asked for, and nothing of who or what.
func TestAskedLineCarriesNoTokenTitleOrAddress(t *testing.T) {
	var out bytes.Buffer
	s := &Server{log: slog.New(slog.NewTextHandler(&out, nil))}
	r := httptest.NewRequest(http.MethodGet, "http://media.example/video/:/transcode/universal/start.mkv?protocol=hls&session=abc&X-Plex-Token=secret&path=/library/metadata/77&title=Film", nil)
	r.RemoteAddr = "203.0.113.9:4000"
	r = r.WithContext(withRequest(r.Context(), &Request{Product: "Plex for Roku", Version: "9.24.16", Platform: "Roku", PlatformVersion: "16.x"}))
	s.noteAsked(func(http.ResponseWriter, *http.Request) {})(httptest.NewRecorder(), r)
	line := out.String()
	for _, want := range []string{"protocol=hls", "extension=mkv", `product="Plex for Roku"`, "version=9.24.16", "platformVersion=16.x", "appSession=abc"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %s in %s", want, line)
		}
	}
	for _, hidden := range []string{"secret", "library/metadata", "Film", "203.0.113.9", "media.example"} {
		if strings.Contains(line, hidden) {
			t.Errorf("%s in %s", hidden, line)
		}
	}
}
