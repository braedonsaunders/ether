package livetv

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// settingsPanel is an Xtream panel with one channel. reads counts what was
// asked of it; guide answers the guide.
type settingsPanel struct {
	mu    sync.Mutex
	reads int
	guide func() (int, string)
}

func (p *settingsPanel) set(guide func() (int, string)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.guide = guide
}

func (p *settingsPanel) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

func (p *settingsPanel) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	p.reads++
	guide := p.guide
	p.mu.Unlock()
	code, body := http.StatusOK, "[]"
	switch {
	case strings.HasSuffix(r.URL.Path, ".xml") || r.URL.Path == "/xmltv.php":
		code, body = guide()
	case r.URL.Query().Get("action") == "":
		body = `{"user_info":{"auth":1,"status":"Active","max_connections":"1"},"server_info":{}}`
	case r.URL.Query().Get("action") == "get_live_streams":
		body = `[{"num":1,"name":"News Network","stream_id":101,"epg_channel_id":"news.us","category_id":"3"}]`
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func workingGuide() (int, string) { return http.StatusOK, xmltvFixture(6, "news.us=News Network") }
func brokenGuide() (int, string)  { return http.StatusServiceUnavailable, "busy" }

// How a source plays and what it may use is saved while its guide or its
// provider cannot be read, and nothing is asked of the provider for it.
func TestSourceSettingsAreSavedWithoutItsGuide(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stored, edited string
		logins         []ProviderLogin
		guide          string
	}{
		{name: "one login", stored: "http://panel.example:8080", edited: "http://panel.example:8080"},
		{name: "an own guide address", stored: "http://panel.example:8080", edited: "http://panel.example:8080", guide: "http://guide.example/own.xml"},
		{name: "a second login", stored: "http://panel.example:8080", edited: "http://panel.example:8080", logins: []ProviderLogin{{ID: "two", Username: "two", Password: "pw2"}}},
		{name: "the console leaves the usual port out", stored: "http://panel.example:80", edited: "http://panel.example", logins: []ProviderLogin{{ID: "two", Username: "two", Password: "pw2"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			panel := &settingsPanel{guide: workingGuide}
			var changed []bool
			s := testService(t, Options{HTTPClient: &http.Client{Transport: panel}, Sealer: upgradedSealer(t),
				VODSourceChanged: func(_ string, on bool) { changed = append(changed, on) }})
			first, err := s.ImportSource(t.Context(), Source{ID: "x", Name: "Panel", VOD: true, Priority: 2, PlaybackMode: PlaybackCopyFirst, SlotWaitSeconds: 5, GuideURL: tc.guide, Logins: tc.logins,
				Auth: &SourceAuth{Type: "xtream", Server: tc.stored, Username: "one", Password: "pw"}})
			if err != nil {
				t.Fatal(err)
			}
			panel.set(brokenGuide)
			if _, err := s.RefreshSource(t.Context(), "x"); err == nil {
				t.Fatal("the source was read without its guide")
			}
			asked := panel.count()
			changed = nil

			edit := sourceByID(t, s, "x")
			failed := edit
			if failed.LastError == "" || failed.LastErrorAt == nil || failed.RefreshFailures != 1 {
				t.Fatalf("the failure was not noted: %+v", failed)
			}
			edit.Priority, edit.Auth.Server = 0, tc.edited // as the console sends it
			edit.PlaybackMode, edit.SlotWaitSeconds, edit.VOD, edit.MaxConnections = PlaybackAutomatic, 0, false, 1
			got, err := s.ImportSource(t.Context(), edit)
			if err != nil {
				t.Fatalf("settings were not saved: %v", err)
			}
			for where, v := range map[string]Source{"answer": got, "stored": sourceByID(t, s, "x")} {
				if v.PlaybackMode != PlaybackAutomatic || v.SlotWaitSeconds != 0 || v.VOD || v.MaxConnections != 1 || v.Priority != 2 ||
					v.ChannelCount != 1 || !v.UpdatedAt.Equal(first.UpdatedAt) || v.Auth.Password != redactedSecret {
					t.Errorf("%s: %+v", where, v)
				}
				if v.LastError != failed.LastError || v.LastErrorAt == nil || !v.LastErrorAt.Equal(*failed.LastErrorAt) || v.RefreshFailures != 1 ||
					(v.NextRefresh == nil) != (failed.NextRefresh == nil) || v.NextRefresh != nil && !v.NextRefresh.Equal(*failed.NextRefresh) {
					t.Errorf("%s: the save changed what is known of the provider: %q at %v, %d times, next at %v", where, v.LastError, v.LastErrorAt, v.RefreshFailures, v.NextRefresh)
				}
			}
			if n := panel.count() - asked; n != 0 || len(changed) != 1 || changed[0] {
				t.Errorf("the provider was asked %d times, films and series told %v", n, changed)
			}

			// An edit of what is read still needs the provider, and is lost as a whole without it.
			edit.HideAdult, edit.PlaybackMode = true, PlaybackCopyFirst
			if _, err := s.ImportSource(t.Context(), edit); err == nil {
				t.Error("an edit of the lineup was saved without its guide")
			}
			if v := sourceByID(t, s, "x"); v.HideAdult || v.PlaybackMode != PlaybackAutomatic {
				t.Errorf("half of an edit was saved: %+v", v)
			}
			edit = sourceByID(t, s, "x")
			edit.Auth.Server = "http://other.example"
			if _, err := s.ImportSource(t.Context(), edit); !errors.Is(err, errSourceSecretMoved) {
				t.Errorf("the stored password for a new address: %v", err)
			}
		})
	}
}

// A setting saved while the source is being read stays; so does the order.
func TestImportKeepsSettingsSavedMeanwhile(t *testing.T) {
	reading, goOn := make(chan struct{}), make(chan struct{})
	panel := &settingsPanel{guide: workingGuide}
	s := testService(t, Options{HTTPClient: &http.Client{Transport: panel}})
	for _, id := range []string{"x", "y"} {
		if _, err := s.ImportSource(t.Context(), Source{ID: id, Name: id, Auth: &SourceAuth{Type: "xtream", Server: "http://panel.example", Username: id, Password: "pw"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetSourceOrder(t.Context(), []string{"x", "y"}); err != nil {
		t.Fatal(err)
	}
	panel.set(func() (int, string) {
		close(reading)
		<-goOn
		return workingGuide()
	})
	done := make(chan error, 1)
	go func() {
		_, err := s.RefreshSource(t.Context(), "x")
		done <- err
	}()
	<-reading
	edit := sourceByID(t, s, "x")
	edit.PlaybackMode, edit.MaxConnections = PlaybackCopyFirst, 1
	_, saveErr := s.ImportSource(t.Context(), edit)
	_, orderErr := s.SetSourceOrder(t.Context(), []string{"y", "x"})
	close(goOn)
	if err := errors.Join(saveErr, orderErr, <-done); err != nil {
		t.Fatal(err)
	}
	if v := sourceByID(t, s, "x"); v.PlaybackMode != PlaybackCopyFirst || v.MaxConnections != 1 || v.Priority != 2 {
		t.Errorf("the import put the old settings back: mode %q, connections %d, place %d", v.PlaybackMode, v.MaxConnections, v.Priority)
	}
}
