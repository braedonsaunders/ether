package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// soundingTranscoder finds sound in every input; one without is only a last resort.
type soundingTranscoder struct{ *fakeTranscoder }

func (soundingTranscoder) ProbeLive(ctx context.Context, input string) (*core.MediaInfo, error) {
	return admissionTranscoder{}.ProbeLive(ctx, input)
}

// A channel with four sources, each with one connection. Whoever tunes gets a free one
// at once, however long the owner lets a full one be waited for; only when all are full
// is there a wait, one for all of them.
func TestATuneTakesTheFirstFreeSource(t *testing.T) {
	const names = "abcd"
	for _, steady := range []bool{false, true} {
		t.Run(fmt.Sprintf("steady=%t", steady), func(t *testing.T) {
			setup := func(t *testing.T, wait time.Duration, full string) (*Service, Channel, map[string]func()) {
				client := &http.Client{Transport: lifecycleTransport(func(r *http.Request) (*http.Response, error) {
					body := "transport\x00stream fixture"
					h := http.Header{}
					if steady {
						h.Set("Content-Type", "application/vnd.apple.mpegurl")
						body = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg.ts\n"
					}
					return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}
				o := Options{HTTPClient: client, Transcoder: soundingTranscoder{&fakeTranscoder{}}}
				if steady {
					o.Transcoder = admissionTranscoder{}
				}
				s := testService(t, o)
				c := Channel{ID: "news", Name: "News", Number: "1", Kind: "iptv", Enabled: true, OwnerStreamSources: true}
				held := map[string]func(){}
				for i, name := range names {
					id := string(name)
					if _, err := s.ImportSource(t.Context(), Source{ID: id, Name: id, Playlist: "#EXTM3U\n#EXTINF:-1,News\nhttps://" + id + ".invalid/live\n"}); err != nil {
						t.Fatal(err)
					}
					entry, err := s.sourceEntry(t.Context(), id)
					if err != nil {
						t.Fatal(err)
					}
					entry.limit, entry.slotWait = 1, wait
					s.setSourceEntry(id, entry)
					c.StreamSources = append(c.StreamSources, StreamSource{ID: "input-" + id, AuthSourceID: id, URL: "https://" + id + ".invalid/live", Enabled: true, Priority: i})
					if strings.Contains(full, id) {
						release, err := s.holdProviderInput(id, "another channel", 1)
						if err != nil {
							t.Fatal(err)
						}
						held[id] = release
					}
				}
				return s, c, held
			}
			tune := func(s *Service, c Channel, user int64) (string, error) {
				if steady {
					admitted, code, detail, err := s.admitSteady(t.Context(), c)
					if err != nil {
						return "", err
					}
					if admitted == nil || admitted.link == nil {
						return "", fmt.Errorf("refused: %s %s", code, detail)
					}
					defer admitted.link.close(s)
					return admitted.link.src.ID, nil
				}
				ctx, cancel := context.WithCancel(s.serviceContext())
				ss := &session{ctx: ctx, cancel: cancel, copyFirst: true, info: SessionInfo{ID: fmt.Sprint("viewer-", user), UserID: user, Channel: c}}
				if err := s.startIPTV(t.Context(), ss, nil); err != nil {
					cancel()
					return "", err
				}
				ss.ready = true
				s.mu.Lock()
				s.sessions[ss.info.ID] = ss
				s.mu.Unlock()
				return ss.info.ActiveSourceID, nil
			}
			// Nobody gives a place back here: whoever waited would wait all of this.
			const long = time.Minute
			t.Run("one is free", func(t *testing.T) {
				s, c, _ := setup(t, long, "a")
				started := time.Now()
				if got, err := tune(s, c, 1); err != nil || got == "input-a" || time.Since(started) >= long {
					t.Fatalf("tuned %q after %s: %v", got, time.Since(started), err)
				}
			})
			t.Run("all are full and one becomes free", func(t *testing.T) {
				s, c, held := setup(t, long, names)
				time.AfterFunc(500*time.Millisecond, held["d"])
				started := time.Now()
				if got, err := tune(s, c, 1); err != nil || got != "input-d" || time.Since(started) >= long {
					t.Fatalf("tuned %q after %s: %v", got, time.Since(started), err)
				}
			})
			t.Run("all stay full", func(t *testing.T) {
				const wait = 5 * time.Second
				s, c, _ := setup(t, wait, names)
				started := time.Now()
				got, err := tune(s, c, 1)
				if !errors.Is(err, ErrProviderBusy) {
					t.Fatalf("tuned %q: %v", got, err)
				}
				if waited := time.Since(started); waited < wait || waited >= time.Duration(len(names))*wait {
					t.Fatalf("waited %s, want one wait of %s", waited, wait)
				}
				var detail *TuneError
				if !errors.As(err, &detail) || len(detail.Inputs) != len(names) {
					t.Fatalf("failure names %+v", detail)
				}
				s.providerWait.mu.Lock()
				defer s.providerWait.mu.Unlock()
				if len(s.providerWait.sources) != 0 {
					t.Fatal("still stands in a queue")
				}
			})
			if steady {
				return
			}
			t.Run("one already plays", func(t *testing.T) {
				s, c, held := setup(t, long, "a")
				first, err := tune(s, c, 1)
				if err != nil || first != "input-b" {
					t.Fatalf("first viewer: %q, %v", first, err)
				}
				held["a"]()
				if second, err := tune(s, c, 2); err != nil || second != first || s.sourceConnectionsInUse("b") != 1 || s.sourceConnectionsInUse("a") != 0 {
					t.Fatalf("second viewer: %q, %v", second, err)
				}
			})
			t.Run("a recording waits for nobody", func(t *testing.T) {
				s, c, _ := setup(t, long, names)
				ss := &session{ctx: s.serviceContext(), cancel: func() {}, info: SessionInfo{ID: "recording", Channel: c}}
				if err := s.startIPTV(context.WithValue(t.Context(), dvrTuneKey{}, true), ss, nil); !errors.Is(err, ErrProviderBusy) {
					t.Fatal(err)
				}
			})
		})
	}
}
