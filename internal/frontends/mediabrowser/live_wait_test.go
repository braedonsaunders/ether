package mediabrowser

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestLiveAppWait(t *testing.T) {
	guid, _ := ids.StringGUID(ids.Channel, "channel")
	for _, tc := range []struct {
		app, path string
		pending   bool
	}{
		{"Swiftfin", "/Items/" + guid + "/PlaybackInfo?StartTimeTicks=10000000&EnableAdaptiveBitrateStreaming=true", true},
		{"Jellyfin Android TV", "/LiveStreams/Open?OpenToken=" + guid, true},
		{"VLC", "/Items/" + guid + "/PlaybackInfo", false},
	} {
		t.Run(tc.app, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				opened := make(chan struct{})
				host := frontend.Host{
					Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
						return &frontend.Viewer{ID: 1}, nil
					}},
					LiveTV: frontendtest.LiveTV{ResolveChannelFunc: func(ctx context.Context, _ *frontend.Viewer, _ string) (frontend.LiveChannel, error) {
						if _, bounded := ctx.Deadline(); bounded != tc.pending {
							t.Error("guide lookup used the wrong app budget")
						}
						time.Sleep(3 * time.Second)
						return frontend.LiveChannel{ID: "channel"}, nil
					}},
					Capabilities: frontendtest.Capabilities{},
					Sessions: frontendtest.Sessions{
						PlanFunc: func(context.Context, frontend.PlanRequest) (frontend.PlayPlan, error) {
							return frontend.PlayPlan{ID: "plan", HLS: true}, nil
						},
						OpenFunc: func(ctx context.Context, _ frontend.OpenRequest) (frontend.Session, error) {
							select {
							case <-opened:
								t.Error("retry replaced the provider opening")
							default:
								close(opened)
							}
							select {
							case <-time.After(30 * time.Second):
								return frontend.Session{ID: "first"}, nil
							case <-ctx.Done():
								t.Error("provider lost its opening")
								return frontend.Session{}, ctx.Err()
							}
						},
						StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, stream frontend.StreamRequest) (string, error) {
							if stream.Format != frontend.StreamHLS || stream.FullTimeline || tc.app == "Swiftfin" && (stream.Position != time.Second || !stream.AdaptiveHLS || stream.StartedDecision == nil) {
								t.Errorf("unexpected live stream options: %+v", stream)
							}
							return "/sessions/media/first/scoped/live/index.m3u8", nil
						},
					},
				}
				inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), host)
				if err != nil {
					t.Fatal(err)
				}
				defer inst.Close(t.Context())
				press := func() *httptest.ResponseRecorder {
					w := httptest.NewRecorder()
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					r := httptest.NewRequestWithContext(ctx, "POST", tc.path, strings.NewReader("{}"))
					r.Header.Set("X-Emby-Token", "grant")
					r.Header.Set("X-Emby-Client", tc.app)
					r.Header.Set("X-Emby-Device-Id", "player")
					inst.Handler().ServeHTTP(w, r)
					return w
				}
				start := time.Now()
				w := press()
				if tc.pending {
					if time.Since(start) > 18*time.Second || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "Try again") {
						t.Fatalf("first answer after %s: %.200s", time.Since(start), w.Body)
					}
					w = press()
				}
				if w.Code != 200 || !strings.Contains(w.Body.String(), "first") {
					t.Fatalf("channel did not open: %d %.200s", w.Code, w.Body)
				}
			})
		})
	}
}

func TestPendingChannelOwnership(t *testing.T) {
	for _, tc := range []string{"unused", "late retry", "late access check", "change channel", "disconnected", "overlap", "retry during cleanup", "worker pending"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				life, closeInstance := context.WithCancel(t.Context())
				inst := instance{protocol: "jellyfin", life: life, cancel: closeInstance}
				defer inst.Close(t.Context())
				released := make(chan string, 2)
				started := make(chan struct{})
				opening := make(chan struct{})
				stopping := make(chan struct{})
				inst.host.Sessions = frontendtest.Sessions{
					PlanFunc: func(ctx context.Context, req frontend.PlanRequest) (frontend.PlayPlan, error) {
						return frontend.PlayPlan{ID: req.Channel}, nil
					},
					OpenFunc: func(ctx context.Context, req frontend.OpenRequest) (frontend.Session, error) {
						if req.PlanID == "one" {
							select {
							case <-started:
								if tc == "retry during cleanup" || tc == "worker pending" {
									return frontend.Session{ID: "second"}, nil
								}
								t.Error("lost the first opening")
							default:
								close(started)
								if tc == "worker pending" {
									return frontend.Session{}, frontend.ErrPrepareSlow
								}
							}
							select {
							case <-opening:
							case <-ctx.Done():
								released <- "canceled"
								return frontend.Session{}, ctx.Err()
							}
						}
						return frontend.Session{ID: req.PlanID}, nil
					},
					StartStreamFunc: func(ctx context.Context, a frontend.SessionAccess, id string, _ frontend.StreamRequest) (string, error) {
						if tc == "late access check" && a.Viewer.Username == "initial" {
							<-ctx.Done()
							return "", ctx.Err()
						}
						return id + "-" + a.Viewer.Username, nil
					},
					StopFunc: func(_ context.Context, _ frontend.SessionAccess, id string) error {
						released <- id
						if tc == "retry during cleanup" {
							<-stopping
						}
						return nil
					},
				}
				press := func(ctx context.Context, channel, user string) (*liveAnswer, error) {
					ctx, cancel := context.WithTimeoutCause(ctx, liveAppWait, frontend.ErrPrepareSlow)
					defer cancel()
					_, answer, err := inst.planPlayback(ctx, frontend.PlanRequest{Protocol: inst.protocol, Viewer: &frontend.Viewer{ID: 1, Username: user}, Device: frontend.Device{ID: "tv", Client: "Swiftfin"}, Channel: channel}, frontend.StreamRequest{Format: frontend.StreamHLS})
					return answer, err
				}
				if tc == "late access check" {
					close(opening)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc == "disconnected" {
					go func() { <-started; cancel() }()
				}
				_, err := press(ctx, "one", "initial")
				if tc != "disconnected" && err != frontend.ErrPrepareSlow {
					t.Fatalf("first press: %v", err)
				}
				switch tc {
				case "late retry", "late access check":
					if tc == "late retry" {
						close(opening)
						synctest.Wait()
					}
					if result, err := press(t.Context(), "one", "retry"); err != nil || result.url != "one-retry" {
						t.Fatalf("retry: %s %v", result.url, err)
					}
					return
				case "overlap":
					answers := make(chan string, 2)
					for _, name := range []string{"first", "second"} {
						go func() {
							result, err := press(t.Context(), "one", name)
							if err != nil || result.url != "one-"+name {
								t.Errorf("overlap: %s %v", result.url, err)
							}
							answers <- name
						}()
					}
					synctest.Wait()
					close(opening)
					<-answers
					<-answers
					return
				case "retry during cleanup", "worker pending":
					if tc == "retry during cleanup" {
						defer close(stopping)
						close(opening)
						time.Sleep(19 * time.Second)
						synctest.Wait()
					}
					if result, err := press(t.Context(), "one", "retry"); err != nil || result.url != "second-retry" {
						t.Fatalf("new tune: %s %v", result.url, err)
					}
					return
				case "unused":
					close(opening)
					time.Sleep(19 * time.Second)
				case "change channel":
					if result, err := press(t.Context(), "two", "retry"); err != nil || result.url != "two-retry" {
						t.Fatalf("switch: %s %v", result.url, err)
					}
				}
				synctest.Wait()
				select {
				case got := <-released:
					if (tc == "unused") != (got == "one") {
						t.Errorf("released %s", got)
					}
				default:
					t.Error("abandoned tune still holds a line")
				}
			})
		})
	}
}
