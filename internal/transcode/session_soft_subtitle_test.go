package transcode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type subtitleFlushRecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (r *subtitleFlushRecorder) Flush() {
	r.ResponseRecorder.Flush()
	select {
	case r.flushed <- struct{}{}:
	default:
	}
}

// The session, not a particular HTTP request, owns the output across encoder
// replacements. A retry can still read the current run after it has ended.
func TestSoftSubtitleFollowsEncoderRunsAndRetries(t *testing.T) {
	dir := t.TempDir()
	index := 2
	first := filepath.Join(dir, "first.ass")
	second := filepath.Join(dir, "second.ass")
	if err := os.WriteFile(first, []byte("[Script Info]\n[Events]\nFormat: Text\nDialogue: first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, []byte("[Script Info]\n[Events]\nFormat: Text\nDialogue: second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r1 := &run{seq: 1, spec: runSpec{SoftSubtitlePath: first}}
	r2 := &run{seq: 2, spec: runSpec{SoftSubtitlePath: second}}
	s := &Session{sessionInput: sessionInput{softSubtitleStream: &index, softSubtitleInputIndex: index, info: core.MediaInfo{Streams: []core.StreamInfo{{Index: index, Type: "subtitle", Codec: "subrip"}}}}, sessionEncoding: sessionEncoding{cur: r1, resumeAt: -1}}
	out := &subtitleFlushRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 2)}
	done := make(chan bool, 1)
	go func() { done <- s.ServeSoftSubtitle(out, httptest.NewRequest(http.MethodGet, "/", nil), index) }()
	select {
	case <-out.flushed:
	case <-time.After(10 * time.Second):
		t.Fatal("initial header was not flushed")
	}
	select {
	case <-out.flushed:
	case <-time.After(10 * time.Second):
		t.Fatal("first output was not flushed")
	}
	s.mu.Lock()
	s.cur = r2
	s.mu.Unlock()
	select {
	case <-out.flushed:
	case <-time.After(10 * time.Second):
		t.Fatal("replacement output was not flushed")
	}
	s.mu.Lock()
	r2.finished = true
	s.mu.Unlock()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("selected stream rejected")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("finished stream did not close")
	}
	if b := out.Body.String(); !strings.Contains(b, "Dialogue: first") || !strings.Contains(b, "Dialogue: second") {
		t.Fatalf("missing run output: %q", b)
	}
	retry := httptest.NewRecorder()
	if !s.ServeSoftSubtitle(retry, httptest.NewRequest(http.MethodGet, "/", nil), index) || !strings.Contains(retry.Body.String(), "Dialogue: second") {
		t.Fatal("retry did not attach to current output")
	}
	if s.ServeSoftSubtitle(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), index+1) {
		t.Fatal("different stream was accepted")
	}
}

// A later run reads the source again from where it starts, which is before what
// the one it replaces had written. The app has those lines.
func TestSoftSubtitleSendsALineOnceAcrossEncoderRuns(t *testing.T) {
	dir := t.TempDir()
	index := 2
	runs := make([]*run, 2)
	// Two lines of one run that are alike are the track's own.
	for i, lines := range []string{"Dialogue: one\nDialogue: alike\nDialogue: alike\n", "Dialogue: one\nDialogue: alike\nDialogue: alike\nDialogue: two\n"} {
		path := filepath.Join(dir, strconv.Itoa(i)+".ass")
		if err := os.WriteFile(path, []byte("[Script Info]\n[Events]\nFormat: Text\n"+lines), 0600); err != nil {
			t.Fatal(err)
		}
		runs[i] = &run{seq: i + 1, spec: runSpec{SoftSubtitlePath: path}}
	}
	s := &Session{sessionInput: sessionInput{softSubtitleStream: &index, softSubtitleInputIndex: index, info: core.MediaInfo{Streams: []core.StreamInfo{{Index: index, Type: "subtitle", Codec: "subrip"}}}}, sessionEncoding: sessionEncoding{cur: runs[0], resumeAt: -1}}
	out := &subtitleFlushRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 2)}
	done := make(chan bool, 1)
	go func() { done <- s.ServeSoftSubtitle(out, httptest.NewRequest(http.MethodGet, "/", nil), index) }()
	for range 2 { // the header, then the first run's lines
		select {
		case <-out.flushed:
		case <-time.After(10 * time.Second):
			t.Fatal("first run was not sent")
		}
	}
	s.mu.Lock()
	runs[1].finished = true
	s.cur = runs[1]
	s.mu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("finished stream did not close")
	}
	body := out.Body.String()
	for line, want := range map[string]int{"one": 1, "alike": 2, "two": 1} {
		if got := strings.Count(body, "Dialogue: "+line+"\n"); got != want {
			t.Errorf("%q was sent %d times, want %d: %q", line, got, want, body)
		}
	}
}

// A server that relays the text for another one must see that it was cut short:
// a shutdown that ended it cleanly would leave the film without subtitles.
func TestRelayedSoftSubtitleDoesNotEndAsWholeWhenCut(t *testing.T) {
	index := 2
	s := &Session{sessionInput: sessionInput{softSubtitleStream: &index, softSubtitleInputIndex: index}, sessionEncoding: sessionEncoding{resumeAt: -1}}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	request := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(gone)
	if !s.ServeSoftSubtitle(httptest.NewRecorder(), request, index) {
		t.Fatal("selected stream rejected")
	}
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("relayed text ended with %v", v)
		}
	}()
	s.ServeSoftSubtitle(httptest.NewRecorder(), request.WithContext(core.WithRelayedText(gone)), index)
	t.Fatal("relayed text ended as if whole")
}
