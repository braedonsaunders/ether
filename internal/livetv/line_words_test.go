package livetv

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Every refusal for want of a line decides the same, and each says who says so.
func TestAFullLineSaysWhoSaysSo(t *testing.T) {
	s := &Service{ctx: t.Context(), o: Options{Now: time.Now, Logger: slog.New(slog.DiscardHandler)}}
	s.authCache.m = map[string]authEntry{"login": {limit: 1}}
	s.inputRelay.taps.noteProviderRelease("login", false, time.Now())
	c := Channel{SourceID: "login"}
	src := StreamSource{ID: "one", AuthSourceID: "login"}
	said := func(err error) core.LinesTaken {
		t.Helper()
		var lines *core.ProviderConnectionCapError
		if err = s.wrapProviderConnectionCap(t.Context(), nil, "login", err); !errors.As(err, &lines) || !errors.Is(err, ErrProviderBusy) {
			t.Fatalf("not a full line: %v", err)
		}
		return lines.Taken
	}
	for status, want := range map[int]core.LinesTaken{
		http.StatusForbidden:    core.LinesRefused,
		http.StatusUnauthorized: core.LinesRefused,
		509:                     core.LinesProvider,
	} {
		if got := said(s.lineInUse(t.Context(), c, src, &TuneError{Code: "upstream", UpstreamStatus: status})); got != want {
			t.Errorf("HTTP %d: said by %d, want %d", status, got, want)
		}
	}
	release, err := s.holdProviderInput("login", "running", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got := said(ErrProviderBusy); got != core.LinesHere {
		t.Errorf("our own stream has the line: said by %d", got)
	}
}

// A merged channel whose own input is switched off asks the other source's account.
func TestTheLinesAreThoseOfTheAccountThatIsAsked(t *testing.T) {
	c := Channel{ID: "c", SourceID: "own", StreamSources: []StreamSource{
		{ID: stableID("c", "playlist")},
		{ID: "backup", AuthSourceID: "other", Enabled: true},
	}}
	if account := lineAccount(c); account != "other" {
		t.Fatalf("account %q", account)
	}
}

// Where the input the channel asks first never gets to asking, and another is full, the
// lines are still those of the one that is full.
func TestAWaitInVainNamesTheFullAccount(t *testing.T) {
	s := &Service{ctx: t.Context()}
	c := Channel{ID: "c", SourceID: "own", StreamSources: []StreamSource{
		{ID: "first", AuthSourceID: "unreachable", Enabled: true},
		{ID: "backup", AuthSourceID: "full", Enabled: true},
	}}
	recording := context.WithValue(t.Context(), dvrTuneKey{}, &dvrRecorder{}) // it doesn't wait
	_, err := s.awaitFreeSource(recording, c, c.StreamSources[1:], nil)
	var said *linesSaid
	if !errors.As(err, &said) || said.account != "full" || !errors.Is(err, ErrProviderBusy) {
		t.Fatalf("%v: %+v", err, said)
	}
}
